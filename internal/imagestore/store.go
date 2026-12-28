// Package imagestore is the image cache's disk: blobs and manifests under
// <dir>/blobs/sha256/<hex>, a manifest with its media type beside it in
// <hex>.type. Java: ImageStore. The Java daemon reads and writes the same
// volume, so names, modes and times are fixed.
//
// Nothing is visible that was not verified: a Fill writes to <dir>/tmp and
// hashes, and Commit renames the file into place only when its bytes are the
// digest that was asked for.
//
// # Answering one request
//
// Pin the digest for the whole request, from before the first Held until the
// last byte was sent. Neither eviction nor the inventory sync takes a pinned
// entry, so what Held found, or what a fill that was waited for left, stays.
//
//	defer store.Pin(hex)()
//	if held, ok := store.Held(hex); ok { store.Read(hex); ... send held.File; return }
//	fill, running, err := store.Begin(hex)
//	if err != nil { ... 502 }
//	if running != nil {
//		outcome, err := running.Wait(r.Context(), imagestore.WaitLimit)
//		... err: the client left; outcome.Held: Held again, once; else answer outcome.Status
//	}
//	defer fill.Abandon(502, "the cache failed") // does nothing once the fill has ended
//
// The defer matters: a fill that is never ended blocks its digest until the
// process ends, and a handler can also leave by a panic (stream.Abort).
//
// The leader then copies the upstream's body into the fill and commits:
//
//	_, err := stream.Copy(fill, resp.Body)          // whole before the first byte is sent
//	tee := fill.Tee(w); _, err := stream.Copy(tee, resp.Body) // to the client as it arrives
//
// A *stream.ReadError is the upstream's failure, a *stream.WriteError always the
// disk's: a client that leaves a Tee ends only its own part, and the copy runs
// on. For that the upstream was asked with a context of the daemon's, not with
// the request's. After an error, and after a Commit that fails, a client that
// already got bytes must be reset.
package imagestore

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const typeSuffix = ".type"

// noBytes is the digest of nothing: the one blob that is rightly empty.
const noBytes = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Store is the cache of one directory. It is safe for many goroutines.
type Store struct {
	dir, blobs, tmp string
	maxBytes        int64
	log             *slog.Logger

	mu    sync.Mutex
	index map[string]*entry
	pins  map[string]int
	fills map[string]*Running
	total int64
	clock int64 // the order of last use: a counter, because two reads can share a millisecond
}

type entry struct {
	size     int64 // on disk, the media type's file included
	lastRead int64
}

// Held is what a held digest is served with.
type Held struct {
	File string
	Size int64
	// MediaType is "" for what was filled as a blob. Asked for as a manifest, it
	// has to be filled again.
	MediaType string
}

// ParseDigest is the hex of "sha256:<64 lowercase hex digits>", the only digests
// there are here.
func ParseDigest(digest string) (hex string, ok bool) {
	hex, ok = strings.CutPrefix(digest, "sha256:")
	if !ok || !isHex(hex) {
		return "", false
	}
	return hex, true
}

func isHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Open makes the directories, empties tmp and reads from disk what is held. It
// evicts nothing, even over maxBytes; the next Commit does. Nothing else may use
// dir meanwhile.
func Open(dir string, maxBytes int64, log *slog.Logger) (*Store, error) {
	s := &Store{
		dir: dir, blobs: filepath.Join(dir, "blobs", "sha256"), tmp: filepath.Join(dir, "tmp"),
		maxBytes: maxBytes, log: log,
		index: map[string]*entry{}, pins: map[string]int{}, fills: map[string]*Running{},
	}
	for _, d := range []string{s.blobs, s.tmp} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			return nil, err
		}
	}
	stale, err := os.ReadDir(s.tmp)
	if err != nil {
		return nil, err
	}
	for _, f := range stale {
		if err := removeIfExists(filepath.Join(s.tmp, f.Name())); err != nil {
			return nil, err
		}
	}
	if err := s.rebuild(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) rebuild() error {
	type found struct {
		hex         string
		size, mtime int64
	}
	files, err := os.ReadDir(s.blobs)
	if err != nil {
		return err
	}
	var all []found
	for _, f := range files {
		name := f.Name()
		if owner, isType := strings.CutSuffix(name, typeSuffix); isType {
			if !exists(filepath.Join(s.blobs, owner)) {
				if err := removeIfExists(filepath.Join(s.blobs, name)); err != nil {
					return err
				}
			}
			continue
		}
		if !isHex(name) {
			continue
		}
		info, err := os.Stat(s.blob(name))
		if err != nil {
			return err
		}
		all = append(all, found{name, info.Size() + s.typeSize(name), info.ModTime().UnixMilli()})
	}
	// Milliseconds are what both daemons write. Equal ones stay in ReadDir's
	// order, by name.
	slices.SortStableFunc(all, func(a, b found) int { return cmp.Compare(a.mtime, b.mtime) })
	for _, f := range all {
		s.clock++
		s.index[f.hex] = &entry{f.size, s.clock}
		s.total += f.size
	}
	s.log.Info(fmt.Sprintf("the image cache holds %d entries, %d bytes, in %s", len(all), s.total, s.dir))
	return nil
}

func (s *Store) blob(hex string) string      { return filepath.Join(s.blobs, hex) }
func (s *Store) mediaType(hex string) string { return s.blob(hex) + typeSuffix }

func (s *Store) typeSize(hex string) int64 {
	if info, err := os.Stat(s.mediaType(hex)); err == nil {
		return info.Size()
	}
	return 0
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Dir is the directory the store was opened on.
func (s *Store) Dir() string { return s.dir }

// TotalBytes is what is held, the media types' files included.
func (s *Store) TotalBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// Writable is whether a file can be made in the store right now, for readiness.
func (s *Store) Writable() bool {
	probe, err := os.CreateTemp(s.tmp, "ready-*.probe")
	if err != nil {
		return false
	}
	closed := probe.Close()
	return os.Remove(probe.Name()) == nil && closed == nil
}

// Pin keeps hex, held or not yet, from eviction and Remove until unpin is
// called. Only unpin's first call counts.
func (s *Store) Pin(hex string) (unpin func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pins[hex]++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pins[hex]--; s.pins[hex] == 0 {
			delete(s.pins, hex)
		}
	})
}

// Held looks hex up. The disk is not asked about a digest the store does not
// know. One whose file is gone, by an operator's hand, is forgotten, so that the
// next request fills it again. So is one that has no bytes, which is what a power
// cut can leave, unless it is the blob of no bytes. One that cannot be read is not
// held either, but stays in the index.
func (s *Store) Held(hex string) (Held, bool) {
	s.mu.Lock()
	e := s.index[hex]
	s.mu.Unlock()
	if e == nil {
		return Held{}, false
	}
	info, err := os.Stat(s.blob(hex))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.forget(hex, e)
		}
		return Held{}, false
	}
	if info.Size() == 0 && hex != noBytes {
		s.forget(hex, e)
		return Held{}, false
	}
	mediaType, err := os.ReadFile(s.mediaType(hex))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Held{}, false
	}
	h := Held{File: s.blob(hex), Size: info.Size()}
	if utf8.Valid(mediaType) {
		h.MediaType = strings.TrimSpace(string(mediaType))
	}
	return h, true
}

// forget drops e, not an entry that a fill has put in its place meanwhile.
func (s *Store) forget(hex string, e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index[hex] == e {
		s.drop(hex, e)
	}
}

// drop is called with mu held.
func (s *Store) drop(hex string, e *entry) {
	delete(s.index, hex)
	s.total -= e.size
}

// Read marks hex as used now: the last to be evicted, and young for Remove.
func (s *Store) Read(hex string) {
	s.mu.Lock()
	e := s.index[hex]
	if e != nil {
		s.clock++
		e.lastRead = s.clock
	}
	s.mu.Unlock()
	if e != nil {
		_ = touch(s.blob(hex)) // only the order after a restart depends on it
	}
}

// touch sets the modification time alone, to whole milliseconds as Java does.
func touch(path string) error {
	return os.Chtimes(path, time.Time{}, time.UnixMilli(time.Now().UnixMilli()))
}

// HeldDigests is the hex of every digest held right now, in no order.
func (s *Store) HeldDigests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.index))
	for hex := range s.index {
		out = append(out, hex)
	}
	return out
}

// Removal is what Remove did.
type Removal int

const (
	Deleted Removal = iota
	Busy            // pinned or being filled: kept
	Young           // put in place or read at or after the cut-off: kept
	Gone            // not held, or its file had vanished
	Failed          // could not be deleted: logged and kept
)

func (r Removal) String() string {
	return [...]string{"deleted", "busy", "young", "gone", "failed"}[r]
}

// Remove deletes hex unless it is in use, or was put in place or read at or after
// writtenBefore, compared in milliseconds.
func (s *Store) Remove(hex string, writtenBefore time.Time) Removal {
	// Under the lock, as in evict: whoever pins after this finds the entry whole
	// or not at all.
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.index[hex]
	if e == nil {
		return Gone
	}
	if s.inUse(hex) {
		return Busy
	}
	info, err := os.Stat(s.blob(hex))
	if errors.Is(err, os.ErrNotExist) {
		s.drop(hex, e)
		return Gone
	}
	if err == nil && info.ModTime().UnixMilli() >= writtenBefore.UnixMilli() {
		return Young
	}
	if err == nil {
		err = s.delete(hex)
	}
	if err != nil {
		s.log.Warn(fmt.Sprintf("the image cache could not remove sha256:%s: %v", hex, err))
		return Failed
	}
	s.drop(hex, e)
	return Deleted
}

func (s *Store) inUse(hex string) bool { return s.pins[hex] > 0 || s.fills[hex] != nil }

func (s *Store) delete(hex string) error {
	if err := removeIfExists(s.blob(hex)); err != nil {
		return err
	}
	return removeIfExists(s.mediaType(hex))
}

// evict removes the least recently read entries that are not in use until the
// store is within its limit.
func (s *Store) evict() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total <= s.maxBytes {
		return
	}
	order := make([]string, 0, len(s.index))
	for hex := range s.index {
		order = append(order, hex)
	}
	slices.SortFunc(order, func(a, b string) int { return cmp.Compare(s.index[a].lastRead, s.index[b].lastRead) })
	evicted := 0
	for _, hex := range order {
		if s.total <= s.maxBytes {
			break
		}
		if s.inUse(hex) {
			continue
		}
		s.drop(hex, s.index[hex])
		evicted++
		if err := s.delete(hex); err != nil {
			s.log.Warn(fmt.Sprintf("the image cache could not evict sha256:%s: %v", hex, err))
		}
	}
	if evicted > 0 {
		s.log.Info(fmt.Sprintf("evicted %d least-recently-read entries; the image cache holds %d of %d bytes",
			evicted, s.total, s.maxBytes))
	}
}

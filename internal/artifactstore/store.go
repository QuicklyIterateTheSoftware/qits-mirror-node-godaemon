// Package artifactstore is the artifacts part's volume. Java: ArtifactStore.
//
// # What is on the disk
//
// The Java daemon takes this volume over as it is, and this one Java's:
//
//	registry/<path>                  a cached file, under the request's raw path
//	.content-types/registry/<path>   its Content-Type in UTF-8; empty: none was sent
//	mirror/, .content-types/mirror/  the old third-party part, trimmed to a cap
//	.<file>.qits-tmp-<uuid>          beside its target, in either tree: unfinished
//	.ready-<number>.probe            in the root, for a moment: Writable's
//
// A file is there only once it is whole, and its type is there before it: both
// are written under a temporary name and renamed. A file's mtime is the moment it
// was put in place (in mirror/ the last read), which is what Remove compares; never
// give it the upstream's date. Every comparison of mtimes is in whole
// milliseconds, all that Java sets.
//
// # Use
//
// A Hit and a Download hold their file from the moment they are made until they
// are closed or discarded, so neither Remove nor TrimMirror takes it away
// meanwhile. All methods are safe for many goroutines; a Hit and a Download are
// for one goroutine, apart from Close and Discard.
package artifactstore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"
)

// Part is one of the two halves of the volume.
type Part string

const (
	Registry Part = "registry"
	Mirror   Part = "mirror"
)

const (
	types     = ".content-types"
	tempInfix = ".qits-tmp-"
	// touchEvery is how stale a mirror/ file's mtime must be before a read moves it.
	touchEvery = 10 * time.Minute
)

// ErrNotHeld is Open's answer for a file that has to be downloaded.
var ErrNotHeld = errors.New("the file is not in the cache")

// PlaceError is a Create that found no directory for the file. Java answers it
// by forwarding each waiting request, and every other failure of the disk with a
// 502.
type PlaceError struct{ Err error }

func (e *PlaceError) Error() string { return e.Err.Error() }
func (e *PlaceError) Unwrap() error { return e.Err }

// Store is the volume. Paths given to it start with "/" and are raw, never
// decoded; one that is not in its shortest form ("..", "//") is refused.
type Store struct {
	root      string
	mirrorCap int64
	now       func() time.Time

	// mu makes a check and the delete after it one step.
	mu sync.Mutex
	// held counts the Hits and Downloads of each file, by its full name.
	held map[string]int
	// temporaries are the full names of this process's unfinished files. One is
	// entered before its file is made and leaves after the file is gone.
	temporaries map[string]bool
	// mirrorBytes is what mirror/ held at the last walk and every commit since; -1
	// before the first walk. It only decides when to walk.
	mirrorBytes int64

	// placing keeps a file and its type from being two different downloads'.
	placing sync.Mutex
}

// New is the store at root; it touches nothing. mirrorCap bounds mirror/ in
// bytes. now is time.Now when nil.
func New(root string, mirrorCap int64, now func() time.Time) *Store {
	if absolute, err := filepath.Abs(root); err == nil {
		root = absolute
	}
	if now == nil {
		now = time.Now
	}
	return &Store{root: root, mirrorCap: mirrorCap, now: now,
		held: map[string]int{}, temporaries: map[string]bool{}, mirrorBytes: -1}
}

// Root is the volume's directory, absolute.
func (s *Store) Root() string { return s.root }

// MirrorCap is what mirror/ may hold, in bytes.
func (s *Store) MirrorCap() int64 { return s.mirrorCap }

// Prepare makes the directories. The start fails on its error (exit 2).
func (s *Store) Prepare() error {
	for _, directory := range []string{string(Registry), string(Mirror), types} {
		if err := os.MkdirAll(filepath.Join(s.root, directory), 0o777); err != nil {
			return err
		}
	}
	return nil
}

// Writable is whether a file can be made here now. It makes one, because the
// mode bits do not tell of a read-only mount.
func (s *Store) Writable() bool {
	probe, err := os.CreateTemp(s.root, ".ready-*.probe")
	if err != nil {
		return false
	}
	_ = probe.Close()
	return removeIfThere(probe.Name()) == nil // a Sweep may have been faster
}

// locate answers where the file and its type live.
func (s *Store) locate(part Part, p string) (file, typeFile string, err error) {
	base := filepath.Join(s.root, string(part))
	if len(p) < 2 || p[0] != '/' || path.Clean(p) != p || strings.IndexByte(p, 0) >= 0 {
		return "", "", fmt.Errorf("not a path under %s: %q", base, p)
	}
	return base + p, filepath.Join(s.root, types, string(part)) + p, nil
}

func (s *Store) hold(file string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held[file]++
}

func (s *Store) release(file string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[file]--; s.held[file] <= 0 {
		delete(s.held, file)
	}
}

// Removal is what Remove did.
type Removal int

const (
	// Gone is a file that was not there (any more).
	Gone Removal = iota
	// Deleted is a file that is gone now, with its type.
	Deleted
	// Busy is a file kept because a Hit or a Download holds it.
	Busy
	// Young is a file kept because it was put in place at or after the cut-off.
	Young
)

// Remove deletes a file and its type unless it is in use or was put in place at
// or after writtenBefore. After an error the file may be gone all the same.
func (s *Store) Remove(part Part, p string, writtenBefore time.Time) (Removal, error) {
	file, typeFile, err := s.locate(part, p)
	if err != nil {
		return Gone, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[file] > 0 {
		return Busy, nil
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return Gone, nil
	}
	if info.ModTime().UnixMilli() >= writtenBefore.UnixMilli() {
		return Young, nil
	}
	if err := removeIfThere(file); err != nil {
		return Gone, err
	}
	if err := removeIfThere(typeFile); err != nil {
		return Gone, err
	}
	return Deleted, nil
}

func removeIfThere(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// readType answers a type file's content as header bytes, "" when there is none.
func readType(name string) (string, error) {
	info, err := os.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil
	}
	text, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(text) {
		return "", errors.New("the stored type is not UTF-8")
	}
	// Java holds a header as one character per byte and stores that as UTF-8.
	var header []byte
	for _, c := range strings.TrimFunc(string(text), javaWhitespace) {
		if c > 0xFF {
			c = '?'
		}
		header = append(header, byte(c))
	}
	return string(header), nil
}

func typeText(header string) []byte {
	var text []byte
	for i := range len(header) {
		text = utf8.AppendRune(text, rune(header[i]))
	}
	return text
}

// javaWhitespace is Character.isWhitespace, by which String.strip goes.
func javaWhitespace(c rune) bool {
	switch {
	case c >= '\t' && c <= '\r', c >= 0x1C && c <= 0x1F:
		return true
	case c == 0xA0, c == 0x2007, c == 0x202F:
		return false
	}
	return unicode.In(c, unicode.Zs, unicode.Zl, unicode.Zp)
}

// temporary answers a new hidden name beside file. The caller drops it.
func (s *Store) temporary(file string) string {
	name := filepath.Join(filepath.Dir(file), "."+filepath.Base(file)+tempInfix+uuid.NewV4().String())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.temporaries[name] = true
	return name
}

// drop deletes a temporary file, if it is still there under that name.
func (s *Store) drop(name string) {
	_ = os.Remove(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.temporaries, name)
}

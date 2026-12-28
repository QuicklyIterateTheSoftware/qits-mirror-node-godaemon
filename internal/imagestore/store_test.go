package imagestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	patience = 20 * time.Second
	manifest = "application/vnd.oci.image.manifest.v1+json"
	plenty   = 1 << 30
)

var old = time.UnixMilli(1_600_000_000_000)

func open(t *testing.T, dir string, maxBytes int64) *Store {
	t.Helper()
	s, err := Open(dir, maxBytes, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func content(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func hexOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func begin(t *testing.T, s *Store, hex string) *Fill {
	t.Helper()
	fill, running, err := s.Begin(hex)
	if err != nil || running != nil || fill == nil {
		t.Fatal(fill, running, err)
	}
	return fill
}

// fill puts b into s and answers its hex.
func fill(t *testing.T, s *Store, b []byte, mediaType string) string {
	t.Helper()
	f := begin(t, s, hexOf(b))
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(mediaType, "registry.test"); err != nil {
		t.Fatal(err)
	}
	return hexOf(b)
}

// lay writes a file as a previous daemon left it.
func lay(t *testing.T, path, text string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, f := range files {
		out = append(out, f.Name())
	}
	return out
}

func wantNames(t *testing.T, dir string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Fatalf("%s holds %v, want %v", dir, got, want)
	}
}

// consistent holds the index against the disk.
func consistent(t *testing.T, s *Store) {
	t.Helper()
	var onDisk int64
	var blobs []string
	for _, name := range names(t, s.blobs) {
		info, err := os.Stat(filepath.Join(s.blobs, name))
		if err != nil {
			t.Fatal(err)
		}
		onDisk += info.Size()
		if isHex(name) {
			blobs = append(blobs, name)
		}
	}
	held := s.HeldDigests()
	slices.Sort(held)
	if !slices.Equal(held, blobs) || s.TotalBytes() != onDisk {
		t.Fatalf("the index says %v and %d bytes, the disk %v and %d", held, s.TotalBytes(), blobs, onDisk)
	}
	if len(s.fills)+len(s.pins) != 0 {
		t.Fatalf("left over: %d fills, %d pins", len(s.fills), len(s.pins))
	}
	wantNames(t, s.tmp)
}

func hexes(c byte) string { return strings.Repeat(string(c), 64) }

func TestTheFilesAreTheJavaDaemons(t *testing.T) {
	// The modes below are those of umask 022, which the image runs with.
	defer syscall.Umask(syscall.Umask(0o022))
	dir := filepath.Join(t.TempDir(), "images")
	s := open(t, dir, plenty)
	before := time.Now().Add(-time.Millisecond)
	blob, m := fill(t, s, content(3000), ""), fill(t, s, []byte("{}"), manifest)

	wantNames(t, dir, "blobs", "tmp")
	wantNames(t, filepath.Join(dir, "blobs"), "sha256")
	wantNames(t, s.blobs, blob, m, m+".type")
	for name, mode := range map[string]os.FileMode{blob: 0o600, m: 0o600, m + ".type": 0o644} {
		info, err := os.Stat(filepath.Join(s.blobs, name))
		if err != nil || info.Mode() != mode {
			t.Errorf("%s: %v %v", name, info.Mode(), err)
		}
		if at := info.ModTime(); isHex(name) && (at.Before(before) || at.After(time.Now()) || at.Nanosecond()%1e6 != 0) {
			t.Errorf("%s was written at %v", name, at)
		}
	}
	for _, d := range []string{dir, s.blobs, s.tmp} {
		if info, _ := os.Stat(d); info.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v", d, info.Mode())
		}
	}
	if text, _ := os.ReadFile(s.mediaType(m)); string(text) != manifest {
		t.Errorf("%q", text)
	}
	if h, ok := s.Held(m); !ok || h != (Held{s.blob(m), 2, manifest}) {
		t.Error(h, ok)
	}
	if h, ok := s.Held(blob); !ok || h != (Held{s.blob(blob), 3000, ""}) {
		t.Error(h, ok)
	}
	if got := s.TotalBytes(); got != int64(3000+2+len(manifest)) {
		t.Error(got)
	}
	consistent(t, s)
}

func TestAStartRebuildsTheIndexFromDisk(t *testing.T) {
	dir := t.TempDir()
	blobs := filepath.Join(dir, "blobs", "sha256")
	a, b, c, d := hexes('a'), hexes('b'), hexes('c'), hexes('d')
	// Read order: c, then a and b in the same millisecond (so by name), then d.
	lay(t, filepath.Join(blobs, c), "0123456789", old)
	lay(t, filepath.Join(blobs, a), "0123456789", old.Add(5*time.Millisecond+900*time.Microsecond))
	lay(t, filepath.Join(blobs, b), "0123456789", old.Add(5*time.Millisecond+100*time.Microsecond))
	lay(t, filepath.Join(blobs, d), "0123456789", old.Add(6*time.Millisecond))
	lay(t, filepath.Join(blobs, d+".type"), "type", old)
	lay(t, filepath.Join(blobs, hexes('e')+".type"), "orphan", old)
	lay(t, filepath.Join(blobs, hexes('E')), "not a name of ours", old)
	lay(t, filepath.Join(blobs, "README"), "nor this", old)
	lay(t, filepath.Join(dir, "tmp", a+"-123.fill"), "unfinished", old)
	lay(t, filepath.Join(dir, "tmp", "ready-1.probe"), "", old)
	lay(t, filepath.Join(dir, "tmp", ".hidden"), "", old)

	var log bytes.Buffer
	s, err := Open(dir, 25, logging.New(&log, slog.LevelInfo))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf(`msg="the image cache holds 4 entries, 44 bytes, in %s"`, dir); !strings.Contains(log.String(), want) {
		t.Error(log.String())
	}
	wantNames(t, filepath.Join(dir, "tmp"))
	// The orphan is gone; what is not ours stays; and a start evicts nothing.
	wantNames(t, blobs, a, b, c, d, d+".type", hexes('E'), "README")
	if s.TotalBytes() != 44 {
		t.Fatal(s.TotalBytes())
	}
	if _, ok := s.Held(hexes('E')); ok {
		t.Error("an upper case name is held")
	}
	s.evict()
	wantNames(t, blobs, b, d, d+".type", hexes('E'), "README") // 24 bytes: c went, then a
}

func TestAReadMovesAnEntryBackInTheOrderThatSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	blobs := filepath.Join(dir, "blobs", "sha256")
	for i, c := range []byte("abc") {
		lay(t, filepath.Join(blobs, hexes(c)), "0123456789", old.Add(time.Duration(i)*time.Second))
	}
	s := open(t, dir, plenty)
	s.Read(hexes('a'))
	s.Read(hexes('f')) // not held: nothing happens
	s = open(t, dir, 10)
	s.evict()
	wantNames(t, blobs, hexes('a'))
}

func TestAStartThatCannotEmptyTmpFails(t *testing.T) {
	dir := t.TempDir()
	lay(t, filepath.Join(dir, "tmp", "directory", "file"), "", old)
	if _, err := Open(dir, plenty, logging.Discard()); err == nil {
		t.Fatal("opened")
	}
}

// Java: ImageCacheEndToEndTest.aboveItsCapTheCacheEvictsTheLeastRecentlyRead,
// without its HTTP.
func TestAboveItsCapTheCacheEvictsTheLeastRecentlyRead(t *testing.T) {
	const size = 1000
	dir := t.TempDir()
	s := open(t, dir, size*5/2)
	bb := content(size)
	a, b := fill(t, s, content(size), ""), fill(t, s, bb, "")
	s.Read(a)
	c := fill(t, s, content(size), "")
	wantNames(t, s.blobs, a, c)
	fill(t, s, bb, "")
	wantNames(t, s.blobs, b, c)
	consistent(t, s)

	s = open(t, dir, size*5/2)
	if _, ok := s.Held(c); !ok || s.TotalBytes() != 2*size {
		t.Fatal(ok, s.TotalBytes())
	}
}

func TestWhatIsInUseIsNotEvicted(t *testing.T) {
	s := open(t, t.TempDir(), 1500)
	a := fill(t, s, content(1000), "")
	unpin, second := s.Pin(a), s.Pin(a)
	b := fill(t, s, content(1000), "") // over the limit, and the only one that may go
	wantNames(t, s.blobs, a)
	if _, ok := s.Held(b); ok {
		t.Fatal("evicted and still held")
	}
	unpin()
	unpin() // must not take the second pin away
	fill(t, s, content(1000), "")
	wantNames(t, s.blobs, a)
	second()

	filling := begin(t, s, a)
	c := content(1000)
	fill(t, s, c, "")
	wantNames(t, s.blobs, a)
	filling.Abandon(502, "test")
	fill(t, s, c, "")
	wantNames(t, s.blobs, hexOf(c))
	consistent(t, s)
}

func TestAnEntryOverTheWholeLimitStaysOnlyWhileItIsPinned(t *testing.T) {
	s := open(t, t.TempDir(), 10)
	big := content(100)
	unpin := s.Pin(hexOf(big))
	fill(t, s, big, manifest)
	if _, ok := s.Held(hexOf(big)); !ok {
		t.Fatal("the request that filled it cannot send it")
	}
	unpin()
	other := fill(t, s, content(5), "")
	wantNames(t, s.blobs, other)
	fill(t, s, big, manifest)
	wantNames(t, s.blobs)
	consistent(t, s)
}

func TestAnEntryThatIsDeletedWhileItIsReadIsReadToItsEnd(t *testing.T) {
	s := open(t, t.TempDir(), 300_000)
	b := content(200_000)
	h, _ := s.Held(fill(t, s, b, ""))
	file, err := os.Open(h.File)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	first := make([]byte, 1000)
	if _, err := io.ReadFull(file, first); err != nil {
		t.Fatal(err)
	}
	fill(t, s, content(200_000), "")
	if _, err := os.Stat(h.File); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("not evicted", err)
	}
	rest, err := io.ReadAll(file)
	if err != nil || !bytes.Equal(append(first, rest...), b) {
		t.Fatal(len(rest), err)
	}
}

func TestOneFillPerDigestAndTheOthersGetItsOutcome(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	b := content(5000)
	for _, end := range []struct {
		do   func(*Fill)
		want Outcome
	}{
		{func(f *Fill) { f.Abandon(404, "upstream x answered 404") }, Outcome{false, 404, "upstream x answered 404"}},
		{func(f *Fill) { _, _ = f.Write(b[1:]); _ = f.Commit("", "x") },
			Outcome{false, 502, "upstream x answered bytes that are not sha256:" + hexOf(b)}},
		{func(f *Fill) { _, _ = f.Write(b); _ = f.Commit("", "x") }, Outcome{true, 200, ""}},
	} {
		leader := begin(t, s, hexOf(b))
		got := make(chan Outcome, 20)
		for range cap(got) {
			f, running, err := s.Begin(hexOf(b))
			if f != nil || running == nil || err != nil {
				t.Fatal(f, running, err)
			}
			go func() {
				o, err := running.Wait(t.Context(), patience)
				if err != nil {
					o.Reason = err.Error()
				}
				got <- o
			}()
		}
		if _, ok := s.Held(hexOf(b)); ok {
			t.Fatal("held before it was whole")
		}
		end.do(leader)
		for range cap(got) {
			if o := <-got; o != end.want {
				t.Fatalf("%+v, want %+v", o, end.want)
			}
		}
	}
	consistent(t, s)
}

func TestAWaitEndsAtItsLimitOrWithItsRequest(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	leader := begin(t, s, hexes('a'))
	_, running, _ := s.Begin(hexes('a'))
	if o, err := running.Wait(t.Context(), 20*time.Millisecond); err != nil || o != (Outcome{false, 502, "another request's fill did not end"}) {
		t.Fatal(o, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := running.Wait(ctx, patience); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	leader.Abandon(503, "late")
	if o, err := running.Wait(t.Context(), patience); err != nil || o.Status != 503 {
		t.Fatal(o, err)
	}
}

// Java: the store's part of ImageCacheEndToEndTest.bytesThatAreNotTheirDigestAreNeverStored.
func TestBytesThatAreNotTheirDigestAreNeverStored(t *testing.T) {
	var log bytes.Buffer
	s, err := Open(t.TempDir(), plenty, logging.New(&log, slog.LevelInfo))
	if err != nil {
		t.Fatal(err)
	}
	truth, lie := content(4096), content(4096)
	f := begin(t, s, hexOf(truth))
	_, _ = f.Write(lie)
	var mismatch *MismatchError
	if err := f.Commit(manifest, "registry.test"); !errors.As(err, &mismatch) || *mismatch != (MismatchError{hexOf(truth), hexOf(lie)}) {
		t.Fatal(err)
	}
	if want := "discarded a fill of sha256:" + hexOf(truth) + " from registry.test: its bytes are sha256:" + hexOf(lie); !strings.Contains(log.String(), want) {
		t.Error(log.String())
	}
	wantNames(t, s.blobs)
	consistent(t, s)
	fill(t, s, truth, "") // the digest is free again
	consistent(t, s)
}

func TestAFillEndsOnce(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	b := content(10)
	f := begin(t, s, hexOf(b))
	f.Abandon(404, "first")
	second := begin(t, s, hexOf(b))
	f.Abandon(502, "again") // must not end the second one
	if err := f.Commit("", "x"); err == nil {
		t.Error("committed after its end")
	}
	if _, running, _ := s.Begin(hexOf(b)); running == nil {
		t.Fatal("the second fill was ended by the first")
	}
	_, _ = second.Write(b)
	if err := second.Commit("", "x"); err != nil {
		t.Fatal(err)
	}
	second.Abandon(502, "deferred")
	if _, ok := s.Held(hexOf(b)); !ok {
		t.Fatal("not held")
	}
	consistent(t, s)
}

func TestADiskThatIsFullInTheMiddleOfAFillKeepsNothing(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	b := content(200_000)
	f := begin(t, s, hexOf(b))
	name := f.file.Name()
	if _, err := f.Write(b[:1000]); err != nil {
		t.Fatal(err)
	}
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip(err)
	}
	real := f.file
	f.file = full
	_, err = stream.Copy(f.Tee(io.Discard), bytes.NewReader(b[1000:]))
	var disk *stream.WriteError
	if !errors.As(err, &disk) || !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	f.file = real
	if err := f.Commit("", "x"); err == nil {
		t.Fatal("a fill that lacks bytes was committed")
	}
	if exists(name) {
		t.Fatal("the unfinished file is still there")
	}
	consistent(t, s)
}

func TestAStoreThatCannotPlaceAFillFreesItsDigest(t *testing.T) {
	b := content(100)
	for name, breakIt := range map[string]func(*Store){
		"the type": func(s *Store) { _ = os.MkdirAll(filepath.Join(s.mediaType(hexOf(b)), "in the way"), 0o755) },
		"the blob": func(s *Store) { _ = os.MkdirAll(s.blobs, 0o755); _ = os.Remove(s.blobs) },
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t, t.TempDir(), plenty)
			f := begin(t, s, hexOf(b))
			_, running, _ := s.Begin(hexOf(b))
			_, _ = f.Write(b)
			breakIt(s)
			if err := f.Commit(manifest, "x"); err == nil {
				t.Fatal("committed")
			}
			if o, err := running.Wait(t.Context(), patience); err != nil || o.Status != 502 || !strings.HasPrefix(o.Reason, "the cache cannot store it: ") {
				t.Fatal(o, err)
			}
			wantNames(t, s.tmp)
			if _, ok := s.Held(hexOf(b)); ok || s.TotalBytes() != 0 || len(s.fills) != 0 {
				t.Fatal(ok, s.TotalBytes(), len(s.fills))
			}
		})
	}
}

// The type is placed first. When its blob then cannot follow, it must not stay for
// whatever comes under this digest later.
func TestATypeDoesNotOutliveTheBlobThatWasNotPlaced(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	b := content(100)
	f := begin(t, s, hexOf(b))
	_, _ = f.Write(b)
	if err := os.Remove(f.file.Name()); err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(manifest, "x"); err == nil {
		t.Fatal("committed")
	}
	wantNames(t, s.blobs)
}

func TestABeginThatCannotWriteFreesItsDigest(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	if !s.Writable() {
		t.Fatal("not writable")
	}
	wantNames(t, s.tmp)
	if err := os.Remove(s.tmp); err != nil {
		t.Fatal(err)
	}
	if s.Writable() {
		t.Error("writable without its directory")
	}
	if f, running, err := s.Begin(hexes('a')); f != nil || running != nil || err == nil {
		t.Fatal(f, running, err)
	}
	if err := os.Mkdir(s.tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	begin(t, s, hexes('a')).Abandon(502, "test")
	consistent(t, s)
}

func TestWhatWasRemovedByHandIsForgottenAndFilledAgain(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	b := content(100)
	a := fill(t, s, b, "")
	stale := s.index[a]
	if err := os.Remove(s.blob(a)); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Held(a); ok || s.TotalBytes() != 0 {
		t.Fatal(ok, s.TotalBytes())
	}
	fill(t, s, b, "")
	s.forget(a, stale) // a Held that looked before the fill and ends after it
	if _, ok := s.Held(a); !ok {
		t.Fatal("the new entry was forgotten for the old one")
	}
	consistent(t, s)
}

func TestABlobWithoutBytesIsHeldOnlyWhenItsDigestIsThatOfNone(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, plenty)
	b := content(100)
	emptied, none := fill(t, s, b, manifest), fill(t, s, nil, "")
	if err := os.Truncate(s.blob(emptied), 0); err != nil {
		t.Fatal(err)
	}
	s = open(t, dir, plenty) // the start after a power cut
	if _, ok := s.Held(emptied); ok {
		t.Error("the emptied blob is held")
	}
	if h, ok := s.Held(none); !ok || h.Size != 0 || s.TotalBytes() != 0 {
		t.Error(h, ok, s.TotalBytes())
	}
	if hex := fill(t, s, b, manifest); hex != emptied {
		t.Fatal(hex)
	}
	if h, ok := s.Held(emptied); !ok || h.Size != 100 || h.MediaType != manifest {
		t.Error(h, ok)
	}
	consistent(t, s)
}

func TestABlobThatIsFilledAsAManifestGetsItsType(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	b := []byte("{}")
	hex := fill(t, s, b, "")
	for _, unusable := range []string{"", " \n", "\xff\xfe"} { // what a full disk left Java
		if err := os.WriteFile(s.mediaType(hex), []byte(unusable), 0o644); err != nil {
			t.Fatal(err)
		}
		if h, ok := s.Held(hex); !ok || h.MediaType != "" {
			t.Fatalf("%q: %+v %v", unusable, h, ok)
		}
		fill(t, s, b, manifest)
		if h, ok := s.Held(hex); !ok || h.MediaType != manifest {
			t.Fatal(h, ok)
		}
		consistent(t, s)
	}
}

func TestATeeOutlivesItsClient(t *testing.T) {
	s := open(t, t.TempDir(), plenty)
	b := content(5 * stream.ChunkSize)
	f := begin(t, s, hexOf(b))
	client := &leaving{after: 2}
	tee := f.Tee(client)
	if n, err := stream.Copy(tee, bytes.NewReader(b)); n != int64(len(b)) || err != nil {
		t.Fatal(n, err)
	}
	if tee.ClientErr() != errLeft || client.calls != 3 || !bytes.Equal(client.got, b[:2*stream.ChunkSize]) {
		t.Fatal(tee.ClientErr(), client.calls, len(client.got))
	}
	if f.Size() != int64(len(b)) {
		t.Fatal(f.Size())
	}
	if err := f.Commit("", "x"); err != nil {
		t.Fatal(err)
	}
	consistent(t, s)
}

var errLeft = errors.New("the client left")

type leaving struct {
	after, calls int
	got          []byte
}

func (l *leaving) Write(p []byte) (int, error) {
	if l.calls++; l.calls > l.after {
		return 0, errLeft
	}
	l.got = append(l.got, p...)
	return len(p), nil
}

// Java: the store's part of InventorySyncTest's four image cases.
func TestRemoveKeepsWhatIsInUseOrYoung(t *testing.T) {
	dir := t.TempDir()
	blobs := filepath.Join(dir, "blobs", "sha256")
	cut := old.Add(time.Hour)
	for hex, mtime := range map[string]time.Time{
		hexes('a'): old, hexes('b'): old, hexes('c'): old,
		hexes('d'): cut.Add(999 * time.Microsecond), hexes('e'): cut.Add(-time.Nanosecond), hexes('f'): old,
	} {
		lay(t, filepath.Join(blobs, hex), "0123456789", mtime)
	}
	lay(t, filepath.Join(blobs, hexes('a')+".type"), "type", old)
	s := open(t, dir, plenty)
	unpin := s.Pin(hexes('b'))
	filling := begin(t, s, hexes('c'))
	s.Read(hexes('f'))
	remove := func(want Removal, hex string) {
		t.Helper()
		if got := s.Remove(hex, cut.Add(500*time.Microsecond)); got != want {
			t.Errorf("%s: %v, want %v", hex[:1], got, want)
		}
	}
	remove(Deleted, hexes('a'))
	remove(Gone, hexes('a'))
	remove(Busy, hexes('b'))
	remove(Busy, hexes('c'))
	remove(Young, hexes('d')) // the same millisecond
	remove(Deleted, hexes('e'))
	remove(Young, hexes('f'))
	unpin()
	filling.Abandon(502, "test")
	remove(Deleted, hexes('b'))
	if err := os.Remove(s.blob(hexes('c'))); err != nil {
		t.Fatal(err)
	}
	remove(Gone, hexes('c'))
	wantNames(t, blobs, hexes('d'), hexes('f'))
	consistent(t, s)

	if err := errors.Join(os.Remove(s.blob(hexes('d'))), os.MkdirAll(filepath.Join(s.blob(hexes('d')), "x"), 0o755),
		os.Chtimes(s.blob(hexes('d')), old, old)); err != nil {
		t.Fatal(err)
	}
	remove(Failed, hexes('d'))
	if len(s.HeldDigests()) != 2 {
		t.Error("what could not be deleted is still held")
	}
}

func TestDigestsAreLowerCaseSha256(t *testing.T) {
	good := strings.Repeat("0123456789abcdef", 4)
	if hex, ok := ParseDigest("sha256:" + good); !ok || hex != good {
		t.Fatal(hex, ok)
	}
	s := open(t, t.TempDir(), plenty)
	for _, bad := range []string{
		"", good, "sha256:", "sha256:" + good[1:], "sha256:" + good + "0", "sha256:" + strings.ToUpper(good),
		"SHA256:" + good, "sha512:" + good, "sha256:" + good + "\n", " sha256:" + good,
		"sha256:" + good[:63] + "g", "sha256:../" + good[3:],
	} {
		hex, ok := ParseDigest(bad)
		if ok || hex != "" {
			t.Errorf("%q: %q", bad, hex)
		}
		if rest := strings.TrimPrefix(bad, "sha256:"); rest != good {
			if f, running, err := s.Begin(rest); f != nil || running != nil || err == nil {
				t.Errorf("%q can be filled", rest)
			}
		}
	}
	consistent(t, s)
}

// Many requests of a cache that is far too small, each as the package comment
// says, against a sync that removes. Whoever was told "held" must find it whole.
func TestManyRequestsAtOnceLeaveIndexAndDiskEqual(t *testing.T) {
	s := open(t, t.TempDir(), 12_000)
	var bodies [][]byte
	for i := range 12 {
		bodies = append(bodies, content(2000+i))
	}
	request := func(b []byte, odd bool) error {
		hex := hexOf(b)
		defer s.Pin(hex)()
		for range 2 {
			if h, ok := s.Held(hex); ok {
				s.Read(hex)
				if got, err := os.ReadFile(h.File); err != nil || !bytes.Equal(got, b) {
					return fmt.Errorf("held, but %d bytes and %v", len(got), err)
				}
				return nil
			}
			f, running, err := s.Begin(hex)
			if err != nil {
				return err
			}
			if running != nil {
				o, err := running.Wait(t.Context(), patience)
				if err != nil || !o.Held && o.Status != 404 {
					return fmt.Errorf("%+v %w", o, err)
				}
				if !o.Held {
					return nil
				}
				continue
			}
			defer f.Abandon(502, "the request failed")
			if odd {
				_, _ = f.Write(b[:100])
				f.Abandon(404, "refused")
				return nil
			}
			_, _ = f.Write(b)
			if err := f.Commit("", "x"); err != nil {
				return err
			}
		}
		if _, ok := s.Held(hex); !ok {
			return errors.New("a fill of a pinned digest left nothing held")
		}
		return nil
	}
	var requests sync.WaitGroup
	for i := range 8 {
		requests.Go(func() {
			for n := range 60 {
				if err := request(bodies[(n*7+i*n)%len(bodies)], (n+i)%5 == 0); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			for _, hex := range s.HeldDigests() {
				if r := s.Remove(hex, time.Now().Add(time.Hour)); r == Failed {
					t.Error("failed to remove")
				}
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	requests.Wait()
	close(stop)
	<-stopped
	consistent(t, s)
	s.evict()
	if s.TotalBytes() > 12_000 {
		t.Error(s.TotalBytes())
	}
}

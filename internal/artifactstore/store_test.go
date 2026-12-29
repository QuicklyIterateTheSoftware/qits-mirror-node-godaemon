package artifactstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Where a comment says "as Java", the Java class was run on the same volume.

// ArtifactsProxyTest.theStoreKeepsItsTemporaryFilesHidden
func TestTheStoreKeepsItsTemporaryFilesHidden(t *testing.T) {
	s := newStore(t)
	d := create(t, s, Registry, jar, "\x01")
	form := regexp.MustCompile(`^\.demo-1\.0\.jar\.qits-tmp-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	if !form.MatchString(filepath.Base(d.temporary)) || filepath.Dir(d.temporary) != filepath.Dir(d.name) {
		t.Error(d.temporary)
	}
	if _, _, held := content(t, s, Registry, jar); held {
		t.Error("an unfinished file is served")
	}
	if err := d.Commit("application/java-archive"); err != nil {
		t.Fatal(err)
	}
	if body, contentType, _ := content(t, s, Registry, jar); body != "\x01" || contentType != "application/java-archive" {
		t.Error(body, contentType)
	}
	idle(t, s)
}

func TestTheVolumeLooksAsJavaLeavesIt(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	at := time.Date(2026, 12, 24, 1, 2, 3, 456_789_012, time.UTC)
	s := prepared(t, New(t.TempDir(), 1<<40, func() time.Time { return at }))
	put(t, s, Registry, "/g/a.jar", "body", "text/plain")
	put(t, s, Registry, "/g/none", "", "")
	var got []string
	err := filepath.WalkDir(s.Root(), func(name string, entry os.DirEntry, err error) error {
		if err != nil || name == s.Root() {
			return err
		}
		info, _ := entry.Info()
		line := info.Mode().String() + " " + name[len(s.Root()):]
		if info.Mode().IsRegular() {
			body, _ := os.ReadFile(name)
			line += " " + string(body)
		}
		got = append(got, line)
		return nil
	})
	want := []string{
		"drwxr-xr-x /.content-types",
		"drwxr-xr-x /.content-types/registry",
		"drwxr-xr-x /.content-types/registry/g",
		"-rw-r--r-- /.content-types/registry/g/a.jar text/plain",
		"-rw-r--r-- /.content-types/registry/g/none ",
		"drwxr-xr-x /mirror",
		"drwxr-xr-x /registry",
		"drwxr-xr-x /registry/g",
		"-rw-r--r-- /registry/g/a.jar body",
		"-rw-r--r-- /registry/g/none ",
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("%v\n%s", err, strings.Join(got, "\n"))
	}
	if m := modified(t, on(s, "registry/g/a.jar")); !m.Equal(at.Truncate(time.Millisecond)) {
		t.Error(m)
	}
}

// As Java, which holds a header as ISO-8859-1 characters and writes UTF-8.
func TestATypeIsKeptByteForByteThroughJavasEncoding(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, jar, "x", "a/b; n=\xe9\xc3\xa9")
	stored, _ := os.ReadFile(on(s, ".content-types/registry"+jar))
	if string(stored) != "a/b; n=éÃ©" {
		t.Errorf("%q", stored)
	}
	if _, contentType, _ := content(t, s, Registry, jar); contentType != "a/b; n=\xe9\xc3\xa9" {
		t.Errorf("%q", contentType)
	}
}

// As Java.
func TestWhatATypeFileMayHold(t *testing.T) {
	s := newStore(t)
	for stored, want := range map[string]string{
		"":                       "",
		" \n":                    "",
		"text/html\n":            "text/html",
		"\u001f x\u0085":         "x\x85",
		" x":                     "\xa0x",
		"€uro":                   "?uro",
		"application/vnd.x+json": "application/vnd.x+json",
	} {
		write(t, on(s, "registry"+jar), "body")
		write(t, on(s, ".content-types/registry"+jar), stored)
		if body, contentType, held := content(t, s, Registry, jar); !held || body != "body" || contentType != want {
			t.Errorf("%q: %q %q %v", stored, body, contentType, held)
		}
	}
	// It cannot be read: the file is downloaded again, and its type with it.
	for _, stored := range []string{"\xff", "\xed\xa0\x80"} {
		write(t, on(s, ".content-types/registry"+jar), stored)
		if _, _, held := content(t, s, Registry, jar); held {
			t.Errorf("%q is a type", stored)
		}
	}
	put(t, s, Registry, jar, "new", "")
	if body, contentType, _ := content(t, s, Registry, jar); body != "new" || contentType != "" {
		t.Error(body, contentType)
	}
	// None at all is none sent.
	if err := os.Remove(on(s, ".content-types/registry"+jar)); err != nil {
		t.Fatal(err)
	}
	if _, contentType, held := content(t, s, Registry, jar); !held || contentType != "" {
		t.Error(contentType, held)
	}
}

func TestAPathOutsideThePartIsNeverTouched(t *testing.T) {
	s := newStore(t)
	outside := filepath.Dir(s.Root()) + "/outside"
	write(t, outside, "secret")
	write(t, on(s, "mirror/x"), "secret")
	for _, path := range []string{
		"", "/", "x", "/..", "/../mirror/x", "/../../outside", "/a/../../mirror/x", "//" + outside, "//etc/passwd",
		"/a/./b", "/a//b", "/a/", "/a/..", "/a\x00b",
	} {
		if _, err := s.Open(Registry, path); err != ErrNotHeld {
			t.Errorf("Open(%q): %v", path, err)
		}
		var place *PlaceError
		if _, err := s.Create(Registry, path); !errors.As(err, &place) {
			t.Errorf("Create(%q): %v", path, err)
		}
		if got, err := s.Remove(Registry, path, time.Now().Add(time.Hour)); err == nil || got != Gone {
			t.Errorf("Remove(%q): %v %v", path, got, err)
		}
	}
	if !there(outside) || !there(on(s, "mirror/x")) {
		t.Error("deleted")
	}
	// Encoded dots are a name like any other here: nothing is decoded.
	put(t, s, Registry, "/%2e%2e/%2e%2e/x", "literal", "")
	if !there(on(s, "registry/%2e%2e/%2e%2e/x")) {
		t.Error("not stored under its literal name")
	}
	idle(t, s)
}

// As Java: a link is followed for reading and never beyond itself for deleting.
func TestLinksInTheVolume(t *testing.T) {
	s := newStore(t)
	outside := t.TempDir()
	write(t, outside+"/file", "outside")
	for name, target := range map[string]string{"link": outside + "/file", "directory": outside, "dangling": "nowhere"} {
		if err := os.Symlink(target, on(s, "registry/"+name)); err != nil {
			t.Fatal(err)
		}
	}
	if body, _, _ := content(t, s, Registry, "/link"); body != "outside" {
		t.Error(body)
	}
	if _, _, held := content(t, s, Registry, "/dangling"); held {
		t.Error("dangling")
	}
	if held, err := s.Held(t.Context(), Registry); err != nil || !slices.Equal(held, []HeldFile{{Path: "/link", Size: 7}}) {
		t.Error(held, err)
	}
	put(t, s, Registry, "/dangling", "replaced", "")
	if got, err := s.Remove(Registry, "/link", time.Now().Add(time.Hour)); got != Deleted || err != nil {
		t.Error(got, err)
	}
	if !there(outside+"/file") || there(on(s, "registry/link")) || there(on(s, "registry/nowhere")) {
		t.Error("the wrong file changed")
	}
}

// As Java: which failure is a PlaceError and which is not.
func TestNamesTooLongAndFilesInTheWay(t *testing.T) {
	s := newStore(t)
	long := func(n int) string { return "/" + strings.Repeat("n", n) }
	put(t, s, Registry, "/file", "x", "")
	put(t, s, Registry, "/directory/x", "x", "")
	put(t, s, Registry, long(208), "x", "") // 255 with the dot and the suffix
	put(t, s, Registry, long(255)+"/x", "x", "")
	for path, wantPlace := range map[string]bool{long(209): false, long(256): false, long(256) + "/x": true, "/file/x": true} {
		var place *PlaceError
		d, err := s.Create(Registry, path)
		if err == nil {
			d.Discard()
		}
		if err == nil || errors.As(err, &place) != wantPlace {
			t.Errorf("%.12s…: %v", path, err)
		}
		if _, err := s.Open(Registry, path); err != ErrNotHeld {
			t.Errorf("%.12s…: %v", path, err)
		}
		if got, err := s.Remove(Registry, path, time.Now().Add(time.Hour)); got != Gone || err != nil {
			t.Errorf("%.12s…: %v %v", path, got, err)
		}
	}
	// A directory where the file goes: found out only at the end.
	if _, err := s.Open(Registry, "/directory"); err != ErrNotHeld {
		t.Error(err)
	}
	if err := create(t, s, Registry, "/directory", "x").Commit(""); err == nil {
		t.Error("a file replaced a directory")
	}
	if got, err := s.Remove(Registry, "/directory", time.Now().Add(time.Hour)); got != Gone || err != nil || !there(on(s, "registry/directory/x")) {
		t.Error(got, err)
	}
	idle(t, s)
}

func TestAPipeIsNotWaitedFor(t *testing.T) {
	s := newStore(t)
	if err := syscall.Mkfifo(on(s, "registry/pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	answered := make(chan error, 1)
	go func() {
		_, err := s.Open(Registry, "/pipe")
		answered <- err
	}()
	select {
	case err := <-answered:
		if err != ErrNotHeld {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("still waiting")
	}
}

func TestAFileThatCannotBeOpenedIsAnErrorAndNotAMiss(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	s := newStore(t)
	put(t, s, Registry, jar, "x", "")
	if err := os.Chmod(on(s, "registry"+jar), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(Registry, jar); err == nil || err == ErrNotHeld {
		t.Error(err)
	}
	idle(t, s)
}

func TestAReadOnlyVolume(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, "/g/old.jar", "old", "")
	readOnly(t, on(s, "registry/g"))
	readOnly(t, on(s, "registry"))
	readOnly(t, s.Root())
	if s.Writable() {
		t.Error("writable")
	}
	var place *PlaceError
	if _, err := s.Create(Registry, "/new/x.jar"); !errors.As(err, &place) {
		t.Error("a new directory: ", err)
	}
	if _, err := s.Create(Registry, "/g/x.jar"); err == nil || errors.As(err, &place) {
		t.Error("a directory that is there: ", err)
	}
	if body, _, _ := content(t, s, Registry, "/g/old.jar"); body != "old" {
		t.Error("a held file is not served")
	}
	if got, err := s.Remove(Registry, "/g/old.jar", time.Now().Add(time.Hour)); err == nil || got == Deleted {
		t.Error(got, err)
	}
	idle(t, s)
}

func TestWritableLeavesNothing(t *testing.T) {
	s := newStore(t)
	if !s.Writable() {
		t.Error("not writable")
	}
	idle(t, s)
	if New(on(s, "missing"), 0, nil).Writable() {
		t.Error("a missing directory is writable")
	}
}

func TestAFullDiskStoresNothing(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, jar, "old", "old/type")
	d := create(t, s, Registry, jar, "half")
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip(err)
	}
	_ = d.file.Close()
	d.file = full
	if _, err := d.Write([]byte("more")); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	if err := d.Commit("new/type"); !errors.Is(err, syscall.ENOSPC) {
		t.Error("a failed write was committed: ", err)
	}
	if body, contentType, _ := content(t, s, Registry, jar); body != "old" || contentType != "old/type" {
		t.Error(body, contentType)
	}
	idle(t, s)
}

func TestACommitWhoseTypeCannotBeWrittenStoresNothing(t *testing.T) {
	s := newStore(t)
	readOnly(t, on(s, types))
	if err := create(t, s, Registry, jar, "x").Commit("a/b"); err == nil {
		t.Error("committed")
	}
	if _, _, held := content(t, s, Registry, jar); held {
		t.Error("held without its type")
	}
	idle(t, s)
}

func TestADownloadEndsOnce(t *testing.T) {
	s := newStore(t)
	d := create(t, s, Registry, jar, "x")
	d.Discard()
	d.Discard()
	if err := d.Commit(""); err == nil {
		t.Error("a discarded download was committed")
	}
	d = create(t, s, Registry, jar, "x")
	if err := d.Commit(""); err != nil {
		t.Fatal(err)
	}
	d.Discard()
	if err := d.Commit(""); err == nil {
		t.Error("committed twice")
	}
	if body, _, _ := content(t, s, Registry, jar); body != "x" {
		t.Error("Discard after Commit deleted the file")
	}
	idle(t, s)
}

func TestAHeldFileIsNotRemovedUntilItsLastReaderIsDone(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, jar, "x", "")
	later := time.Now().Add(time.Hour)
	remove := func(want Removal) {
		t.Helper()
		if got, err := s.Remove(Registry, jar, later); got != want || err != nil {
			t.Error(got, err)
		}
	}
	first, second := mustOpen(t, s, Registry, jar), mustOpen(t, s, Registry, jar)
	remove(Busy)
	_ = first.Close()
	_ = first.Close() // must not let go for the second reader
	remove(Busy)
	d := create(t, s, Registry, jar, "")
	_ = second.Close()
	remove(Busy)
	d.Discard()
	remove(Deleted)
	remove(Gone)
	if there(on(s, ".content-types/registry"+jar)) {
		t.Error("the type stayed")
	}
}

func TestAReaderKeepsItsFileWhateverHappensToTheName(t *testing.T) {
	s := newStore(t)
	for name, change := range map[string]func(){
		"replaced": func() { put(t, s, Registry, jar, "other bytes", "") },
		"deleted":  func() { _ = os.Remove(on(s, "registry"+jar)) },
	} {
		put(t, s, Registry, jar, "first", "")
		hit := mustOpen(t, s, Registry, jar)
		change()
		if body, err := io.ReadAll(hit); string(body) != "first" || err != nil {
			t.Errorf("%s: %q %v", name, body, err)
		}
		_ = hit.Close()
	}
}

func TestAFileThatIsNotAsLongAsItWasEndsInAnError(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, jar, "0123456789", "")
	hit := mustOpen(t, s, Registry, jar)
	if err := os.Truncate(on(s, "registry"+jar), 4); err != nil {
		t.Fatal(err)
	}
	if body, err := io.ReadAll(hit); string(body) != "0123" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("%q %v", body, err)
	}
	hit = mustOpen(t, s, Registry, jar)
	write(t, on(s, "registry"+jar), "0123456789")
	if body, err := io.ReadAll(hit); string(body) != "0123" || err != nil {
		t.Errorf("%q %v", body, err)
	}
}

func TestTheCutOffComparesWholeMilliseconds(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, jar, "x", "")
	at := time.UnixMilli(1_800_000_000_123)
	setTime(t, on(s, "registry"+jar), at.Add(999_999))
	for _, before := range []time.Time{at, at.Add(999_999), at.Add(-time.Hour)} {
		if got, err := s.Remove(Registry, jar, before); got != Young || err != nil {
			t.Error(before, got, err)
		}
	}
	if got, err := s.Remove(Registry, jar, at.Add(time.Millisecond)); got != Deleted || err != nil {
		t.Error(got, err)
	}
	// A cut-off with nanoseconds must not make a file older that came right after it.
	s.now = func() time.Time { return at.Add(600_000) }
	put(t, s, Registry, jar, "x", "")
	if got, err := s.Remove(Registry, jar, at.Add(500_000)); got != Young || err != nil {
		t.Error(got, err)
	}
}

func TestHeldNamesTheCachedFilesOnly(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, "/b/x.jar", "xyz", "")
	put(t, s, Registry, "/a", "x", "")
	put(t, s, Registry, "/.hidden/y.jar", "hello", "")
	put(t, s, Mirror, "/m", "x", "")
	write(t, on(s, "registry/b/.secret"), "x")
	create(t, s, Registry, "/b/z.jar", "x")
	held, err := s.Held(t.Context(), Registry)
	want := []HeldFile{
		{Path: "/.hidden/y.jar", Size: 5},
		{Path: "/a", Size: 1},
		{Path: "/b/x.jar", Size: 3},
	}
	if err != nil || !slices.Equal(held, want) {
		t.Error(held, err)
	}
	if held, err := New(on(s, "missing"), 0, nil).Held(t.Context(), Registry); held != nil || err != nil {
		t.Error(held, err)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if held, err := s.Held(ended, Registry); held != nil || !errors.Is(err, context.Canceled) {
		t.Error(held, err)
	}
	if os.Geteuid() == 0 {
		return
	}
	if err := os.Chmod(on(s, "registry/b"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(on(s, "registry/b"), 0o755) })
	if held, err := s.Held(t.Context(), Registry); held != nil || err == nil {
		t.Error("a list that misses files looks whole: ", held)
	}
}

type failingInfoEntry struct {
	name string
	err  error
}

func (e failingInfoEntry) Name() string               { return e.name }
func (e failingInfoEntry) IsDir() bool                { return false }
func (e failingInfoEntry) Type() fs.FileMode          { return 0 }
func (e failingInfoEntry) Info() (fs.FileInfo, error) { return nil, e.err }

func TestHeldSkipsAFileThatVanishesBeforeInfo(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, "/a", "alpha", "")
	put(t, s, Registry, "/b", "beta-bytes", "")
	base := on(s, "registry")
	removed := false
	held, err := heldWalk(t.Context(), base, func(root string, fn fs.WalkDirFunc) error {
		return filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err == nil && name == filepath.Join(base, "a") {
				if rmErr := os.Remove(name); rmErr != nil {
					t.Fatal(rmErr)
				}
				removed = true
			}
			return fn(name, entry, err)
		})
	})
	if !removed {
		t.Fatal("never visited /a")
	}
	if err != nil || !slices.Equal(held, []HeldFile{{Path: "/b", Size: 10}}) {
		t.Errorf("held=%v err=%v", held, err)
	}

	// Any other Info() error still fails the walk so the list does not look whole.
	held, err = heldWalk(t.Context(), base, func(root string, fn fs.WalkDirFunc) error {
		return fn(filepath.Join(root, "x"), failingInfoEntry{name: "x", err: fs.ErrPermission}, nil)
	})
	if held != nil || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("held=%v err=%v", held, err)
	}
}

func TestManyWritersReadersAndRemovalsOfOneFile(t *testing.T) {
	s := newStore(t)
	const rounds = 60
	var writers, others sync.WaitGroup
	stop := make(chan struct{})
	for i := range 4 {
		letter := string(rune('a' + i))
		writers.Go(func() {
			for round := range rounds {
				d, err := s.Create(Registry, jar)
				if err != nil {
					t.Error(err)
					return
				}
				for range 10 + round%7 {
					_, _ = io.WriteString(d, strings.Repeat(letter, 1000))
				}
				if round%5 == 4 {
					d.Discard()
				} else if err := d.Commit(letter); err != nil {
					t.Error(err)
				}
			}
		})
	}
	loop := func(step func()) {
		others.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(200 * time.Microsecond):
					step()
				}
			}
		})
	}
	for range 3 {
		loop(func() {
			hit, err := s.Open(Registry, jar)
			if err == ErrNotHeld {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = hit.Close() }()
			body, err := io.ReadAll(hit)
			if err != nil || len(body) < 10_000 || strings.Trim(string(body), string(body[:1])) != "" {
				t.Error("a file of two writers, or a part of one: ", len(body), err)
			}
		})
	}
	loop(func() {
		if _, err := s.Remove(Registry, jar, time.Now().Add(time.Hour)); err != nil {
			t.Error(err)
		}
	})
	loop(func() {
		if swept, err := s.Sweep(t.Context()); swept.Files != 0 || err != nil {
			t.Error("swept a file in use: ", swept, err)
		}
		if !s.Writable() {
			t.Error("not writable while sweeping")
		}
	})
	writers.Wait()
	close(stop)
	others.Wait()
	if body, contentType, held := content(t, s, Registry, jar); held && body[:1] != contentType {
		t.Error(fmt.Sprintf("%.1s has the type of %s", body, contentType))
	}
	idle(t, s)
}

package artifactstore

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The tests that name a MirrorCapTest method are ports of it.

var capNow = time.UnixMilli(1_800_000_000_000)

type capped struct {
	*Store
	t   *testing.T
	now time.Time
}

// newCapped is a store with a cap of 1000 bytes: a trim over it stops at 900.
func newCapped(t *testing.T) *capped {
	c := &capped{t: t, now: capNow}
	c.Store = prepared(t, New(t.TempDir(), 1000, func() time.Time { return c.now }))
	if c.MirrorOverCap() {
		t.Error("never walked: nothing to go by")
	}
	c.trim(Trim{}) // as the start does
	return c
}

func (c *capped) trim(want Trim) {
	c.t.Helper()
	got, err := c.TrimMirror(c.t.Context())
	if err != nil || got != want {
		c.t.Errorf("%+v %v, not %+v", got, err, want)
	}
}

// put stores size bytes that were last read hoursAgo.
func (c *capped) put(path string, size, hoursAgo int) string {
	c.t.Helper()
	put(c.t, c.Store, Mirror, path, strings.Repeat("x", size), "application/java-archive")
	name := on(c.Store, "mirror"+path)
	setTime(c.t, name, capNow.Add(-time.Duration(hoursAgo)*time.Hour))
	return name
}

func (c *capped) expect(present bool, names ...string) {
	c.t.Helper()
	for _, name := range names {
		if there(name) != present {
			c.t.Errorf("%s: there is not %v", name, present)
		}
	}
}

// MirrorCapTest.underTheCapNothingIsEvicted
func TestUnderTheCapNothingIsEvicted(t *testing.T) {
	c := newCapped(t)
	a, b := c.put("/maven/central/a.jar", 400, 5), c.put("/maven/central/b.jar", 500, 1)
	c.trim(Trim{HeldBefore: 900, HeldAfter: 900})
	c.expect(true, a, b)
	if c.MirrorOverCap() {
		t.Error("over the cap")
	}
}

// MirrorCapTest.pastTheCapTheLeastRecentlyReadGoFirstDownToTheLowWaterMark
func TestPastTheCapTheLeastRecentlyReadGoFirstDownToTheLowWaterMark(t *testing.T) {
	c := newCapped(t)
	newest := c.put("/maven/central/newest.jar", 450, 1)
	oldest := c.put("/maven/central/oldest.jar", 100, 30)
	recent := c.put("/go/proxy/m/@v/v1.zip", 400, 2)
	older := c.put("/npm/npmjs/x/-/x-1.0.0.tgz", 100, 20)
	if !c.MirrorOverCap() {
		t.Error("1050 bytes are not over 1000")
	}
	// 1050 - 100 is under the cap already; the low-water mark takes a second file.
	c.trim(Trim{HeldBefore: 1050, HeldAfter: 850, Evicted: 2, EvictedBytes: 200})
	c.expect(false, oldest, older, on(c.Store, ".content-types/mirror/maven/central/oldest.jar"))
	c.expect(true, recent, newest)
	if c.MirrorOverCap() {
		t.Error("still over the cap")
	}
}

// MirrorCapTest.aFileBeingServedOrFilledIsNeverEvicted
func TestAFileBeingServedOrFilledIsNeverEvicted(t *testing.T) {
	c := newCapped(t)
	served := c.put("/maven/central/served.jar", 400, 40)
	filled := c.put("/maven/central/filled.jar", 400, 30)
	unused := c.put("/maven/central/idle.jar", 400, 20)
	serving := mustOpen(t, c.Store, Mirror, "/maven/central/served.jar")
	setTime(t, served, capNow.Add(-40*time.Hour)) // opening it was a read
	replacing := create(t, c.Store, Mirror, "/maven/central/filled.jar", "")
	// A first download: its temporary file is neither counted nor deleted.
	filling := create(t, c.Store, Mirror, "/maven/central/filling.jar", strings.Repeat("x", 5000))
	setTime(t, filling.temporary, capNow.Add(-100*time.Hour))

	c.trim(Trim{HeldBefore: 1200, HeldAfter: 800, Evicted: 1, EvictedBytes: 400, Busy: 2})
	c.expect(true, served, filled, filling.temporary)
	c.expect(false, unused)

	_ = serving.Close()
	replacing.Discard()
	c.put("/maven/central/more.jar", 400, 0)
	c.trim(Trim{HeldBefore: 1200, HeldAfter: 800, Evicted: 1, EvictedBytes: 400})
	c.expect(false, served)
	c.expect(true, filled)
}

// MirrorCapTest.aHitMovesAMirrorFilesLastReadAndSoItsPlaceInTheOrder
func TestAHitMovesAMirrorFilesPlaceInTheOrder(t *testing.T) {
	c := newCapped(t)
	read := c.put("/maven/central/read.jar", 400, 30)
	unread := c.put("/maven/central/unread.jar", 400, 20)
	third := c.put("/maven/central/third.jar", 400, 10)
	_ = mustOpen(t, c.Store, Mirror, "/maven/central/read.jar").Close()
	if !modified(t, read).Equal(capNow) {
		t.Error(modified(t, read))
	}
	c.trim(Trim{HeldBefore: 1200, HeldAfter: 800, Evicted: 1, EvictedBytes: 400})
	c.expect(true, read, third)
	c.expect(false, unread)
}

// MirrorCapTest.aHitTouchesAtMostOncePerIntervalAndNeverARegistryFile
func TestAHitTouchesAtMostOncePerIntervalAndNeverARegistryFile(t *testing.T) {
	c := newCapped(t)
	file := c.put("/maven/central/a.jar", 10, 0)
	read := func(part Part, path, name string, want time.Time) {
		t.Helper()
		_ = mustOpen(t, c.Store, part, path).Close()
		if got := modified(t, name); !got.Equal(want) {
			t.Errorf("%s, not %s", got, want)
		}
	}
	for _, age := range []time.Duration{touchEvery / 2, touchEvery} {
		setTime(t, file, capNow.Add(-age))
		read(Mirror, "/maven/central/a.jar", file, capNow.Add(-age))
	}
	setTime(t, file, capNow.Add(-touchEvery/2))
	c.now = capNow.Add(touchEvery)
	read(Mirror, "/maven/central/a.jar", file, c.now)

	put(t, c.Store, Registry, "/artifacts/maven/maven/x.jar", "x", "")
	registry := on(c.Store, "registry/artifacts/maven/maven/x.jar")
	setTime(t, registry, capNow.Add(-30*time.Hour))
	read(Registry, "/artifacts/maven/maven/x.jar", registry, capNow.Add(-30*time.Hour))
}

// MirrorCapTest.theRegistryPartIsNeverTrimmedBySize
func TestTheRegistryPartIsNeverTrimmedBySize(t *testing.T) {
	c := newCapped(t)
	put(t, c.Store, Registry, "/artifacts/maven/maven/big.jar", strings.Repeat("x", 5000), "")
	mirror := c.put("/maven/central/a.jar", 100, 50)
	if c.MirrorOverCap() {
		t.Error("registry/ counts")
	}
	c.trim(Trim{HeldBefore: 100, HeldAfter: 100})
	c.expect(true, on(c.Store, "registry/artifacts/maven/maven/big.jar"), mirror)
}

// MirrorCapTest.eachCommitCountsTowardsTheEstimateThatStartsAWalk
func TestEachCommitCountsTowardsTheEstimateThatStartsAWalk(t *testing.T) {
	c := newCapped(t)
	c.put("/maven/central/a.jar", 600, 3)
	if c.MirrorOverCap() {
		t.Error("600 bytes are over 1000")
	}
	c.put("/maven/central/b.jar", 600, 2)
	if !c.MirrorOverCap() {
		t.Error("1200 bytes are not over 1000")
	}
	c.trim(Trim{HeldBefore: 1200, HeldAfter: 600, Evicted: 1, EvictedBytes: 600})
	if c.MirrorOverCap() {
		t.Error("the walk did not set it")
	}
}

func TestATrimLeavesWhatChangedSinceItsWalk(t *testing.T) {
	c := newCapped(t)
	file := c.put("/a.jar", 10, 1)
	walked := modified(t, file).UnixMilli()
	setTime(t, file, capNow)
	if got := c.evict(file, "", walked, 10); got != Young || !there(file) {
		t.Error(got)
	}
	// Java counts a file that vanished as evicted.
	if got := c.evict(on(c.Store, "mirror/gone.jar"), on(c.Store, "gone"), walked, 10); got != Deleted {
		t.Error(got)
	}
}

func TestATrimPassesOverLinksAndWhatItCannotRead(t *testing.T) {
	c := newCapped(t)
	outside := t.TempDir() + "/outside.jar"
	write(t, outside, strings.Repeat("x", 5000))
	setTime(t, outside, capNow.Add(-999*time.Hour))
	link := on(c.Store, "mirror/link.jar")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	c.put("/closed/a.jar", 700, 9)
	open := c.put("/open/b.jar", 500, 1)
	if err := os.Chmod(on(c.Store, "mirror/closed"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(on(c.Store, "mirror/closed"), 0o755) })
	if os.Geteuid() != 0 {
		c.trim(Trim{HeldBefore: 500, HeldAfter: 500})
	}
	c.expect(true, outside, link, open)
}

package inventory

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
)

// The tests of Java's InventorySyncTest, by their names. Where Java's list was
// empty it has an entry here that nobody holds, because an empty one is not
// believed.
const other = "/artifacts/maven/maven/eu/x/other/1/other-1.jar"

var otherDigest = "sha256:" + hexOf("e")

func TestACompleteInventoryDeletesWhatItNoLongerNamesAndKeepsTheRest(t *testing.T) {
	w := newWorld(t)
	kept := []string{w.cached(jar, old), w.cached(tgz, old), w.cached(pom, old)}
	gone := []string{w.cached(goneJar, old), w.cached(goneTgz, old)}
	w.files(jar, tgz, pom, "/artifacts/a", "/artifacts/b") // on three pages

	w.want(w.syncRegistry(), 3, 2, 0, 0)

	w.stays(kept...)
	w.stays(w.typeOf(jar))
	w.goes(gone...)
	w.goes(w.typeOf(goneJar))
	asked := w.requests(files)
	if len(asked) != 3 || asked[0] != files.path+" Bearer token-1" || !strings.HasPrefix(asked[1], files.path+"?after=") {
		t.Error(asked)
	}
}

func TestAChecksumIsKeptWhileTheFileItBelongsToIsListed(t *testing.T) {
	w := newWorld(t)
	var kept, gone []string
	for _, suffix := range []string{".md5", ".sha1", ".sha256", ".sha512"} {
		kept = append(kept, w.cached(jar+suffix, old))
		gone = append(gone, w.cached(goneJar+suffix, old))
	}
	gone = append(gone, w.cached(jar+".asc", old), w.cached(jar+".sha1.sha1", old))
	w.files(jar)

	w.want(w.syncRegistry(), 4, 6, 0, 0)

	w.stays(kept...)
	w.goes(gone...)
}

func TestA503FromTheStoreBeingCopiedDeletesNothing(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	w.answers(files, 503, `{"message":"the inventory is not complete: this store is still being copied"}`)

	o := w.syncRegistry()

	w.refuses(o, "answered 503: ", "still being copied")
	if !strings.HasPrefix(o.summary(), "inventory sync, registry files: nothing deleted because "+w.server.URL) {
		t.Error(o.summary())
	}
	w.stays(file)
}

func TestAPageFailingPartWayDeletesNothing(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	w.serve(files, 1, jar, pom)
	first := w.lists[files.path]
	w.handle(files, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			rw.WriteHeader(500)
			return
		}
		first(rw, r)
	})
	w.refuses(w.syncRegistry(), "?after=", "answered 500")
	w.stays(file)
}

func TestAMalformedOrStuckPageDeletesNothing(t *testing.T) {
	next := jar
	for _, body := range []string{
		"not json", `{"next":null}`, `{"paths":[1],"next":null}`, `{"paths":[]}`,
		page("paths", &next, jar), // for ever
	} {
		w := newWorld(t)
		file := w.cached(goneJar, old)
		w.answers(files, 200, body)
		w.refuses(w.syncRegistry())
		w.stays(file)
	}
}

func TestAnUnreachableUpstreamDeletesNothing(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	s := w.sync(true, nil, time.Hour)
	if _, err := s.c.Tokens.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.server.Close()
	w.refuses(s.registry(), "could not be read")
	w.stays(file)
}

func TestAFileWrittenAfterTheReadBeganIsKept(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, time.Now().Add(time.Minute))
	w.files(jar)
	w.want(w.syncRegistry(), 0, 0, 1, 0)
	w.stays(file)
}

func TestAFileJustFilledCarriesTheMomentItWasPutInPlace(t *testing.T) {
	w := newWorld(t)
	before := time.Now()
	d, err := w.artifacts.Create(artifactstore.Registry, goneJar)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(w.artifacts.Root(), "registry") + filepath.Dir(goneJar)
	unfinished, err := os.ReadDir(directory)
	if err != nil || len(unfinished) != 1 {
		t.Fatal(unfinished, err)
	}
	w.setTime(filepath.Join(directory, unfinished[0].Name()), old)
	if err := d.Commit(""); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(directory, filepath.Base(goneJar)))
	if err != nil || info.ModTime().UnixMilli() < before.UnixMilli() {
		t.Error(info, err)
	}
}

func TestAFileBeingServedOrFilledIsKept(t *testing.T) {
	w := newWorld(t)
	served, filled := w.cached(goneJar, old), w.cached(goneTgz, old)
	w.files(jar)
	hit, err := w.artifacts.Open(artifactstore.Registry, goneJar)
	if err != nil {
		t.Fatal(err)
	}
	download, err := w.artifacts.Create(artifactstore.Registry, goneTgz)
	if err != nil {
		t.Fatal(err)
	}

	w.want(w.syncRegistry(), 0, 0, 0, 2)
	w.stays(served, filled)

	_ = hit.Close()
	download.Discard()
	w.want(w.syncRegistry(), 0, 2, 0, 0)
	w.goes(served, filled)
}

func TestTheMirrorPartIsNeverTouched(t *testing.T) {
	w := newWorld(t)
	central := w.put(artifactstore.Mirror, "/maven/central/org/x/1.0/x-1.0.jar", old)
	w.files(other)
	w.want(w.sync(true, nil, time.Hour).run()[0], 0, 0, 0, 0)
	w.stays(central)
	if len(w.asked) != 1 {
		t.Error(w.asked)
	}
}

func TestAFillInProgressIsNotACachedFile(t *testing.T) {
	w := newWorld(t)
	d, err := w.artifacts.Create(artifactstore.Registry, goneJar)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Discard()
	directory := filepath.Join(w.artifacts.Root(), "registry") + filepath.Dir(goneJar)
	// One of an earlier process, too: it is the store's to delete.
	leftOver := filepath.Join(directory, ".lib-0.8.jar.qits-tmp-x")
	if err := os.WriteFile(leftOver, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	unfinished, _ := os.ReadDir(directory)
	for _, f := range unfinished {
		w.setTime(filepath.Join(directory, f.Name()), old)
	}
	w.files(other)
	w.want(w.syncRegistry(), 0, 0, 0, 0)
	if left, _ := os.ReadDir(directory); len(left) != 2 {
		t.Error(left)
	}
}

func TestADigestIsKeptWhileTheInventoryNamesItAndDeletedWhenItDoesNot(t *testing.T) {
	w := newWorld(t)
	a, c, d := hexOf("a"), hexOf("c"), hexOf("d")
	w.held(a, old, true)
	w.held(c, old, false)
	w.held(d, old, true)
	images := w.openImages()
	w.digests("sha256:"+a, otherDigest)

	w.want(w.syncImages(images), 1, 2, 0, 0)

	w.stays(w.blob(a), w.blob(a)+".type")
	w.goes(w.blob(c), w.blob(d), w.blob(d)+".type")
	if _, ok := images.Held(c); ok || !slices.Equal(images.HeldDigests(), []string{a}) {
		t.Error("the index still has it")
	}
	var size int64
	for _, name := range []string{w.blob(a), w.blob(a) + ".type"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		size += info.Size()
	}
	if images.TotalBytes() != size {
		t.Error(images.TotalBytes(), size)
	}
}

func TestAnIncompleteDigestInventoryDeletesNoImage(t *testing.T) {
	w := newWorld(t)
	w.held(hexOf("c"), old, false)
	w.answers(digests, 503, `{"message":"the inventory is not complete"}`)
	o := w.syncImages(w.openImages())
	w.refuses(o, "answered 503: the inventory is not complete")
	if !strings.HasPrefix(o.reason.Error(), "qits-artifacts' digests: "+w.server.URL) {
		t.Error(o.reason)
	}
	w.stays(w.blob(hexOf("c")))
}

func TestADigestFilledOrReadAfterTheReadBeganIsKept(t *testing.T) {
	w := newWorld(t)
	c, d := hexOf("c"), hexOf("d")
	w.held(c, old, false)
	w.held(d, time.Now().Add(time.Minute), false)
	images := w.openImages()
	// c is served while the list is read.
	w.digests(otherDigest)
	list := w.lists[digests.path]
	w.handle(digests, func(rw http.ResponseWriter, r *http.Request) {
		images.Read(c)
		list(rw, r)
	})
	w.want(w.syncImages(images), 0, 0, 2, 0)
	w.stays(w.blob(c), w.blob(d))
}

func TestADigestBeingServedOrFilledIsKept(t *testing.T) {
	w := newWorld(t)
	c, d := hexOf("c"), hexOf("d")
	w.held(c, old, false)
	w.held(d, old, false)
	images := w.openImages()
	w.digests(otherDigest)
	unpin := images.Pin(c)
	fill, _, err := images.Begin(d)
	if err != nil {
		t.Fatal(err)
	}

	w.want(w.syncImages(images), 0, 0, 0, 2)
	w.stays(w.blob(c), w.blob(d))

	unpin()
	fill.Abandon(502, "test")
	w.want(w.syncImages(images), 0, 2, 0, 0)
}

func TestANodeThatWasOfflineCatchesUpOnItsFirstRunAtStart(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	w.held(hexOf("c"), old, false)
	w.files(jar)
	w.digests(otherDigest)
	w.sync(true, w.openImages(), 24*time.Hour).Start()
	eventually(t, "both caches are synced", func() bool { return !there(file) && !there(w.blob(hexOf("c"))) })
}

func TestTheScheduleRunsAgainOnItsInterval(t *testing.T) {
	w := newWorld(t)
	w.files(jar)
	s := w.sync(true, nil, 20*time.Millisecond)
	s.Start()
	s.Start() // does nothing
	eventually(t, "three runs", func() bool { return len(w.requests(files)) >= 3 })
	s.Stop()
	n := len(w.requests(files))
	time.Sleep(100 * time.Millisecond)
	if len(w.requests(files)) != n {
		t.Error("a run after the stop")
	}
	if strings.Count(w.log.String(), "the inventory sync runs now and every 20ms") != 1 {
		t.Error(w.log)
	}
}

func TestEachRunSaysWhatItDeletedOrWhyNot(t *testing.T) {
	w := newWorld(t)
	w.cached(goneJar, old)
	w.files(jar)
	w.answers(digests, 503, "")
	if n := len(w.sync(true, w.openImages(), time.Hour).run()); n != 2 {
		t.Error(n)
	}
	for _, line := range []string{
		`level=INFO msg="inventory sync, registry files: 0 kept, 1 deleted, 0 skipped (0 written since the read began, 0 in use)"`,
		`level=INFO msg="artifacts: the registry part holds 0 files, 0 bytes"`,
		`level=WARN msg="inventory sync, images: nothing deleted because qits-artifacts' digests: ` + w.server.URL + digests.path + ` answered 503"`,
		`level=INFO msg="inventory sync: qits-artifacts lists 1 paths on 1 pages"`,
	} {
		if !strings.Contains(w.log.String(), line) {
			t.Errorf("%s is not in\n%s", line, w.log)
		}
	}
}

func TestNormalSyncLogsRegistrySizeAndRefusedSyncLogsNone(t *testing.T) {
	w := newWorld(t)
	w.cached(jar, old)
	w.cached(pom, old)
	w.cached(goneJar, old)
	w.cached(goneTgz, time.Now().Add(time.Minute)) // spared by the grace window
	w.cached(tgz, old)                             // spared while held open
	w.put(artifactstore.Mirror, "/ci-baselines/blob", old)
	w.files(jar, pom)

	hit, err := w.artifacts.Open(artifactstore.Registry, tgz)
	if err != nil {
		t.Fatal(err)
	}

	s := w.sync(true, nil, time.Hour)
	s.run()

	wantBytes := len("bytes of "+jar) + len("bytes of "+pom) + len("bytes of "+goneTgz) + len("bytes of "+tgz)
	for _, line := range []string{
		`level=INFO msg="inventory sync, registry files: 2 kept, 1 deleted, 2 skipped (1 written since the read began, 1 in use)"`,
		fmt.Sprintf(`level=INFO msg="artifacts: the registry part holds 4 files, %d bytes"`, wantBytes),
	} {
		if !strings.Contains(w.log.String(), line) {
			t.Errorf("%s is not in\n%s", line, w.log)
		}
	}

	// Once the busy file is released, the next sync deletes it and reports the smaller size.
	_ = hit.Close()
	s.run()
	wantAfter := len("bytes of "+jar) + len("bytes of "+pom) + len("bytes of "+goneTgz)
	afterLine := fmt.Sprintf(`level=INFO msg="artifacts: the registry part holds 3 files, %d bytes"`, wantAfter)
	if !strings.Contains(w.log.String(), afterLine) {
		t.Errorf("%s is not in\n%s", afterLine, w.log)
	}

	// When the list is refused, no walk runs and no size line is logged.
	refused := newWorld(t)
	file := refused.cached(goneJar, old)
	if os.Geteuid() != 0 {
		dir := filepath.Dir(file)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	refused.answers(files, 503, `{"message":"still being copied"}`)
	refused.sync(true, nil, time.Hour).run()
	out := refused.log.String()
	if !strings.Contains(out, `level=WARN msg="inventory sync, registry files: nothing deleted because `) {
		t.Errorf("missing refusal WARN in\n%s", out)
	}
	if strings.Contains(out, "the cache could not be listed") {
		t.Errorf("walk ran on refused list:\n%s", out)
	}
	if strings.Contains(out, "artifacts: the registry part holds") {
		t.Errorf("size line logged on refused list:\n%s", out)
	}
}

// The values and refusals are in the settings' own test.
func TestTheIntervalIsSixHoursUnlessSet(t *testing.T) {
	env := map[string]string{"CLIENT_ID": "id", "CLIENT_SECRET": "s", "TOKEN_URL": "http://h/t",
		"GIT": "false", "IMAGES": "true", "REGISTRY_URL": "http://h"}
	for value, want := range map[string]time.Duration{"": 6 * time.Hour, "30m": 30 * time.Minute, "PT2H": 2 * time.Hour, "1d": 24 * time.Hour} {
		env["INVENTORY_INTERVAL"] = value
		s, err := settings.Parse(func(name string) string { return env[strings.TrimPrefix(name, settings.Prefix)] })
		if err != nil || s.InventoryInterval != want {
			t.Error(value, s.InventoryInterval, err)
		}
	}
	for _, bad := range []string{"soon", "0s", "-5m", "PT0.1S"} {
		env["INVENTORY_INTERVAL"] = bad
		if _, err := settings.Parse(func(name string) string { return env[strings.TrimPrefix(name, settings.Prefix)] }); err == nil {
			t.Error(bad)
		}
	}
}

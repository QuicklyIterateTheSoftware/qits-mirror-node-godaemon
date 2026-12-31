package app

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// A power cut leaves files without a byte that were written and renamed, and never
// synced. The tests plant them between a stop and the next start.

// empty makes the file at path, or empties the one that is there.
func empty(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (w *world) mirrorOf(name string) string {
	return filepath.Join(w.s.DataDir, w.platform.ProjectID, name+".git")
}

func (w *world) refsOf(bare string) string {
	return standin.Git(w, bare, "for-each-ref", "--format=%(refname) %(objectname)")
}

// pushed is a mirror with the refs and the loose objects of a push that it fetched,
// stopped again. commit is what was pushed.
func (w *world) pushed() (commit string) {
	w.Helper()
	w.platform.OpenStream()
	m := w.start()
	m.awaitReady()
	commit = standin.Commit(w, w.platform.Bare("alpha"), "refs/heads/main", "pushed")
	w.platform.Send(standin.Frame("SCMPublishCommit", map[string]string{"repoId": "repo-alpha"}))
	standin.Await(w, "the push", func() bool { return w.refsOf(w.mirrorOf("alpha")) == w.refsOf(w.platform.Bare("alpha")) })
	if err := m.stop(); err != nil {
		w.Fatal(err)
	}
	return commit
}

func TestAnEmptiedMirrorIsClonedAgainAtTheStart(t *testing.T) {
	for _, damage := range []string{"an object", "refs/heads/main", "packed-refs", "HEAD"} {
		t.Run(strings.ReplaceAll(damage, "/", " "), func(t *testing.T) {
			w := newWorld(t, "git")
			commit := w.pushed()
			mirror, file := w.mirrorOf("alpha"), damage
			if file == "an object" {
				file = "objects/" + commit[:2] + "/" + commit[2:]
			}
			if _, err := os.Stat(filepath.Join(mirror, file)); err != nil {
				t.Fatal("the mirror has no such file, so this test shows nothing:", err)
			}
			empty(t, filepath.Join(mirror, file))
			beta, err := os.Stat(w.mirrorOf("beta"))
			if err != nil {
				t.Fatal(err)
			}

			w.toPlatform.hold("/git/")
			m := w.start()
			m.awaitDoor("/ready/git", "not ready: initial sync: 1 of 2 repositories held\n")
			expect(t, m.main, "/ready/git", 503, "not ready: initial sync: 1 of 2 repositories held\n")
			expect(t, m.main, "/git/demo/alpha/info/refs?service=git-upload-pack", 403, nothingElse)
			if _, err := os.Stat(mirror); !os.IsNotExist(err) {
				t.Errorf("damaged mirror still exists: %v", err)
			}
			w.toPlatform.release("/git/")
			m.awaitReady()

			standin.Git(t, mirror, "fsck", "--strict")
			if got, want := w.refsOf(mirror), w.refsOf(w.platform.Bare("alpha")); got != want {
				t.Errorf("the mirror has\n%s\nthe githost\n%s", got, want)
			}
			clone := t.TempDir()
			standin.Git(t, clone, "clone", "--quiet", mirror, "alpha")
			if got := standin.Git(t, clone+"/alpha", "rev-parse", "HEAD"); got != commit {
				t.Errorf("a clone has %s, not %s", got, commit)
			}
			if w.log.Count("is damaged, removing it to clone it again: "+file+" is empty") != 1 {
				t.Error(w.log)
			}
			if now, err := os.Stat(w.mirrorOf("beta")); err != nil || !os.SameFile(beta, now) {
				t.Errorf("the other mirror was cloned again too (%v)", err)
			}
		})
	}
}

func TestAHealthyMirrorIsNotClonedAgain(t *testing.T) {
	w := newWorld(t, "git")
	standin.Bare(t, w.platform.Bare("none")) // without any ref
	w.platform.List("repo-none", "none")
	commit := w.pushed()
	before := map[string]os.FileInfo{}
	for _, name := range []string{"alpha", "beta", "none"} {
		mirror := w.mirrorOf(name)
		for _, file := range []string{
			"FETCH_HEAD", "HEAD.lock", "packed-refs.lock", "packed-refs.new", "refs/heads/main.lock", "refs/heads/feature/x.lock",
			"objects/tmp_obj_a1B2c3", "objects/" + commit[:2] + "/tmp_obj_a1B2c3", "objects/pack/tmp_pack_a1B2c3", "objects/maintenance.lock",
			"description", "info/exclude",
		} {
			empty(t, filepath.Join(mirror, file))
		}
		info, err := os.Stat(mirror)
		if err != nil {
			t.Fatal(err)
		}
		before[name] = info
	}
	cloned := w.log.Count(`msg="cloned `)
	m := w.start()
	m.awaitReady()
	for name, info := range before {
		if now, err := os.Stat(w.mirrorOf(name)); err != nil || !os.SameFile(info, now) {
			t.Errorf("the mirror of %s is another one (%v)", name, err)
		}
	}
	if w.log.Count("is damaged") != 0 || w.log.Count(`msg="cloned `) != cloned {
		t.Error(w.log)
	}
}

func TestAnEmptiedFileIsFetchedAgain(t *testing.T) {
	w := newWorld(t, "artifacts", "images")
	w.paths, w.images = []string{jar, pom}, []string{w.blob, w.manifest}
	first := w.start()
	first.wantArtifact(jar)
	first.wantImage()
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{
		filepath.Join(w.s.ArtifactsDir, "registry", jar),
		filepath.Join(w.s.ImagesDir, "blobs/sha256", strings.TrimPrefix(w.blob, "sha256:")),
	} {
		if _, err := os.Stat(file); err != nil {
			t.Fatal(err)
		}
		empty(t, file)
	}
	second := w.start()
	for range 2 {
		second.wantArtifact(jar)
		second.wantImage()
	}
	if n := w.times(jar); n != 2 {
		t.Errorf("the jar was fetched %d times", n)
	}
	if n := w.registry.Count(http.MethodGet, image+"/blobs/"+w.blob); n != 2 {
		t.Errorf("the blob was fetched %d times", n)
	}
}

package gitstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// suite is a store in front of a githost with one repository, alpha.
type suite struct {
	*testing.T
	p     *standin.Platform
	log   *standin.Log
	home  string // the git children's
	data  string
	git   *Runner
	store *Store
	alpha platform.Repo
}

func newSuite(t *testing.T) *suite {
	s := &suite{T: t, p: standin.NewPlatform(t), log: &standin.Log{}, home: t.TempDir(), data: filepath.Join(t.TempDir(), "data")}
	s.alpha = s.repo("alpha")
	s.use("git", time.Minute)
	return s
}

// use gives the suite a new store that runs git, or a script in its place.
func (s *suite) use(git string, limit time.Duration) {
	env := append(standin.GitEnv(s.home), "GIT_CONFIG_GLOBAL="+filepath.Join(s.home, "config"))
	s.git = NewRunner(git, env, limit)
	s.store = New(Config{DataDir: s.data, GithostURL: s.p.GithostURL(), Git: s.git, Tokens: s.p.Tokens(), Log: s.log.Logger()})
	store := s.store
	s.Cleanup(func() { store.Stop(); store.Wait() })
}

// wrap is use with a script that ends in the real git. before runs first and sees
// git's arguments.
func (s *suite) wrap(before string, limit time.Duration) {
	real, err := exec.LookPath("git")
	if err != nil {
		s.Fatal(err)
	}
	s.use(standin.Script(s, before+"\nexec "+real+` "$@"`), limit)
}

func (s *suite) repo(name string) platform.Repo {
	return platform.Repo{ID: "id-" + name, ProjectID: s.p.ProjectID, Name: name}
}

func (s *suite) sync(repo platform.Repo) {
	s.Helper()
	if held, err := s.store.Sync(s.Context(), repo); err != nil || !held {
		s.Fatal(held, err)
	}
}

// fails expects an error with part in it, and answers held.
func (s *suite) fails(repo platform.Repo, part string) (held bool) {
	s.Helper()
	held, err := s.store.Sync(s.Context(), repo)
	if err == nil || !strings.Contains(err.Error(), part) {
		s.Fatalf("%v does not contain %q", err, part)
	}
	return held
}

// refs are a repository's refs with their ids.
func refs(t testing.TB, bare string) string {
	t.Helper()
	return standin.Git(t, bare, "for-each-ref", "--format=%(refname) %(objectname)")
}

// same expects the mirror to be whole and to have exactly the githost's refs.
func (s *suite) same(name string) {
	s.Helper()
	mirror := s.store.Path(s.repo(name))
	standin.Git(s, mirror, "fsck", "--strict", "--connectivity-only")
	if got, want := refs(s, mirror), refs(s, s.p.Bare(name)); got != want {
		s.Fatalf("the mirror has\n%s\nthe githost\n%s", got, want)
	}
}

// tree is every directory entry below the data directory, down to depth.
func (s *suite) tree(depth int) []string {
	var all []string
	_ = filepath.WalkDir(s.data, func(path string, _ fs.DirEntry, err error) error {
		short, _ := filepath.Rel(s.data, path)
		if err == nil && short != "." {
			all = append(all, strings.ReplaceAll(short, s.p.ProjectID, "<p>"))
			if strings.Count(short, "/") == depth-1 {
				if info, err := os.Lstat(path); err == nil && info.IsDir() {
					return filepath.SkipDir
				}
			}
		}
		return nil
	})
	return all
}

func (s *suite) wantTree(want ...string) {
	s.Helper()
	if got := s.tree(2); !slices.Equal(got, want) {
		s.Fatalf("on disk: %q, want %q", got, want)
	}
}

func write(t testing.TB, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t testing.TB, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestACloneIsAMirrorAsJavasIs(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/feature/x", "more")
	standin.Commit(t, s.p.Bare("alpha"), "refs/notes/n", "a note")
	standin.Git(t, s.p.Bare("alpha"), "tag", "v1", "main")
	args := filepath.Join(t.TempDir(), "args")
	s.wrap(`echo "$@" >> `+args, time.Minute)
	if s.store.Held(s.alpha) {
		t.Fatal("held before the clone")
	}
	s.sync(s.alpha)
	s.wantTree("<p>", "<p>/alpha.git")
	s.same("alpha")

	mirror := s.store.Path(s.alpha)
	url := s.p.GithostURL() + "/" + s.p.ProjectID + "/alpha"
	// The image's git (2.49) adds tagOpt, which says nothing here: every fetch spells
	// the url and +refs/*:refs/*, so it reads nothing of this remote.
	config := strings.Replace(read(t, mirror+"/config"), "\ttagOpt = --no-tags\n", "", 1)
	if got, want := config, "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"+
		"[remote \"origin\"]\n\turl = "+url+"\n\tfetch = +refs/*:refs/*\n\tmirror = true\n"; got != want {
		t.Errorf("config:\n%s", got)
	}
	if bitmaps, _ := filepath.Glob(mirror + "/objects/pack/*.bitmap"); len(bitmaps) != 1 {
		t.Error("bitmaps:", bitmaps)
	}
	s.sync(s.alpha)
	want := fmt.Sprintf("clone --mirror --quiet %[1]s %[2]s/.alpha.git.clone\n"+
		"-C %[2]s/.alpha.git.clone -c pack.threads=1 repack -a -d -b -q\n"+
		"-C %[2]s/alpha.git fetch --prune --quiet %[1]s +refs/*:refs/*\n", url, filepath.Dir(mirror))
	if got := read(t, args); !strings.HasPrefix(got, want) {
		t.Errorf("git ran as\n%s\nwant\n%s", got, want)
	}
	if s.log.Count("cloned "+s.alpha.Label()+" in ") != 1 || s.log.Count("fetched "+s.alpha.Label()+" in ") != 1 {
		t.Error(s.log)
	}
	// The token reached the githost and nothing else.
	for _, request := range s.p.Requests() {
		if !strings.HasSuffix(request, " Bearer "+s.p.Token()) {
			t.Error(request)
		}
	}
	if len(s.p.Requests()) < 4 || strings.Contains(read(t, args)+s.log.String(), "minted-token") {
		t.Error("requests: ", len(s.p.Requests()))
	}
	if out, err := exec.Command("grep", "-r", "minted-token\\|extraHeader", s.data).Output(); err == nil {
		t.Errorf("the token is on disk: %s", out)
	}
}

func TestAnEmptyRepositoryIsAMirrorAndGetsItsFirstPush(t *testing.T) {
	s := newSuite(t)
	standin.Bare(t, s.p.Bare("alpha"))
	s.sync(s.alpha)
	s.sync(s.alpha)
	if !s.store.Held(s.alpha) || strings.Contains(s.log.String(), "level=WARN") {
		t.Error(s.log)
	}
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", "first")
	s.sync(s.alpha)
	s.same("alpha")
	if head := read(t, s.store.Path(s.alpha)+"/HEAD"); head != "ref: refs/heads/main\n" {
		t.Error(head)
	}
}

func TestAFetchFollowsDeletedAndForceMovedRefs(t *testing.T) {
	s := newSuite(t)
	bare := s.p.Bare("alpha")
	s.p.Seed("alpha")
	for _, ref := range []string{"refs/heads/gone", "refs/heads/moved", "refs/heads/a", "refs/tags/moved", "refs/tags/gone"} {
		standin.Commit(t, bare, ref, ref)
	}
	s.sync(s.alpha)
	standin.Git(t, bare, "update-ref", "-d", "refs/heads/gone")
	standin.Git(t, bare, "update-ref", "-d", "refs/tags/gone")
	standin.Git(t, bare, "update-ref", "refs/heads/moved", "main")
	standin.Git(t, bare, "update-ref", "refs/tags/moved", "main")
	// A branch where a directory was needed, and the other way round.
	standin.Git(t, bare, "update-ref", "-d", "refs/heads/a")
	standin.Commit(t, bare, "refs/heads/a/b", "below")
	s.sync(s.alpha)
	s.same("alpha")
	standin.Git(t, bare, "update-ref", "-d", "refs/heads/a/b")
	standin.Commit(t, bare, "refs/heads/a", "again")
	s.sync(s.alpha)
	s.same("alpha")
}

// As in Java: HEAD is what it was at the clone, even when that branch is gone.
func TestAChangedDefaultBranchLeavesTheMirrorsHeadAsItIs(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	standin.Git(t, s.p.Bare("alpha"), "branch", "-m", "main", "trunk")
	standin.Git(t, s.p.Bare("alpha"), "symbolic-ref", "HEAD", "refs/heads/trunk")
	s.sync(s.alpha)
	s.same("alpha")
	if head := read(t, s.store.Path(s.alpha)+"/HEAD"); head != "ref: refs/heads/main\n" {
		t.Error(head)
	}
}

func TestARefusedTokenIsReplacedOnce(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", "second")
	s.p.RevokeTokens()
	s.sync(s.alpha)
	s.same("alpha")

	// Every token refused: one more is asked for, and none is told of, though this
	// githost sends back what it got.
	before := len(s.p.Requests())
	s.p.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		http.Error(w, "you sent "+r.Header.Get("Authorization")+" or "+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), 401)
		return true
	})
	if !s.fails(s.alpha, "fetch of "+s.alpha.Label()+" failed after ") {
		t.Error("the mirror is given up")
	}
	if s.fails(s.repo("beta"), "clone of ") {
		t.Error("held without a mirror")
	}
	if asked := len(s.p.Requests()) - before; asked < 4 || asked > 8 {
		t.Error(asked, "requests")
	}
	s.same("alpha")
	s.wantTree("<p>", "<p>/alpha.git")
	if _, err := s.store.Sync(t.Context(), s.alpha); strings.Contains(err.Error()+s.log.String(), "minted-token") {
		t.Error("a token was told")
	}
}

func TestATokenThatCannotBeHadFailsTheSync(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	dead := standin.NewPlatform(t)
	dead.Origin = "http://127.0.0.1:1"
	s.store.c.Tokens = dead.Tokens()
	if !s.fails(s.alpha, "no token for githost: ") || s.fails(s.repo("beta"), "no token for githost: ") {
		t.Error("held is wrong")
	}
}

func TestAFetchThatFailsLeavesTheMirrorAsItWas(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	want := refs(t, s.store.Path(s.alpha))
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", "second")
	answers := map[string]http.HandlerFunc{
		"404": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) },
		"503": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) },
		"403": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) },
		"200 of something else": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>\nfatal: not a git repository\n</html>\n"))
		},
		"reset": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"a remote error": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write([]byte("001e# service=git-upload-pack\n0000" + "0030ERR fatal: not a git repository: 'whatever'\n"))
		},
	}
	for name, answer := range answers {
		s.p.Intercept(func(w http.ResponseWriter, r *http.Request) bool { answer(w, r); return true })
		if !s.fails(s.alpha, "fetch of ") {
			t.Error(name, "gives the mirror up")
		}
		if got := refs(t, s.store.Path(s.alpha)); got != want {
			t.Error(name, got)
		}
	}
	// A githost that dies while it sends the pack.
	s.p.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte("command=fetch")) {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_, _ = w.Write([]byte("000dpackfile\n0010\x01PACK\x00\x00\x00\x02"))
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		return false
	})
	s.fails(s.alpha, "fetch of ")
	if got := refs(t, s.store.Path(s.alpha)); got != want {
		t.Error(got)
	}
	s.p.Intercept(nil)
	s.sync(s.alpha)
	s.same("alpha")
}

func TestAGithostThatHangsIsLeftAfterTheLimit(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	s.p.Intercept(func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true })
	s.use("git", time.Second)
	if !s.fails(s.alpha, "(exit -1): git ran past its 1 s bound") {
		t.Error("the mirror is given up")
	}
	if s.fails(s.repo("beta"), "(exit -1): git ran past its 1 s bound") {
		t.Error("held")
	}
	s.wantTree("<p>", "<p>/alpha.git")
}

func TestAStopEndsACloneAndTheNextStartSweeps(t *testing.T) {
	for _, during := range []string{"clone", "repack"} {
		s := newSuite(t)
		s.p.Seed("alpha")
		started := filepath.Join(t.TempDir(), "started")
		s.wrap(`case "$*" in *`+during+`*) mkdir -p `+s.data+"/"+s.p.ProjectID+`/.alpha.git.clone; touch `+started+`; sleep 60;; esac`, time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() {
			_, err := s.store.Sync(ctx, s.alpha)
			done <- err
		}()
		standin.Await(t, during, func() bool { _, err := os.Stat(started); return err == nil })
		cancel()
		if err := <-done; err == nil {
			t.Fatal("no error")
		}
		if s.store.Held(s.alpha) {
			t.Fatal("half a clone is held")
		}
		s.use("git", time.Minute)
		s.store.Sweep(t.Context())
		s.wantTree("<p>")
		s.sync(s.alpha)
		s.same("alpha")
	}
}

func TestAMirrorThatIsNoRepositoryIsClonedAgain(t *testing.T) {
	for name, damage := range map[string]func(mirror string) error{
		// What a removal of the Java daemon that was cut short leaves.
		"no refs":    func(m string) error { return os.RemoveAll(m + "/refs") },
		"empty head": func(m string) error { return os.Truncate(m+"/HEAD", 0) },
		"head alone": func(m string) error { return errors.Join(os.RemoveAll(m+"/refs"), os.RemoveAll(m+"/objects")) },
		"no head":    func(m string) error { return os.Remove(m + "/HEAD") },
		"a file":     func(m string) error { return errors.Join(os.RemoveAll(m), os.WriteFile(m, nil, 0o600)) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSuite(t)
			s.p.Seed("alpha")
			s.sync(s.alpha)
			if err := damage(s.store.Path(s.alpha)); err != nil {
				t.Fatal(err)
			}
			s.p.Intercept(func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(503); return true })
			if s.fails(s.alpha, "clone of ") {
				t.Error("held, so nobody would try again")
			}
			s.p.Intercept(nil)
			s.sync(s.alpha)
			s.same("alpha")
			s.wantTree("<p>", "<p>/alpha.git")
		})
	}
}

// Not cloned again, but git fetches what is missing.
func TestLostObjectsAreFetchedAgain(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	packs, _ := filepath.Glob(s.store.Path(s.alpha) + "/objects/pack/*")
	for _, file := range packs {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	s.sync(s.alpha)
	s.same("alpha")
}

func TestTheLockOfAKilledGitDoesNotStopTheMirrorForGood(t *testing.T) {
	for _, lock := range []string{"refs/heads/main.lock", "packed-refs.lock", "packed-refs.new"} {
		s := newSuite(t)
		s.p.Seed("alpha")
		standin.Commit(t, s.p.Bare("alpha"), "refs/heads/gone", "x")
		s.sync(s.alpha)
		standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", "second")
		standin.Git(t, s.p.Bare("alpha"), "update-ref", "-d", "refs/heads/gone")
		write(t, filepath.Join(s.store.Path(s.alpha), lock), "")
		s.sync(s.alpha)
		s.same("alpha")
		if s.log.Count("removing "+s.alpha.RelativePath()+"/"+lock+", which a killed git left behind") != 1 {
			t.Error(lock, s.log)
		}
	}
}

func TestARepackThatFailsServesTheCloneAsItIs(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.wrap(`case "$*" in *repack*) echo "fatal: no memory" >&2; exit 128;; esac`, time.Minute)
	s.sync(s.alpha)
	s.same("alpha")
	if s.log.Count("repack of "+s.alpha.Label()+" failed after ") != 1 || s.log.Count("(exit 128), serving it as cloned: fatal: no memory") != 1 {
		t.Error(s.log)
	}
}

func TestADiskThatTakesNothingCostsNoMirror(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	blob := strings.Repeat("0123456789abcdef", 2<<10)
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", blob)
	want := refs(t, s.store.Path(s.alpha))
	// No file may grow at all: every write fails.
	s.wrap(`trap '' XFSZ; ulimit -f 0`, time.Minute)
	if !s.fails(s.alpha, "fetch of ") || refs(t, s.store.Path(s.alpha)) != want {
		t.Error("the mirror suffered")
	}
	if s.fails(s.repo("alpha2"), "clone of ") {
		t.Error("held")
	}
	s.wantTree("<p>", "<p>/alpha.git")
	s.use("git", time.Minute)
	s.sync(s.alpha)
	s.same("alpha")

	// A directory that cannot be written, which is no obstacle to root.
	if os.Getuid() == 0 {
		return
	}
	project := filepath.Dir(s.store.Path(s.alpha))
	if err := os.Chmod(project, 0o555); err != nil {
		t.Fatal(err)
	}
	s.fails(s.repo("beta"), "beta")
	s.store.Remove(s.alpha)
	if err := os.Chmod(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if s.log.Count("could not remove the mirror of "+s.alpha.Label()) != 1 {
		t.Error(s.log)
	}
	// A project whose directory cannot be made.
	write(t, s.data+"/other", "a file")
	if held, err := s.store.Sync(t.Context(), platform.Repo{ID: "x", ProjectID: "other", Name: "n"}); held || !strings.HasPrefix(err.Error(), "cannot prepare ") {
		t.Error(held, err)
	}
}

func TestOnlyWhatThisStoreMakesIsListedAndSwept(t *testing.T) {
	s := newSuite(t)
	if s.store.Sweep(t.Context()); len(s.store.OnDisk()) != 0 || s.log.String() != "" {
		t.Error("without a data directory: ", s.log)
	}
	for _, file := range []string{
		"p/a.git/HEAD", "p/half.git/objects/x", // listed
		"p/.b.git.clone/HEAD", "p/.a.git.clone/x/y", // swept
		"p/c.git.git/HEAD", "p/.d.git/HEAD", "p/e/HEAD", "p/.git/HEAD", "p/ä.git/HEAD",
		".p/a.git/HEAD", ".p/.a.git.clone/HEAD", "lost+found/a.git/HEAD", "HEAD.git/HEAD",
		"p/..git.clone/x", "p/.a.git.git.clone/x", "p/a.git.clone/x", "p/.a.git.clones/x",
		"p/.file.git.clone", "p/file.git", "elsewhere/z.git/HEAD",
	} {
		write(t, filepath.Join(s.data, file), "x")
	}
	outside := t.TempDir()
	write(t, outside+"/m.git/HEAD", "x")
	write(t, outside+"/.m.git.clone/HEAD", "x")
	if err := errors.Join(os.Symlink(outside, s.data+"/linked"), os.Symlink(outside+"/m.git", s.data+"/p/link.git")); err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, repo := range s.store.OnDisk() {
		if repo.ID != "on-disk:"+repo.Label() {
			t.Error(repo)
		}
		found = append(found, repo.RelativePath())
	}
	if want := []string{"elsewhere/z.git", "p/a.git", "p/half.git"}; !slices.Equal(found, want) {
		t.Errorf("listed %q", found)
	}
	before := s.tree(9)
	s.store.Sweep(t.Context())
	left := s.tree(9)
	gone := slices.DeleteFunc(before, func(path string) bool { return slices.Contains(left, path) })
	if want := []string{"p/.a.git.clone", "p/.a.git.clone/x", "p/.a.git.clone/x/y", "p/.b.git.clone", "p/.b.git.clone/HEAD"}; !slices.Equal(gone, want) {
		t.Errorf("swept %q", gone)
	}
	if _, err := os.Stat(outside + "/.m.git.clone/HEAD"); err != nil {
		t.Error("swept through a link")
	}
}

func TestTheSweepTakesOnlyAMirrorWithAFileThatWasEmptied(t *testing.T) {
	const object = "objects/ab/0123456789abcdef0123456789abcdef012345"
	outside := t.TempDir()
	write(t, outside+"/heads/main", "")
	write(t, outside+"/ab/"+filepath.Base(object), "")
	link := func(name string) func(string) error {
		return func(mirror string) error {
			return errors.Join(os.RemoveAll(filepath.Join(mirror, name)), os.Symlink(outside, filepath.Join(mirror, name)))
		}
	}
	plant := func(names ...string) func(string) error {
		return func(mirror string) error {
			for _, name := range names {
				write(t, filepath.Join(mirror, name), "")
			}
			return nil
		}
	}
	for name, c := range map[string]struct {
		plant func(mirror string) error
		gone  string // the file that the log names
	}{
		"an object":      {plant(object), object},
		"a deep ref":     {plant("refs/merge-requests/1/a.b"), "refs/merge-requests/1/a.b"},
		"packed refs":    {plant("packed-refs"), "packed-refs"},
		"the head":       {plant("HEAD"), "HEAD"},
		"nothing":        {plant(), ""},
		"left by a kill": {plant("HEAD.lock", "packed-refs.lock", "packed-refs.new", "refs/heads/x.lock", "objects/ab/tmp_obj_x1", "objects/tmp_obj_x1", "objects/pack/tmp_pack_x1"), ""},
		"no part of git's": {plant("FETCH_HEAD", "refs/heads/.nfs01", "refs/.x/main", "x/HEAD", "x/refs/heads/main", "logs/refs/heads/main",
			"objects/ab/x", "objects/xy/"+filepath.Base(object), "objects/info/packs", "objects/tmp_objdir-incoming-x/ab/"+filepath.Base(object)), ""},
		"empty folders":      {func(m string) error { return os.MkdirAll(m+"/refs/heads/feature/x", 0o755) }, ""},
		"no refs":            {func(m string) error { return os.RemoveAll(m + "/refs") }, ""},
		"a link of a ref":    {func(m string) error { return os.Symlink(outside+"/heads/main", m+"/refs/heads/link") }, ""},
		"a link of the refs": {link("refs"), ""},
		"a link of objects":  {link("objects"), ""},
		"a link of an object": {func(m string) error {
			return errors.Join(os.MkdirAll(m+"/objects/ab", 0o755), os.Symlink(outside+"/heads/main", m+"/"+object))
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSuite(t)
			s.p.Seed("alpha")
			s.p.Seed("beta")
			s.sync(s.alpha)
			s.sync(s.repo("beta"))
			if err := c.plant(s.store.Path(s.alpha)); err != nil {
				t.Fatal(err)
			}
			before := s.tree(9)
			s.store.Sweep(t.Context())
			if c.gone == "" {
				if left := s.tree(9); !slices.Equal(left, before) || strings.Contains(s.log.String(), "WARN") {
					t.Error(left, s.log)
				}
			} else {
				s.wantTree("<p>", "<p>/beta.git")
				if s.log.Count("the mirror of "+s.alpha.Label()+" is damaged, removing it to clone it again: "+c.gone+" is empty") != 1 {
					t.Error(s.log)
				}
				s.sync(s.alpha)
				s.same("alpha")
			}
			s.same("beta")
		})
	}
	if _, err := os.Stat(outside + "/heads/main"); err != nil {
		t.Error("the sweep followed a link out of the store")
	}
}

func TestTheSweepKeepsWhatItCannotReadAndEndsWithItsContext(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	heads := s.store.Path(s.alpha) + "/refs/heads"
	write(t, heads+"/main", "")
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if s.store.Sweep(stopped); !s.store.Held(s.alpha) || strings.Contains(s.log.String(), "WARN") {
		t.Error("a sweep that was stopped went on: ", s.log)
	}
	// A directory that cannot be read, which is no obstacle to root.
	if os.Getuid() == 0 {
		return
	}
	if err := os.Chmod(heads, 0); err != nil {
		t.Fatal(err)
	}
	s.store.Sweep(t.Context())
	if err := os.Chmod(heads, 0o755); err != nil {
		t.Fatal(err)
	}
	if !s.store.Held(s.alpha) || s.log.Count("could not look at every file of the mirror of "+s.alpha.Label()) != 1 || s.log.Count("WARN") != 1 {
		t.Error(s.log)
	}
}

// git itself leaves no file empty that the sweep looks at.
func TestAMirrorWhoseLastRefIsGoneIsNotDamaged(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	standin.Git(t, s.store.Path(s.alpha), "pack-refs", "--all")
	standin.Git(t, s.p.Bare("alpha"), "update-ref", "-d", "refs/heads/main")
	s.sync(s.alpha)
	s.store.Sweep(t.Context())
	if refs(t, s.store.Path(s.alpha)) != "" || strings.Contains(s.log.String(), "WARN") {
		t.Error(s.log)
	}
}

func TestARemovalTakesTheMirrorAndTheEmptyProject(t *testing.T) {
	s := newSuite(t)
	a, b := platform.Repo{ID: "a", ProjectID: "p", Name: "a"}, platform.Repo{ID: "b", ProjectID: "p", Name: "b"}
	for _, r := range []platform.Repo{a, b} {
		write(t, s.store.Path(r)+"/HEAD", "x")
		write(t, s.store.Path(r)+"/refs/heads/main", "x")
	}
	write(t, s.data+"/p/.a.git.clone/old", "x")
	s.store.Remove(a)
	s.wantTree("p", "p/b.git")
	s.store.Remove(a)
	s.store.Remove(b)
	s.wantTree()
	s.store.Remove(b)
	if s.log.Count("removed the mirror of project p repository a, which the listing no longer names") != 1 ||
		s.log.Count("\n") != 2 {
		t.Error(s.log)
	}
}

func TestTheUpkeepPacksWhatFetchesLeftLoose(t *testing.T) {
	s := newSuite(t)
	// The git children read their user's configuration, as in Java.
	write(t, filepath.Join(s.home, "config"), "[gc]\n\tauto = 1\n")
	s.p.Seed("alpha")
	s.sync(s.alpha)
	mirror := s.store.Path(s.alpha)
	// git estimates the number of loose objects by those in objects/17.
	for n, found := 0, 0; found < 3; n++ {
		text := fmt.Sprint(n)
		if id := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(text), text))); id[0] == 0x17 {
			found++
			write(t, filepath.Join(s.home, text), text)
			standin.Git(t, mirror, "hash-object", "-w", filepath.Join(s.home, text))
		}
	}
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", "second")
	s.sync(s.alpha)
	standin.Await(t, "the pushed objects to be packed", func() bool {
		loose, _ := filepath.Glob(mirror + "/objects/[0-9a-f][0-9a-f]/*")
		return !slices.ContainsFunc(loose, func(path string) bool { return filepath.Base(filepath.Dir(path)) != "17" })
	})
	s.store.Stop()
	s.store.Wait()
	s.same("alpha")
	if strings.Contains(s.log.String(), "level=WARN") {
		t.Error(s.log)
	}
}

func TestTheUpkeepHoldsUpNoFetchAndEndsForARemoval(t *testing.T) {
	asInit(t)
	s := newSuite(t)
	s.p.Seed("alpha")
	s.p.Seed("beta")
	file := filepath.Join(t.TempDir(), "pids")
	s.wrap(`case "$*" in *maintenance*) echo $$ >> `+file+`; sleep 60;; esac`, time.Minute)
	for _, name := range []string{"alpha", "beta"} {
		s.sync(s.repo(name))
		s.sync(s.repo(name))
	}
	ids := pids(t, file, 1)
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", "second")
	s.sync(s.alpha) // beside the upkeep of alpha
	s.same("alpha")
	s.store.Remove(s.alpha)
	wantGone(t, ids)
	s.wantTree("<p>", "<p>/beta.git")
	ids = pids(t, file, 2) // beta's turn; alpha's second is dropped
	s.store.Stop()
	s.store.Wait()
	wantGone(t, ids)
	s.sync(s.repo("beta"))
	s.store.Wait()
	if len(pids(t, file, 2)) != 2 || strings.Contains(s.log.String(), "level=WARN") {
		t.Error(s.log)
	}
}

func TestAnUpkeepThatFailsIsToldAndHarmsNothing(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.wrap(`case "$*" in *maintenance*) echo "error: no" >&2; exit 1;; esac`, time.Minute)
	s.sync(s.alpha)
	s.sync(s.alpha)
	standin.Await(t, "the warning", func() bool { return s.log.Count("the upkeep of "+s.alpha.Label()+" failed after ") == 1 })
	s.same("alpha")
}

// packed has pushes fetched until the upkeep packs them into one: git thinks two
// packs enough here.
func (s *suite) packed() bool {
	s.Helper()
	mirror := s.store.Path(s.alpha)
	standin.Git(s, mirror, "config", "gc.autoPackLimit", "2")
	standin.Git(s, mirror, "config", "fetch.unpackLimit", "1")
	for i := range 6 {
		standin.Commit(s, s.p.Bare("alpha"), "refs/heads/main", fmt.Sprint("push ", i))
		s.sync(s.alpha)
		standin.Await(s, "the upkeep to be idle", func() bool {
			s.store.upkeep.mu.Lock()
			defer s.store.upkeep.mu.Unlock()
			return !s.store.upkeep.working
		})
	}
	s.same("alpha")
	packs, _ := filepath.Glob(mirror + "/objects/pack/*.pack")
	return len(packs) <= 3
}

// Workspaces hold hardlinks to a mirror's packs (qits-5400): a big one that the upkeep
// wrote anew would be on the disk twice. The mirror is one of an earlier version, whose
// config file says nothing of it.
func TestTheUpkeepKeepsABigPackAndJoinsTheSmallOnes(t *testing.T) {
	s := newSuite(t)
	big := make([]byte, 2<<20)
	_, _ = rand.Read(big)
	s.p.Seed("alpha")
	standin.CommitFile(t, s.p.Bare("alpha"), "refs/heads/main", "big", big)
	s.sync(s.alpha)
	dir := s.store.Path(s.alpha) + "/objects/pack/"
	packs, _ := filepath.Glob(dir + "*.pack")
	if len(packs) != 1 {
		t.Fatal(packs)
	}
	stem := strings.TrimSuffix(packs[0], ".pack")
	before := map[string]fs.FileInfo{}
	for _, end := range []string{".pack", ".idx", ".bitmap"} {
		info, err := os.Stat(stem + end)
		if err != nil {
			t.Fatal(err)
		}
		before[end] = info
	}

	asked := filepath.Join(t.TempDir(), "asked")
	s.wrap(`case "$*" in *maintenance*) git config gc.bigPackThreshold >> `+asked+`;; esac`, time.Minute) // the next start
	s.store.bigPack = "1m"
	if !s.packed() { // six pushes, of a pack each
		t.Error("the small packs were not joined:", s.log)
	}
	for end, info := range before {
		if now, err := os.Stat(stem + end); err != nil || !os.SameFile(info, now) {
			t.Errorf("the big pack's %s was written anew: %v", end, err)
		}
	}
	standin.Git(t, s.store.Path(s.alpha), "fsck", "--strict")

	// And a store as the daemon makes it has git keep packs from 100 MB on.
	s.use(s.git.git, time.Minute)
	s.sync(s.alpha)
	standin.Await(t, "the upkeep", func() bool { return strings.HasSuffix(read(t, asked), "1m\n100m\n") })
}

// A git that finds maintenance.lock does nothing and exits with 0. A kill leaves it
// behind, and then no upkeep would ever run again.
func TestTheLockOfAKilledUpkeepDoesNotStopTheUpkeepForGood(t *testing.T) {
	for _, lock := range []string{"objects/maintenance.lock", "packed-refs.lock"} {
		s := newSuite(t)
		s.p.Seed("alpha")
		s.sync(s.alpha)
		write(t, filepath.Join(s.store.Path(s.alpha), lock), "")
		if !s.packed() {
			t.Error(lock, "stopped the upkeep:", s.log)
		}
		// git 2.39 fails on packed-refs.lock, 2.49 packs no refs here and is not stopped.
		if strings.HasPrefix(lock, "objects/") && s.log.Count("removing "+s.alpha.RelativePath()+"/"+lock+", which a killed git left behind") != 1 {
			t.Error(lock, s.log)
		}
	}
}

func TestAKillDuringTheUpkeepLeavesALockThatTheNextStartDeletes(t *testing.T) {
	s := newSuite(t)
	s.p.Seed("alpha")
	s.sync(s.alpha)
	mirror := s.store.Path(s.alpha)
	lock := mirror + "/objects/maintenance.lock"
	standin.Git(t, mirror, "config", "gc.autoPackLimit", "1")
	standin.Git(t, mirror, "config", "fetch.unpackLimit", "1")
	// Real git, killed by its own hook while it holds the lock.
	pid, hook := filepath.Join(s.home, "pid"), mirror+"/hooks/pre-auto-gc"
	write(t, hook, "#!/bin/sh\nkill -9 $(cat "+pid+")\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	s.wrap(`case "$*" in *maintenance*) echo $$ > `+pid+`;; esac`, time.Minute)
	standin.Commit(t, s.p.Bare("alpha"), "refs/heads/main", "second")
	s.sync(s.alpha)
	standin.Await(t, "the kill", func() bool { return s.log.Count("the upkeep of "+s.alpha.Label()+" failed after ") == 1 })
	if _, err := os.Stat(lock); err != nil {
		t.Fatal("the kill left no lock, so this test shows nothing:", err, s.log)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	s.use("git", time.Minute) // the next start
	s.store.Sweep(t.Context())
	if _, err := os.Stat(lock); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the lock is still there")
	}
}

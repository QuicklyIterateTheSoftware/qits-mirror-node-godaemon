package gitsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/events"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// world is a node over a listing that the test decides.
type world struct {
	*testing.T
	p     *standin.Platform // with a real githost; its listing is used only by wire
	log   *standin.Log
	data  string
	store *gitstore.Store
	node  *Node

	mu       sync.Mutex
	catalog  *platform.Catalog // nil: the listing is down
	panics   bool
	hold     chan struct{} // a reading waits for it
	readings int
}

// newWorld runs git, or a script in its place that finds the test's directory in
// $CONTROL.
func newWorld(t *testing.T, git, control string) *world {
	w := &world{T: t, p: standin.NewPlatform(t), log: &standin.Log{}, data: filepath.Join(t.TempDir(), "data")}
	runner := gitstore.NewRunner(git, append(standin.GitEnv(t.TempDir()), "CONTROL="+control), 30*time.Second)
	w.store = gitstore.New(gitstore.Config{DataDir: w.data, GithostURL: w.p.GithostURL(), Git: runner, Tokens: w.p.Tokens(), Log: w.log.Logger()})
	w.use(w.list)
	return w
}

// use gives the world a new node, as a start after a stop does.
func (w *world) use(list func(context.Context) (*platform.Catalog, error)) {
	w.node = NewNode(Config{List: list, Store: w.store, Parallelism: 2, Log: w.log.Logger(),
		FirstRetry: 100 * time.Millisecond, MaxRetry: 200 * time.Millisecond, ListingRetry: 50 * time.Millisecond})
	node := w.node
	w.Cleanup(func() {
		if !node.Stop(20 * time.Second) {
			w.Error("the node does not stop")
		}
	})
}

func (w *world) list(ctx context.Context) (*platform.Catalog, error) {
	w.mu.Lock()
	w.readings++
	catalog, panics, hold := w.catalog, w.panics, w.hold
	w.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if panics {
		panic("a bug")
	}
	if catalog == nil {
		return nil, errors.New("the listing is down")
	}
	return catalog, nil
}

func (w *world) read() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.readings
}

func (w *world) listing(c *platform.Catalog) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.catalog = c
}

// reads has the node read c and waits until it is through with it.
func (w *world) reads(c *platform.Catalog, all bool) {
	w.Helper()
	w.listing(c)
	w.node.refresh(all)
	w.idle()
}

// idle waits until no refresh and no job runs.
func (w *world) idle() {
	w.Helper()
	standin.Await(w, "the node to be idle", func() bool {
		w.node.mu.Lock()
		refreshing := w.node.refreshing
		w.node.mu.Unlock()
		w.node.queue.mu.Lock()
		defer w.node.queue.mu.Unlock()
		return !refreshing && len(w.node.queue.jobs) == 0
	})
}

// makeHeld puts a mirror there that only a script in git's place accepts.
func (w *world) makeHeld(repos ...platform.Repo) {
	w.Helper()
	for _, r := range repos {
		if err := os.MkdirAll(w.store.Path(r), 0o755); err != nil {
			w.Fatal(err)
		}
		touch(w, filepath.Join(w.store.Path(r), "HEAD"))
	}
}

// same expects the mirror to have exactly the githost's refs.
func (w *world) same(r platform.Repo) {
	w.Helper()
	refs := func(bare string) string {
		return standin.Git(w, bare, "for-each-ref", "--format=%(refname) %(objectname)")
	}
	if got, want := refs(w.store.Path(r)), refs(w.p.Bare(r.Name)); got != want {
		w.Fatalf("the mirror of %s has\n%s\nthe githost\n%s", r.Label(), got, want)
	}
}

func (w *world) repo(id, name string) platform.Repo {
	return platform.Repo{ID: id, ProjectID: w.p.ProjectID, Name: name}
}

func touch(t testing.TB, file string) {
	t.Helper()
	if err := os.WriteFile(file, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func there(file string) bool { _, err := os.Lstat(file); return err == nil }

// whole is a listing of which everything was read.
func whole(repos []platform.Repo, projects ...string) *platform.Catalog {
	all := map[string]bool{}
	for _, project := range projects {
		all[project] = true
	}
	return platform.NewCatalog(repos, nil, all, true)
}

func push(id string) string {
	return standin.Frame("SCMPublishCommit", map[string]string{"repoId": id})
}

// scripted is a git whose fetches are logged and wait while a file "hold" or
// "hold-<name>" exists.
const scripted = `
if [ "$3" = fetch ]; then
  name=$(basename "$2" .git)
  echo "$name" >> "$CONTROL/fetches"
  echo "$*" > "$CONTROL/args-$name"
  touch "$CONTROL/started-$name"
  while [ -e "$CONTROL/hold" ] || [ -e "$CONTROL/hold-$name" ]; do sleep 0.02; done
  if [ -f "$2/HEAD" ]; then touch "$CONTROL/intact-$name"; fi
fi
exit 0`

type scriptedWorld struct {
	*world
	control string
}

func newScripted(t *testing.T) scriptedWorld {
	control := t.TempDir()
	return scriptedWorld{newWorld(t, standin.Script(t, scripted), control), control}
}

func (w scriptedWorld) fetches() map[string]int {
	raw, _ := os.ReadFile(filepath.Join(w.control, "fetches"))
	counts := map[string]int{}
	for _, name := range strings.Fields(string(raw)) {
		counts[name]++
	}
	return counts
}

func (w scriptedWorld) fetchCount() int {
	sum := 0
	for _, n := range w.fetches() {
		sum += n
	}
	return sum
}

func (w scriptedWorld) has(name string) bool { return there(filepath.Join(w.control, name)) }

const inP1 = 8

// started is MirrorStartPassTest.setUp: eight held repositories and the mirror of
// a ninth that is gone.
func started(t *testing.T) (scriptedWorld, []platform.Repo, platform.Repo) {
	w := newScripted(t)
	var listed []platform.Repo
	for i := range inP1 {
		listed = append(listed, platform.Repo{ID: fmt.Sprint("r-", i), ProjectID: "p1", Name: fmt.Sprint("repo", i)})
	}
	gone := platform.Repo{ID: "r-gone", ProjectID: "p1", Name: "gone"}
	w.makeHeld(append(listed, gone)...)
	w.listing(whole(listed, "p1"))
	return w, listed, gone
}

// Java: MirrorStartPassTest.theStartAndTheFirstConnectTogetherFetchEveryRepositoryOnceAndRemoveOnce
func TestTheStartAndTheFirstConnectTogetherFetchEveryRepositoryOnceAndRemoveOnce(t *testing.T) {
	w, listed, gone := started(t)
	var both sync.WaitGroup
	both.Go(w.node.Start)
	both.Go(w.node.Connected)
	both.Wait()
	standin.Await(t, "the fetches", func() bool { return w.fetchCount() >= inP1 })
	w.idle()
	for _, r := range listed {
		if w.fetches()[r.Name] != 1 || !w.store.Held(r) {
			t.Error(r, w.fetches())
		}
	}
	if there(w.store.Path(gone)) || w.log.Count("removed the mirror of project p1 repository gone") != 1 {
		t.Error("the deleted repository's mirror is not removed once")
	}
	if w.read() > 2 {
		t.Error(w.read(), "readings")
	}
}

// Java: MirrorStartPassTest.aPassAskedWhileOneRunsRefetchesOnlyTheRepositoriesWhoseFetchHadBegun
func TestAPassAskedWhileOneRunsRefetchesOnlyTheRepositoriesWhoseFetchHadBegun(t *testing.T) {
	w, listed, gone := started(t)
	w.node.Start()
	standin.Await(t, "the removal", func() bool { return !there(w.store.Path(gone)) })
	w.idle()
	if w.fetchCount() != 0 || w.log.Count("the listing names 8 repositories; 0 not held yet, to clone") != 1 {
		t.Error("the start fetches", w.fetches(), w.log)
	}
	hold := filepath.Join(w.control, "hold")
	touch(t, hold)
	w.node.Connected()
	standin.Await(t, "two fetches", func() bool { return w.fetchCount() == 2 })
	running := w.fetches()
	w.node.Connected()
	standin.Await(t, "the second pass", func() bool { return w.log.Count("8 to sync") == 2 })
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	w.idle()
	for _, r := range listed {
		if got, want := w.fetches()[r.Name], 1+running[r.Name]; got != want {
			t.Errorf("%d fetches of %s, want %d", got, r.Name, want)
		}
	}
}

var (
	alpha = platform.Repo{ID: "r-alpha", ProjectID: "p1", Name: "alpha"}
	beta  = platform.Repo{ID: "r-beta", ProjectID: "p1", Name: "beta"}
	gamma = platform.Repo{ID: "r-gamma", ProjectID: "p2", Name: "gamma"}
)

// startOn is MirrorRemovalTest.start: three held mirrors, a start and a connect.
func startOn(t *testing.T, first *platform.Catalog) scriptedWorld {
	w := newScripted(t)
	w.makeHeld(alpha, beta, gamma)
	w.listing(first)
	w.node.Start()
	w.node.Connected()
	return w
}

// Java: MirrorRemovalTest.aRepositoryTheWholeListingNoLongerNamesIsRemovedAndOneStillListedIsKept
func TestARepositoryTheWholeListingNoLongerNamesIsRemovedAndOneStillListedIsKept(t *testing.T) {
	w := startOn(t, whole([]platform.Repo{beta}, "p1"))
	standin.Await(t, "the removals", func() bool { return !there(w.store.Path(alpha)) && !there(w.data+"/p2") })
	standin.Await(t, "beta's fetch", func() bool { return w.has("intact-beta") })
	w.idle()
	if !w.store.Held(beta) {
		t.Error("a listed repository is gone")
	}
	if args, _ := os.ReadFile(w.control + "/args-beta"); !strings.Contains(string(args), " fetch --prune ") {
		t.Errorf("%s", args)
	}
}

// Java: MirrorRemovalTest.aListingThatFailsRemovesNothing
func TestAListingThatFailsRemovesNothing(t *testing.T) {
	w := startOn(t, nil)
	standin.Await(t, "three readings", func() bool { return w.read() >= 3 })
	for _, r := range []platform.Repo{alpha, beta, gamma} {
		if !w.store.Held(r) {
			t.Error(r)
		}
	}
	if w.log.Count("the repository listing could not be read (the listing is down); trying again in 0 s") < 2 {
		t.Error(w.log)
	}
	if got := w.node.NotReadyBecause(); got != "the repository listing has not been read yet" {
		t.Error(got)
	}
}

// Java: MirrorRemovalTest.aListingThatIsNotWholeRemovesNothingOfWhatItCouldNotVouchFor
func TestAListingThatIsNotWholeRemovesNothingOfWhatItCouldNotVouchFor(t *testing.T) {
	w := startOn(t, platform.NewCatalog([]platform.Repo{beta}, nil, map[string]bool{"p1": false}, false))
	standin.Await(t, "beta's fetch", func() bool { return w.has("intact-beta") })
	w.idle()
	if !w.store.Held(alpha) || !w.store.Held(gamma) {
		t.Error("removed on a listing that is not whole")
	}
}

// Java: MirrorRemovalTest.aRemovalWaitsForTheFetchOfThatRepositoryThatIsRunning
func TestARemovalWaitsForTheFetchOfThatRepositoryThatIsRunning(t *testing.T) {
	w := newScripted(t)
	w.makeHeld(alpha, beta, gamma)
	hold := w.control + "/hold-alpha"
	touch(t, hold)
	w.listing(whole([]platform.Repo{alpha, beta, gamma}, "p1", "p2"))
	w.node.Start()
	w.node.Connected()
	standin.Await(t, "alpha's fetch", func() bool { return w.has("started-alpha") })
	w.listing(whole([]platform.Repo{beta, gamma}, "p1", "p2"))
	w.node.refresh(false)
	standin.Await(t, "the new listing", func() bool { return w.log.Count("the listing names 2 repositories") == 1 })
	time.Sleep(200 * time.Millisecond)
	if !w.store.Held(alpha) {
		t.Fatal("removed below a running fetch")
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	standin.Await(t, "the removal", func() bool { return !there(w.store.Path(alpha)) })
	if !w.has("intact-alpha") || !w.store.Held(beta) || !w.store.Held(gamma) {
		t.Error("the fetch lost its mirror, or another one went")
	}
}

// From here on: new tests.

func TestARemovalAsksTheNewestListingAgain(t *testing.T) {
	w := newScripted(t)
	w.makeHeld(alpha, beta, gamma)
	all := whole([]platform.Repo{alpha, beta, gamma}, "p1", "p2")
	w.reads(all, false)
	touch(t, w.control+"/hold-alpha")
	w.node.Frame(push("r-alpha"))
	standin.Await(t, "alpha's fetch", func() bool { return w.has("started-alpha") })
	w.listing(whole([]platform.Repo{beta, gamma}, "p1", "p2"))
	w.node.refresh(false)
	standin.Await(t, "the listing without it", func() bool { return w.log.Count("the listing names 2 repositories") == 1 })
	// The removal waits. Before it runs, a listing that is not whole comes in.
	w.listing(platform.NewCatalog([]platform.Repo{beta}, nil, map[string]bool{"p1": false}, false))
	w.node.refresh(false)
	standin.Await(t, "the odd listing", func() bool { return w.log.Count("the listing names 1 repositories") == 1 })
	if err := os.Remove(w.control + "/hold-alpha"); err != nil {
		t.Fatal(err)
	}
	w.idle()
	if !w.store.Held(alpha) {
		t.Error("removed though the newest listing does not vouch for it")
	}
}

func TestAPanicInARefreshIsLoggedAndTheRefreshIsDoneAgain(t *testing.T) {
	w := newScripted(t)
	w.makeHeld(alpha, beta, gamma)
	w.panics = true
	w.node.Start()
	standin.Await(t, "two tries", func() bool {
		return w.log.Count("a refresh of the listing could not be finished; trying again in 0 s") >= 2
	})
	w.mu.Lock()
	w.panics, w.catalog = false, whole([]platform.Repo{alpha, beta}, "p1")
	w.mu.Unlock()
	standin.Await(t, "the removal", func() bool { return !there(w.store.Path(gamma)) })
	w.idle()
	if w.fetchCount() != 2 {
		t.Error("not everything was synced after an unfinished refresh:", w.fetches())
	}
	w.node.refresh(false)
	w.idle()
	if w.log.Count("0 not held yet, to clone") != 1 {
		t.Error("no refresh any more", w.log)
	}
}

func TestManyReconnectsMakeOneMoreRefresh(t *testing.T) {
	w, listed, _ := started(t)
	w.hold = make(chan struct{})
	w.node.Start()
	standin.Await(t, "the first reading", func() bool { return w.read() == 1 })
	for range 500 {
		w.node.Disconnected()
		w.node.Connected()
		w.node.Frame(standin.Frame("RepositoryDeleted", nil))
	}
	close(w.hold)
	w.idle()
	if w.read() != 2 || w.fetchCount() != len(listed) || w.node.NotReadyBecause() != "" {
		t.Error(w.read(), w.fetches(), w.node.NotReadyBecause())
	}
	// A full refresh asked for in between stays a full one.
	w.mu.Lock()
	w.hold = make(chan struct{})
	hold := w.hold
	w.mu.Unlock()
	w.node.refresh(false)
	w.node.refresh(true)
	w.node.refresh(false)
	close(hold)
	w.idle()
	if w.read() != 4 || w.fetchCount() != 2*len(listed) {
		t.Error(w.read(), w.fetches())
	}
}

func TestAFailedFetchIsRepeated(t *testing.T) {
	w := newWorld(t, "git", "")
	a := w.repo("r-a", "alpha")
	w.p.Seed("alpha")
	w.listing(whole([]platform.Repo{a}, w.p.ProjectID))
	w.node.Start()
	w.node.Connected()
	w.idle()
	w.same(a)
	// The githost fails twice, and the event comes once.
	fails, asked := make(chan struct{}, 2), make(chan struct{})
	w.p.Intercept(func(rw http.ResponseWriter, _ *http.Request) bool {
		select {
		case fails <- struct{}{}:
			rw.WriteHeader(503)
			return true
		default:
			<-asked // the third time it waits until the test has looked
			return false
		}
	})
	commit := standin.Commit(t, w.p.Bare("alpha"), "refs/heads/main", "pushed")
	w.node.Frame(push("r-a"))
	standin.Await(t, "two failures", func() bool { return w.log.Count("fetching "+a.Label()+" again in ") == 2 })
	if why := w.node.NotReadyBecause(); why != "" {
		t.Error("the part is not ready while a fetch is repeated: ", why)
	}
	if _, ok := w.node.Servable(w.p.ProjectID, "alpha"); !ok {
		t.Error("the mirror is not served while its fetch is repeated")
	}
	close(asked)
	standin.Await(t, "the pushed commit", func() bool {
		return standin.Git(t, w.store.Path(a), "rev-parse", "refs/heads/main") == commit
	})
	w.idle()
	w.same(a)
	if why := w.node.NotReadyBecause(); why != "" || len(w.node.retries) != 0 || w.log.Count("fetch of ") != 2 {
		t.Error(why, w.node.retries, w.log)
	}
}

func TestAFailedSyncIsRepeatedWithOneTimer(t *testing.T) {
	for what, held := range map[string]bool{"clone": false, "fetch": true} {
		t.Run(what, func(t *testing.T) {
			w := newWorld(t, "git", "")
			b := w.repo("r-b", "beta")
			if held {
				w.p.Seed("beta")
				w.reads(whole([]platform.Repo{b}, w.p.ProjectID), false)
			}
			w.p.Intercept(func(rw http.ResponseWriter, _ *http.Request) bool { rw.WriteHeader(503); return true })
			w.reads(whole([]platform.Repo{b}, w.p.ProjectID), false)
			// Three events, each of which finds the sync impossible, leave one timer.
			for range 3 {
				w.node.Frame(push("r-b"))
				w.idle()
			}
			w.node.mu.Lock()
			r := w.node.retries["r-b"]
			if len(w.node.retries) != 1 || r.delay != 200*time.Millisecond {
				t.Error(len(w.node.retries), r)
			}
			w.node.mu.Unlock()
			failures := func() int { return w.log.Count(what + " of " + b.Label() + " failed after ") }
			before := failures()
			standin.Await(t, "two retries", func() bool { return failures() >= before+2 })
			// The githost is there again, and the timer is forgotten.
			if !held {
				w.p.Seed("beta")
			}
			commit := standin.Commit(t, w.p.Bare("beta"), "refs/heads/main", "pushed")
			w.p.Intercept(nil)
			standin.Await(t, "the "+what, func() bool {
				got, err := standin.TryGit(t, "", "-C", w.store.Path(b), "rev-parse", "refs/heads/main")
				return err == nil && strings.TrimSpace(got) == commit
			})
			w.idle()
			w.same(b)
			if len(w.node.retries) != 0 || w.node.NotReadyBecause() != "the event stream is not connected" {
				t.Error(w.node.retries, w.node.NotReadyBecause())
			}
		})
	}
}

func TestARetryEndsWithTheRepository(t *testing.T) {
	w := newWorld(t, "git", "")
	a, gone := w.repo("r-a", "alpha"), w.repo("r-gone", "gone")
	w.p.Seed("alpha")
	made := w.node.created
	w.node.created = made.Add(-time.Hour)
	w.node.Start()
	w.reads(whole([]platform.Repo{a, gone}, w.p.ProjectID), false)
	if got := w.node.NotReadyBecause(); got != "initial sync: 1 of 2 repositories held" {
		t.Error(got)
	}
	w.reads(whole([]platform.Repo{a}, w.p.ProjectID), false)
	standin.Await(t, "the last retry", func() bool { w.node.mu.Lock(); defer w.node.mu.Unlock(); return len(w.node.retries) == 0 })
	const complete = "initial sync complete: 1 repositories held after "
	if w.log.Count(complete) != 1 {
		t.Fatal(w.log)
	}
	// How long it took is the machine's affair.
	_, after, _ := strings.Cut(w.log.String(), complete)
	var seconds int64
	if _, err := fmt.Sscanf(after, "%d s", &seconds); err != nil || seconds < 3600 || seconds > 3600+int64(time.Since(made).Seconds()) {
		t.Error(seconds, err, w.log)
	}

	// The same for one whose mirror is held and whose fetch fails.
	w.p.Intercept(func(rw http.ResponseWriter, _ *http.Request) bool { rw.WriteHeader(503); return true })
	w.node.Frame(push("r-a"))
	standin.Await(t, "a retry of the fetch", func() bool { return w.log.Count("fetching "+a.Label()+" again in ") >= 2 })
	w.reads(whole([]platform.Repo{w.repo("r-other", "other")}, w.p.ProjectID), false)
	standin.Await(t, "the last retry of the fetch", func() bool {
		w.node.mu.Lock()
		defer w.node.mu.Unlock()
		return w.node.retries["r-a"] == nil
	})
	if w.store.Held(a) {
		t.Error("the mirror is still there")
	}
}

// A clone may take longer than the wait before it. The timer of the last failure
// must not earn one more clone right after the one that runs.
func TestARunningCloneIsTheRetry(t *testing.T) {
	w := newWorld(t, "git", "")
	a := w.repo("r-a", "alpha")
	reached, release := make(chan struct{}, 100), make(chan struct{})
	w.p.Intercept(func(rw http.ResponseWriter, _ *http.Request) bool {
		reached <- struct{}{}
		<-release
		rw.WriteHeader(503)
		return true
	})
	w.listing(whole([]platform.Repo{a}, w.p.ProjectID))
	w.node.Start()
	<-reached
	w.node.Frame(push("r-a"))
	release <- struct{}{}
	<-reached // the push's clone, begun right after the first one failed
	time.Sleep(300 * time.Millisecond)
	w.node.queue.mu.Lock()
	again := w.node.queue.jobs[a.RelativePath()].again
	w.node.queue.mu.Unlock()
	close(release)
	if again || w.log.Count("clone of ") != 1 {
		t.Error("a clone is asked for while its retry runs", w.log)
	}
	standin.Await(t, "the next retry", func() bool { return w.log.Count("clone of ") >= 3 })
}

// The timer asked for the clone, and then the repository left the listing.
func TestARetryThatWaitsWhileItsRepositoryLeavesTheListingIsForgotten(t *testing.T) {
	w := newScripted(t)
	w.makeHeld(alpha, beta)
	w.reads(whole([]platform.Repo{alpha, beta, gamma}, "p1", "p2"), false)
	hold := w.control + "/hold"
	touch(t, hold)
	w.node.Frame(push("r-alpha"))
	w.node.Frame(push("r-beta"))
	standin.Await(t, "both workers to be busy", func() bool { return w.has("started-alpha") && w.has("started-beta") })
	standin.Await(t, "the retry", func() bool { return w.node.queue.Busy(gamma) })
	w.listing(whole([]platform.Repo{alpha, beta}, "p1", "p2"))
	w.node.refresh(false)
	standin.Await(t, "the new listing", func() bool { return w.log.Count("the listing names 2 repositories") == 1 })
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	w.idle()
	w.node.mu.Lock()
	defer w.node.mu.Unlock()
	if len(w.node.retries) != 0 {
		t.Error("a retry of a repository that is gone is left", w.log)
	}
}

func TestAPushIsFetchedAndServedByIDAndSlug(t *testing.T) {
	w := newWorld(t, "git", "")
	a := w.repo("r-a", "alpha")
	w.p.Seed("alpha")
	if _, ok := w.node.Servable(w.p.Slug, "alpha"); ok {
		t.Error("served before any listing")
	}
	w.reads(platform.NewCatalog([]platform.Repo{a, w.repo("r-b", "beta")}, map[string]string{w.p.Slug: w.p.ProjectID},
		map[string]bool{w.p.ProjectID: true}, true), false)
	for _, project := range []string{w.p.Slug, w.p.ProjectID} {
		for _, name := range []string{"alpha", "alpha.git"} {
			if got, ok := w.node.Servable(project, name); !ok || got != a.RelativePath() {
				t.Error(project, name, got, ok)
			}
		}
	}
	for _, no := range [][2]string{{w.p.Slug, "beta"}, {w.p.Slug, "gamma"}, {"other", "alpha"}, {"..", "alpha"}, {"", ""}} {
		if got, ok := w.node.Servable(no[0], no[1]); ok || got != "" {
			t.Error(no, got)
		}
	}
	standin.Commit(t, w.p.Bare("alpha"), "refs/heads/main", "second")
	readings := w.read()
	w.node.Frame(standin.Frame("SCMPublishCommit", map[string]string{"repoId": "unknown", "projectId": w.p.Slug, "repoName": "alpha"}))
	w.idle()
	w.same(a)
	for _, nothing := range []string{"", "{}", "no json", standin.Frame("SCMRelease", nil), standin.Frame("SCMPublishTag", nil)} {
		w.node.Frame(nothing)
	}
	if w.idle(); w.read() != readings {
		t.Error("a frame about nothing has the listing read")
	}
}

func TestAnEventOfAnUnknownRepositoryBringsItIn(t *testing.T) {
	w := newWorld(t, "git", "")
	a, b := w.repo("r-a", "alpha"), w.repo("r-b", "beta")
	w.p.Seed("alpha")
	w.reads(whole([]platform.Repo{a}, w.p.ProjectID), false)
	w.p.Seed("beta")
	w.listing(whole([]platform.Repo{a, b}, w.p.ProjectID))
	w.node.Frame(push("r-b"))
	w.idle()
	w.same(b)
	if w.log.Count("SCMPublishCommit for id r-b, which the listing does not name; reading the listing again") != 1 ||
		w.log.Count("the listing names 2 repositories; 1 not held yet, to clone") != 1 {
		t.Error(w.log)
	}
}

// The push that a clone may have missed is fetched after it.
func TestAPushDuringTheCloneIsNotMissed(t *testing.T) {
	w := newWorld(t, "git", "")
	a := w.repo("r-a", "alpha")
	w.p.Seed("alpha")
	reached, release := make(chan struct{}, 10), make(chan struct{})
	w.p.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		// The refs are read; the objects of the clone wait.
		if r.Method == http.MethodPost {
			reached <- struct{}{}
			<-release
		}
		return false
	})
	w.listing(whole([]platform.Repo{a}, w.p.ProjectID))
	w.node.Start()
	<-reached
	w.p.Intercept(nil)
	standin.Commit(t, w.p.Bare("alpha"), "refs/heads/main", "second")
	standin.Commit(t, w.p.Bare("alpha"), "refs/heads/new", "third")
	w.node.Frame(push("r-a"))
	close(release)
	w.idle()
	w.same(a)
	if w.log.Count("cloned ") != 1 || w.log.Count("fetched ") != 1 {
		t.Error(w.log)
	}
}

// Deleted and created again: another id, the same directory.
func TestARepositoryMadeAgainGetsItsOwnContent(t *testing.T) {
	remake := func(w *world) platform.Repo {
		if err := os.RemoveAll(w.p.Bare("alpha")); err != nil {
			t.Fatal(err)
		}
		standin.Commit(t, standin.Bare(t, w.p.Bare("alpha")), "refs/heads/other", "another history")
		return w.repo("r-new", "alpha")
	}
	begin := func(t *testing.T) (*world, *platform.Catalog) {
		w := newWorld(t, "git", "")
		w.p.Seed("alpha")
		w.p.Seed("beta")
		w.reads(whole([]platform.Repo{w.repo("r-old", "alpha"), w.repo("r-b", "beta")}, w.p.ProjectID), false)
		return w, whole([]platform.Repo{w.repo("r-b", "beta")}, w.p.ProjectID)
	}
	t.Run("the listing never lacks the name", func(t *testing.T) {
		w, _ := begin(t)
		again := remake(w)
		w.reads(whole([]platform.Repo{again, w.repo("r-b", "beta")}, w.p.ProjectID), false)
		w.same(again)
		if w.log.Count(again.Label()+" is new to the listing") != 1 || w.log.Count("fetched ") != 1 {
			t.Error("beta was fetched too, or alpha not", w.log)
		}
	})
	t.Run("the removal comes first", func(t *testing.T) {
		w, without := begin(t)
		w.reads(without, false)
		again := remake(w)
		if there(w.store.Path(again)) {
			t.Fatal("not removed")
		}
		w.listing(whole([]platform.Repo{again, w.repo("r-b", "beta")}, w.p.ProjectID))
		w.node.Frame(push("r-new"))
		w.idle()
		w.same(again)
	})
	t.Run("the removal still waits", func(t *testing.T) {
		w, without := begin(t)
		// Both workers are busy, so that jobs wait.
		release := make(chan struct{})
		w.p.Intercept(func(_ http.ResponseWriter, _ *http.Request) bool { <-release; return false })
		w.node.Frame(push("r-old"))
		w.node.Frame(push("r-b"))
		standin.Await(t, "both fetches", func() bool {
			return w.node.queue.Busy(w.repo("r-old", "alpha")) && w.node.queue.Busy(w.repo("r-b", "beta"))
		})
		again := remake(w)
		for _, c := range []*platform.Catalog{without, whole([]platform.Repo{again, w.repo("r-b", "beta")}, w.p.ProjectID)} {
			w.listing(c)
			before := w.log.Count("the listing names")
			w.node.refresh(false)
			standin.Await(t, "the listing", func() bool { return w.log.Count("the listing names") > before })
		}
		close(release)
		w.p.Intercept(nil)
		w.idle()
		w.same(again)
	})
}

func TestARenameMovesTheMirrorAndASwapOfNamesSwapsTheContent(t *testing.T) {
	w := newWorld(t, "git", "")
	w.p.Seed("alpha")
	w.p.Seed("beta")
	w.reads(whole([]platform.Repo{w.repo("r-a", "alpha"), w.repo("r-b", "beta")}, w.p.ProjectID), false)
	move := func(from, to string) {
		if err := os.Rename(w.p.Bare(from), w.p.Bare(to)); err != nil {
			t.Fatal(err)
		}
	}
	move("alpha", "x")
	move("beta", "alpha")
	move("x", "beta")
	w.reads(whole([]platform.Repo{w.repo("r-a", "beta"), w.repo("r-b", "alpha")}, w.p.ProjectID), false)
	w.same(w.repo("", "alpha"))
	w.same(w.repo("", "beta"))

	move("alpha", "archived_alpha")
	w.listing(whole([]platform.Repo{w.repo("r-a", "beta"), w.repo("r-b", "archived_alpha")}, w.p.ProjectID))
	w.node.Frame(standin.Frame("RepositoryArchived", map[string]string{"repositoryId": "r-b", "projectId": w.p.Slug, "newName": "archived_alpha"}))
	w.idle()
	w.same(w.repo("", "archived_alpha"))
	if there(w.store.Path(w.repo("", "alpha"))) {
		t.Error("the old name is still there")
	}
}

// A repository that was renamed, or replaced by another, since its job was asked.
func TestAJobOfAnOlderListingDoesNothing(t *testing.T) {
	w := newScripted(t)
	w.makeHeld(alpha)
	w.node.c.FirstRetry = time.Hour
	w.reads(whole([]platform.Repo{alpha}, "p1"), false)
	w.node.retryLater(alpha, false)
	w.node.queue.Request(platform.Repo{ID: "r-alpha", ProjectID: "p1", Name: "before-its-rename"})
	w.node.queue.Request(platform.Repo{ID: "r-former", ProjectID: "p1", Name: "alpha"})
	w.idle()
	if w.fetchCount() != 0 || there(w.data+"/p1/before-its-rename.git") {
		t.Error(w.fetches())
	}
	if w.node.retries["r-alpha"] == nil {
		t.Error("a job of the old name ended the retry of the new one")
	}
}

func TestAListingThatFailsForLongCostsNothing(t *testing.T) {
	w := newWorld(t, "git", "")
	a := w.repo("r-a", "alpha")
	w.p.Seed("alpha")
	w.node.Connected()
	w.reads(whole([]platform.Repo{a}, w.p.ProjectID), false)
	w.listing(nil)
	before := w.read()
	w.node.Frame(standin.Frame("RepositoryDeleted", nil))
	standin.Await(t, "some readings", func() bool { return w.read() > before+5 })
	if _, ok := w.node.Servable(w.p.ProjectID, "alpha"); !ok || w.node.NotReadyBecause() != "" {
		t.Error("no longer served")
	}
	// Pushes are followed all the same.
	standin.Commit(t, w.p.Bare("alpha"), "refs/heads/main", "second")
	w.node.Frame(push("r-a"))
	standin.Await(t, "the fetch", func() bool { return w.log.Count("fetched ") >= 1 && !w.node.queue.Busy(a) })
	w.same(a)
	w.node.Disconnected()
	if got := w.node.NotReadyBecause(); got != "the event stream is not connected" {
		t.Error(got)
	}
}

func TestADamagedMirrorWhoseCloneFailsIsTriedAgain(t *testing.T) {
	w := newWorld(t, "git", "")
	a := w.repo("r-a", "alpha")
	w.p.Seed("alpha")
	w.listing(whole([]platform.Repo{a}, w.p.ProjectID))
	w.reads(w.catalog, false)
	if err := os.RemoveAll(w.store.Path(a) + "/refs"); err != nil {
		t.Fatal(err)
	}
	w.p.Intercept(func(rw http.ResponseWriter, _ *http.Request) bool { rw.WriteHeader(503); return true })
	w.node.Connected()
	standin.Await(t, "a retry", func() bool { return w.log.Count("clone of ") >= 2 })
	w.p.Intercept(nil)
	standin.Await(t, "the clone", func() bool { return w.log.Count("cloned ") == 2 })
	w.idle()
	w.same(a)
}

func TestAStopInEveryPhaseEndsAll(t *testing.T) {
	stops := func(t *testing.T, w *world) {
		t.Helper()
		began := time.Now()
		if !w.node.Stop(15*time.Second) || time.Since(began) > 10*time.Second {
			t.Fatal("no end of it after", time.Since(began))
		}
		// Whatever is asked now does nothing.
		readings := w.read()
		w.node.Start()
		w.node.Connected()
		w.node.Frame(push("r-a"))
		w.node.retryLater(alpha, false)
		if !w.node.Stop(time.Second) || w.read() != readings || len(w.node.queue.jobs) != 0 {
			t.Error("it goes on after the stop")
		}
	}
	t.Run("before the start", func(t *testing.T) { stops(t, newWorld(t, "git", "")) })
	t.Run("while the listing is read", func(t *testing.T) {
		w := newWorld(t, "git", "")
		w.hold = make(chan struct{})
		w.node.Start()
		standin.Await(t, "the reading", func() bool { return w.read() == 1 })
		w.node.Connected()
		stops(t, w)
		if strings.Contains(w.log.String(), "level=WARN") {
			t.Error("a stop is no failure of the listing", w.log)
		}
	})
	t.Run("between two readings", func(t *testing.T) {
		w := newWorld(t, "git", "")
		w.node.c.ListingRetry = time.Hour
		w.node.Start()
		standin.Await(t, "the failure", func() bool { return w.log.Count("could not be read") == 1 })
		stops(t, w)
	})
	t.Run("before a retry", func(t *testing.T) {
		w := newWorld(t, "git", "")
		w.node.c.FirstRetry = time.Hour
		w.reads(whole([]platform.Repo{w.repo("r-a", "alpha")}, w.p.ProjectID), false)
		stops(t, w)
	})
	t.Run("during fetches", func(t *testing.T) {
		w := newScripted(t)
		pids := w.control + "/pids"
		script := standin.Script(t, `echo $$ >> "$CONTROL/pids"; sleep 60 & echo $! >> "$CONTROL/pids"; wait`)
		w.store = gitstore.New(gitstore.Config{DataDir: w.data, GithostURL: w.p.GithostURL(), Tokens: w.p.Tokens(), Log: w.log.Logger(),
			Git: gitstore.NewRunner(script, append(standin.GitEnv(t.TempDir()), "CONTROL="+w.control), time.Minute)})
		w.use(w.list)
		w.makeHeld(alpha, beta, gamma)
		w.listing(whole([]platform.Repo{alpha, beta, gamma}, "p1", "p2"))
		w.node.Connected()
		var ids []string
		standin.Await(t, "two gits", func() bool {
			raw, _ := os.ReadFile(pids)
			ids = strings.Fields(string(raw))
			return len(ids) == 4
		})
		stops(t, w.world)
		for _, id := range ids {
			var pid int
			_, _ = fmt.Sscan(id, &pid)
			if syscall.Kill(pid, 0) == nil {
				t.Error("still there:", pid)
			}
		}
		if strings.Contains(w.log.String(), "level=WARN") || !w.store.Held(alpha) {
			t.Error(w.log)
		}
	})
}

func TestAStopDoesNotWaitLongerThanItsLimit(t *testing.T) {
	w := newWorld(t, "git", "")
	stuck := make(chan struct{})
	w.use(func(context.Context) (*platform.Catalog, error) { <-stuck; return nil, errors.New("late") })
	w.node.Start()
	if w.node.Stop(50 * time.Millisecond) {
		t.Error("ended while the listing hangs")
	}
	close(stuck)
}

// wire puts the real listing and the real stream around the node, in the order
// the daemon does.
func (w *world) wire() {
	directory := platform.NewDirectory(platform.Config{Client: w.p.Client, ProjectsURL: w.p.Origin, GithostURL: w.p.Origin,
		Tokens: w.p.Tokens(), Log: w.log.Logger()})
	w.use(directory.List)
	follower := events.NewFollower(events.Config{Client: w.p.Client, EventsURL: w.p.Origin, Tokens: w.p.Tokens(), Listener: w.node,
		Log: w.log.Logger(), IdleLimit: 5 * time.Second, FirstBackoff: 50 * time.Millisecond, MaxBackoff: 100 * time.Millisecond})
	w.node.Start()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { follower.Run(ctx); close(ended) }()
	w.Cleanup(func() { cancel(); <-ended })
}

func (w *world) ready() bool { return w.node.NotReadyBecause() == "" }

// The git half of Java's MirrorNodeEndToEndTest, which G4 ports with its HTTP
// side: aStreamReconnectFetchesEveryRepositoryAgain,
// anArchiveIsServedUnderItsNewNameWithoutAReconnect and the events of
// theMirrorServesUploadPackFollowsPushesAndRefusesEverythingElse.
func TestTheWholeGitPartFollowsThePlatform(t *testing.T) {
	w := newWorld(t, "git", "")
	a, b, c := w.repo("r-a", "alpha"), w.repo("r-b", "beta"), w.repo("r-c", "gamma")
	w.p.Seed("alpha")
	w.p.Seed("beta")
	w.p.List("r-a", "alpha")
	w.p.List("r-b", "beta")
	w.wire()
	standin.Await(t, "both clones", func() bool { return w.node.NotReadyBecause() == "the event stream is not connected" })
	w.p.OpenStream()
	standin.Await(t, "readiness", w.ready)

	head := func(r platform.Repo) string {
		out, _ := standin.TryGit(t, w.store.Path(r), "rev-parse", "refs/heads/main")
		return out
	}
	second := standin.Commit(t, w.p.Bare("alpha"), "refs/heads/main", "second")
	w.p.Send(push("r-a"))
	standin.Await(t, "the push", func() bool { return head(a) == second })

	first := w.p.Seed("gamma")
	w.p.List("r-c", "gamma")
	w.p.Send(standin.Frame("SCMPublishCommit", map[string]string{"repoId": "r-c", "projectId": w.p.ProjectID, "repoName": "gamma"}))
	standin.Await(t, "the new repository", func() bool { return head(c) == first })

	// Pushed while the stream is down, and with every token revoked.
	silent := standin.Commit(t, w.p.Bare("beta"), "refs/heads/main", "during an outage")
	w.p.RevokeTokens()
	w.p.DropStreams()
	standin.Await(t, "the reconnect's fetches", func() bool { return head(b) == silent && w.ready() })

	connects := w.p.Connects()
	if err := os.Rename(w.p.Bare("alpha"), w.p.Bare("archived_alpha")); err != nil {
		t.Fatal(err)
	}
	w.p.List("r-a", "archived_alpha")
	w.p.Send(standin.Frame("RepositoryArchived", map[string]string{"repositoryId": "r-a", "newName": "archived_alpha"}))
	standin.Await(t, "the archive", func() bool {
		_, now := w.node.Servable(w.p.Slug, "archived_alpha")
		_, before := w.node.Servable(w.p.Slug, "alpha")
		return now && !before && !there(w.store.Path(a))
	})
	if head(w.repo("", "archived_alpha")) != second || w.p.Connects() != connects {
		t.Error("the archive's content, or a reconnect")
	}
	if strings.Contains(w.log.String(), "minted-token") || !slices.ContainsFunc(w.p.Requests(), func(r string) bool { return strings.HasPrefix(r, "POST /git/") }) {
		t.Error("a token in the log, or no fetch at all")
	}
}

package gitsync

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/events"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
)

const (
	// FirstRetry is the wait after a failed clone or fetch. It doubles up to MaxRetry.
	FirstRetry = 30 * time.Second
	MaxRetry   = 5 * time.Minute
	// ListingRetry is the wait after a listing that failed.
	ListingRetry = 15 * time.Second
)

// Config is what a Node needs. The three durations are the constants above when
// zero.
type Config struct {
	List        func(context.Context) (*platform.Catalog, error) // platform.Directory.List
	Store       *gitstore.Store
	Parallelism int // settings.SyncParallelism
	Log         *slog.Logger

	FirstRetry, MaxRetry, ListingRetry time.Duration
}

// Node is the state of the git part. It is the listener of the event stream; see
// the package comment.
type Node struct {
	c       Config
	queue   *Queue
	ctx     context.Context // of the refreshes
	cancel  context.CancelFunc
	running sync.WaitGroup // the goroutine of the refreshes
	created time.Time
	sweep   sync.Once

	mu          sync.Mutex // never held while anything waits for the network, git or the disk
	stopped     bool
	catalog     *platform.Catalog // the newest listing; nil before the first
	connected   bool
	initialDone bool
	refreshing  bool // the goroutine runs
	again       bool // one more refresh after the one that runs,
	againAll    bool // and it syncs everything
	retries     map[string]*retry
}

var _ events.Listener = (*Node)(nil)

// retry is a repository whose last sync failed.
type retry struct {
	delay time.Duration
	timer *time.Timer
}

// NewNode starts nothing.
func NewNode(c Config) *Node {
	defaultTo := func(d *time.Duration, value time.Duration) {
		if *d == 0 {
			*d = value
		}
	}
	defaultTo(&c.FirstRetry, FirstRetry)
	defaultTo(&c.MaxRetry, MaxRetry)
	defaultTo(&c.ListingRetry, ListingRetry)
	n := &Node{c: c, created: time.Now(), retries: map[string]*retry{}}
	n.ctx, n.cancel = context.WithCancel(context.Background())
	n.queue = NewQueue(c.Parallelism, n.syncOne, n.removeOne, c.Log)
	return n
}

// Start sweeps what a killed process left, reads the listing, clones what is not
// held and removes what is not listed any more. It returns at once. What is held
// is fetched by the stream's first Connected, which has to fetch everything
// anyway: a fetch that began before it may miss a push.
func (n *Node) Start() { n.refresh(false) }

// Stop ends everything and waits for it, git children included, for at most
// limit. It answers whether all of it has ended. What is asked afterwards is
// ignored; Servable goes on answering.
func (n *Node) Stop(limit time.Duration) bool {
	n.mu.Lock()
	n.stopped = true
	for _, r := range n.retries {
		r.timer.Stop()
	}
	n.mu.Unlock()
	n.cancel()
	n.queue.Stop()
	n.c.Store.Stop()
	ended := make(chan struct{})
	go func() {
		n.running.Wait()
		n.queue.Wait()
		n.c.Store.Wait()
		close(ended)
	}()
	select {
	case <-ended:
		return true
	case <-time.After(limit):
		return false
	}
}

// NotReadyBecause is the readiness of the git part, a doors.Readiness: "" once
// every repository of a listing has been held and while the stream is connected.
// A mirror that lacks a repository answers 404 for it, and one without the stream
// may be behind the githost by any time.
func (n *Node) NotReadyBecause() string {
	n.mu.Lock()
	catalog, done, connected := n.catalog, n.initialDone, n.connected
	n.mu.Unlock()
	switch {
	case !done && catalog == nil:
		return "the repository listing has not been read yet"
	case !done:
		held := 0
		for _, repo := range catalog.All() {
			if n.c.Store.Held(repo) {
				held++
			}
		}
		return fmt.Sprintf("initial sync: %d of %d repositories held", held, catalog.Size())
	case !connected:
		return "the event stream is not connected"
	}
	return ""
}

// Servable is the mirror that serves /git/<project>/<name>, relative to the data
// directory. project is the project's id or slug, name is with or without ".git".
// It is false when the listing does not name the repository or its mirror is not
// held yet.
func (n *Node) Servable(project, name string) (string, bool) {
	catalog := n.newest()
	if catalog == nil {
		return "", false
	}
	repo, ok := catalog.ByAddress(project, name)
	if !ok || !n.c.Store.Held(repo) {
		return "", false
	}
	return repo.RelativePath(), true
}

func (n *Node) newest() *platform.Catalog {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.catalog
}

// Connected has every repository synced, because the stream never replays.
func (n *Node) Connected() {
	n.setConnected(true)
	n.refresh(true)
}

// Disconnected makes the part unready.
func (n *Node) Disconnected() { n.setConnected(false) }

func (n *Node) setConnected(connected bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.connected = connected
}

// Frame syncs the repository of a push. Any other event of a repository, and a
// push to one that the listing does not name, has the listing read again.
func (n *Node) Frame(data string) {
	event, ok := events.ParseRepoEvent(data)
	if !ok {
		return
	}
	why := ""
	if !event.Lifecycle() {
		if n.requestNamed(func(c *platform.Catalog) (platform.Repo, bool) {
			return c.Resolve(event.RepoID, event.Project, event.RepoName)
		}) {
			return
		}
		why = ", which the listing does not name"
	}
	n.c.Log.Info(fmt.Sprintf("%s for %s%s; reading the listing again", event.Name, event.Label(), why))
	n.refresh(false)
}

// requestNamed asks for a sync of the repository that find finds in the newest
// listing. Under the lock, so that it never replaces a job which a newer listing
// asked for the same mirror: a new repository of an old name would be missed.
func (n *Node) requestNamed(find func(*platform.Catalog) (platform.Repo, bool)) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.catalog == nil {
		return false
	}
	repo, ok := find(n.catalog)
	if ok {
		n.queue.Request(repo)
	}
	return ok
}

// refresh has the listing read soon, and then every repository synced (all) or
// those that need a clone. While a refresh runs, whatever is asked becomes one
// more after it.
func (n *Node) refresh(all bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return
	}
	if n.refreshing {
		n.again = true
		n.againAll = n.againAll || all
		return
	}
	n.refreshing = true
	n.running.Go(func() { n.refreshes(all) })
}

func (n *Node) refreshes(all bool) {
	for {
		if !n.refreshOnce(all) {
			// Nobody knows how far it came.
			all = true
			n.sleep(n.c.ListingRetry)
		} else {
			n.mu.Lock()
			if !n.again {
				n.refreshing = false
				n.mu.Unlock()
				return
			}
			all, n.again, n.againAll = n.againAll, false, false
			n.mu.Unlock()
		}
		if n.ctx.Err() != nil {
			return
		}
	}
}

// refreshOnce is false when it ended in a panic.
func (n *Node) refreshOnce(all bool) (ended bool) {
	defer func() {
		if bug := recover(); bug != nil {
			n.c.Log.Error(fmt.Sprintf("a refresh of the listing could not be finished; trying again in %d s", int64(n.c.ListingRetry.Seconds())),
				"error", fmt.Sprint(bug), "stack", string(debug.Stack()))
		}
	}()
	n.sweep.Do(func() { n.c.Store.Sweep(n.ctx) }) // before the first job, which may be a clone
	fresh := n.read()
	if fresh == nil {
		return true // stopped
	}
	n.mu.Lock()
	before := n.catalog
	n.catalog = fresh
	n.mu.Unlock()
	asked := 0
	for _, repo := range fresh.All() {
		switch held := n.c.Store.Held(repo); {
		case all || !held:
			n.queue.Request(repo)
			asked++
		case before != nil && !names(before, repo):
			// The directory holds another repository of that name, or is about to be
			// removed, or pushes to this one were not followed meanwhile.
			n.c.Log.Info(fmt.Sprintf("%s is new to the listing and there is a mirror of its name; syncing it", repo.Label()))
			n.queue.Request(repo)
		}
	}
	what := "not held yet, to clone"
	if all {
		what = "to sync"
	}
	n.c.Log.Info(fmt.Sprintf("the listing names %d repositories; %d %s", fresh.Size(), asked, what))
	for _, mirror := range n.c.Store.OnDisk() {
		if fresh.Removable(mirror.ProjectID, mirror.Name) {
			n.queue.Remove(mirror)
		}
	}
	n.checkInitialSync()
	return true
}

// read reads the listing until it is answered, nil only after the stop.
func (n *Node) read() *platform.Catalog {
	for {
		fresh, err := n.c.List(n.ctx)
		if n.ctx.Err() != nil {
			return nil
		}
		if err == nil {
			return fresh
		}
		n.c.Log.Warn(fmt.Sprintf("the repository listing could not be read (%s); trying again in %d s",
			err, int64(n.c.ListingRetry.Seconds())))
		n.sleep(n.c.ListingRetry)
	}
}

func (n *Node) sleep(d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-n.ctx.Done():
	}
}

// names says whether the listing has this very repository in this directory.
func names(c *platform.Catalog, repo platform.Repo) bool {
	named, ok := c.ByID(repo.ID)
	return ok && named.RelativePath() == repo.RelativePath()
}

// removeOne is a job of the queue. A listing read since it was asked may name the
// repository again.
func (n *Node) removeOne(_ context.Context, mirror platform.Repo) {
	if n.newest().Removable(mirror.ProjectID, mirror.Name) {
		n.c.Store.Remove(mirror)
	}
}

// syncOne is a job of the queue.
func (n *Node) syncOne(ctx context.Context, repo platform.Repo) {
	if !names(n.newest(), repo) {
		// Asked on an older listing's account. A clone now would only bring back what
		// was just removed.
		n.forgetUnlisted(repo.ID)
		return
	}
	n.pauseRetry(repo.ID)
	held, err := n.c.Store.Sync(ctx, repo)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		n.c.Log.Warn(err.Error())
		n.retryLater(repo, held)
	} else {
		n.forgetRetry(repo.ID)
	}
	n.checkInitialSync()
}

// retryLater has a failed sync tried again, a fetch when the mirror is held, with
// one timer per repository.
func (n *Node) retryLater(repo platform.Repo, held bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return
	}
	r := n.retries[repo.ID]
	if r == nil {
		r = &retry{delay: n.c.FirstRetry}
		n.retries[repo.ID] = r
	} else {
		r.timer.Stop()
		r.delay = min(2*r.delay, n.c.MaxRetry)
	}
	what := "cloning"
	if held {
		what = "fetching"
	}
	n.c.Log.Info(fmt.Sprintf("%s %s again in %d s", what, repo.Label(), int64(r.delay.Seconds())))
	r.timer = time.AfterFunc(r.delay, func() {
		if !n.requestNamed(func(c *platform.Catalog) (platform.Repo, bool) { return c.ByID(repo.ID) }) {
			n.forgetUnlisted(repo.ID)
		}
	})
}

// pauseRetry stops the timer when a sync begins, because that sync is the retry. A
// timer that fired meanwhile would earn one more run right after it, and syncs
// that take longer than the delay would follow each other without any wait.
func (n *Node) pauseRetry(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if r := n.retries[id]; r != nil {
		r.timer.Stop()
	}
}

// forgetUnlisted ends the retries of a repository that the newest listing does not
// name. One that it names, renamed perhaps, keeps its timer: a newer job may have
// set it.
func (n *Node) forgetUnlisted(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, listed := n.catalog.ByID(id); !listed {
		n.forget(id)
	}
}

func (n *Node) forgetRetry(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.forget(id)
}

// forget is called under the lock.
func (n *Node) forget(id string) {
	if r := n.retries[id]; r != nil {
		r.timer.Stop()
		delete(n.retries, id)
	}
}

func (n *Node) checkInitialSync() {
	n.mu.Lock()
	catalog, done := n.catalog, n.initialDone
	n.mu.Unlock()
	if done || catalog == nil {
		return
	}
	for _, repo := range catalog.All() {
		if !n.c.Store.Held(repo) {
			return
		}
	}
	n.mu.Lock()
	first := !n.initialDone
	n.initialDone = true
	n.mu.Unlock()
	if first {
		n.c.Log.Info(fmt.Sprintf("initial sync complete: %d repositories held after %d s",
			catalog.Size(), int64(time.Since(n.created).Seconds())))
	}
}

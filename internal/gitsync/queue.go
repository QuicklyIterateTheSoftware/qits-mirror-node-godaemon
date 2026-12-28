// Package gitsync decides when which mirror is cloned, fetched or removed.
// Java: MirrorNode and SyncQueue. gitstore does it.
//
// Nothing here runs by the clock. A sync or a removal has one of these causes:
//
//   - Node.Start: the listing is read, and what is not held is cloned.
//   - Every connect of the event stream: the listing is read and every
//     repository is synced, because the stream never replays.
//   - A push: its repository is synced. One that the listing does not name has it
//     read again.
//   - A repository that was archived, renamed or deleted: the listing is read.
//   - A clone or a fetch that failed: again after 30 s, doubling to 5 min, until
//     one succeeds. After a failed fetch the mirror goes on serving what it has,
//     and the part stays ready: one repository that is a little behind is no reason
//     to keep every build from the node.
//
// Each reading of the listing clones what is not held, syncs what is new to the
// listing, and removes the mirrors that platform.Catalog.Removable lets go.
// While the listing cannot be read, nothing is removed and all is served.
//
// # Wiring
//
//	node := gitsync.NewNode(gitsync.Config{List: directory.List, Store: store, ...})
//	node.Start()                       // once the listeners are up; returns at once
//	go follower.Run(ctx)               // events.Config.Listener is node
//	...
//	cancel()                           // the stream first, and wait for Run
//	node.Stop(limit)                   // ends git, then waits
//
// The git part's door is Node.NotReadyBecause, its resolver Node.Servable. Ask
// Servable for each request; gitstore's package comment says what a reader may
// rely on while a mirror changes.
package gitsync

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
)

// Action is one job on one repository's mirror. It reports its own failures. Its
// ctx ends when the queue is stopped, and it must return soon after that.
type Action func(ctx context.Context, repo platform.Repo)

// Queue runs syncs and removals, at most width at once. Per mirror there is at
// most one job running and one waiting, and never two running:
//
//   - A request made while the mirror's job still waits is that job, because the
//     job begins later and sees everything the request is about.
//   - A request made while a job runs earns one more after it. However many are
//     made, it is one, so a burst of pushes costs two fetches at most and none of
//     them is missed.
//   - The waiting job is a sync or a removal, whichever was asked last: that one
//     knew the newest listing. So a removal waits for the fetch that runs, and a
//     clone asked after a removal runs after it.
//   - A removal asked while a removal runs, with nothing waiting, is that one.
//
// A mirror is its directory, not the repository's id: a repository that is
// deleted and created again has another id and the same directory.
type Queue struct {
	width  int
	sync   Action
	remove Action
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // the workers

	mu      sync.Mutex
	workers int
	jobs    map[string]*job // by directory; every one that waits or runs
	ready   []string        // the directories whose job waits for a worker, oldest first
}

type job struct {
	// repo and removal are the next run's: the one that waits for a worker, or
	// the one after the run that goes on.
	repo    platform.Repo
	removal bool
	// runningRemoval is false while a sync runs or nothing does.
	runningRemoval bool
	// again asks for one more run after the one that goes on. The start of a run
	// clears it, so what was asked while the job still waited adds none.
	again bool
}

// NewQueue starts nothing before the first request. width is at least 1.
func NewQueue(width int, sync, remove Action, log *slog.Logger) *Queue {
	ctx, cancel := context.WithCancel(context.Background())
	return &Queue{width: width, sync: sync, remove: remove, log: log, ctx: ctx, cancel: cancel, jobs: map[string]*job{}}
}

// Request asks for a sync of repo. It never waits.
func (q *Queue) Request(repo platform.Repo) { q.enqueue(repo, false) }

// Remove asks for the removal of repo's mirror. It never waits.
func (q *Queue) Remove(repo platform.Repo) { q.enqueue(repo, true) }

// Busy says whether a job on this repository's mirror runs or waits.
func (q *Queue) Busy(repo platform.Repo) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.jobs[repo.RelativePath()] != nil
}

// Stop ends the ctx of the running jobs, drops the waiting ones and ignores what
// is asked from now on. It does not wait; Wait does.
func (q *Queue) Stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.cancel()
	for _, directory := range q.ready {
		delete(q.jobs, directory)
	}
	q.ready = nil
}

// Wait returns once no job runs any more. Call it only after Stop.
func (q *Queue) Wait() { q.wg.Wait() }

func (q *Queue) enqueue(repo platform.Repo, removal bool) {
	directory := repo.RelativePath()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return
	}
	if j := q.jobs[directory]; j != nil {
		j.repo, j.removal = repo, removal
		if !removal || !j.runningRemoval {
			j.again = true
		}
		return
	}
	q.jobs[directory] = &job{repo: repo, removal: removal}
	q.ready = append(q.ready, directory)
	if q.workers < q.width {
		q.workers++
		q.wg.Go(q.work)
	}
}

// work runs jobs until none waits. A mirror's second run follows its first on
// the same worker, ahead of the mirrors that wait.
func (q *Queue) work() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.ready) > 0 {
		directory := q.ready[0]
		q.ready = q.ready[1:]
		j := q.jobs[directory]
		for more := true; more; more = j.again && q.ctx.Err() == nil {
			repo, removal := j.repo, j.removal
			j.runningRemoval, j.again = removal, false
			q.mu.Unlock()
			q.run(repo, removal)
			q.mu.Lock()
		}
		delete(q.jobs, directory)
	}
	q.workers--
}

func (q *Queue) run(repo platform.Repo, removal bool) {
	defer func() {
		// Without this one panic would end the daemon.
		if bug := recover(); bug != nil {
			q.log.Error(fmt.Sprintf("a job on %s could not be finished", repo.Label()),
				"error", fmt.Sprint(bug), "stack", string(debug.Stack()))
		}
	}()
	if removal {
		q.remove(q.ctx, repo)
	} else {
		q.sync(q.ctx, repo)
	}
}

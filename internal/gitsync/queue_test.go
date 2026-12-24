package gitsync

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
)

const patience = 20 * time.Second

func repo(id, name string) platform.Repo { return platform.Repo{ID: id, ProjectID: "p", Name: name} }

var one, two, three = repo("r1", "one"), repo("r2", "two"), repo("r3", "three")

// jobs records what a queue runs, as "sync <id>" and "remove <id>", and holds
// each job until let.
type jobs struct {
	t       *testing.T
	q       *Queue
	log     bytes.Buffer // read only after the queue ended
	started chan string
	free    chan struct{}

	mu      sync.Mutex
	running map[string]bool
	most    int
	ran     []string
}

func newJobs(t *testing.T, width int) *jobs {
	j := &jobs{t: t, started: make(chan string, 100), free: make(chan struct{}, 100), running: map[string]bool{}}
	action := func(what string) Action {
		return func(ctx context.Context, r platform.Repo) { j.run(ctx, what+" "+r.ID, r.RelativePath()) }
	}
	j.q = NewQueue(width, action("sync"), action("remove"), logging.New(&j.log, slog.LevelInfo))
	t.Cleanup(func() {
		j.q.Stop()
		j.idle(j.q.Wait)
	})
	return j
}

func (j *jobs) run(ctx context.Context, what, directory string) {
	j.mu.Lock()
	if j.running[directory] {
		j.t.Errorf("%s runs beside another job of the same mirror", what)
	}
	j.running[directory] = true
	j.most = max(j.most, len(j.running))
	j.ran = append(j.ran, what)
	j.mu.Unlock()
	j.started <- what
	select {
	case <-j.free:
	case <-ctx.Done():
	}
	j.mu.Lock()
	delete(j.running, directory)
	j.mu.Unlock()
}

// starts waits for the next job to begin.
func (j *jobs) starts(want string) {
	j.t.Helper()
	select {
	case got := <-j.started:
		if got != want {
			j.t.Fatalf("%s started, want %s", got, want)
		}
	case <-time.After(patience):
		j.t.Fatalf("timed out waiting for %s", want)
	}
}

// let ends n jobs.
func (j *jobs) let(n int) {
	for range n {
		j.free <- struct{}{}
	}
}

func (j *jobs) idle(wait func()) {
	j.t.Helper()
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(patience):
		j.t.Fatal("timed out waiting for the queue")
	}
}

// ends waits for the workers and compares everything that ran.
func (j *jobs) ends(want ...string) {
	j.t.Helper()
	j.idle(j.q.Wait)
	j.mu.Lock()
	defer j.mu.Unlock()
	if !slices.Equal(j.ran, want) {
		j.t.Fatalf("ran %q, want %q", j.ran, want)
	}
	if len(j.q.jobs) != 0 || len(j.q.ready) != 0 || j.q.workers != 0 {
		j.t.Fatalf("left behind: %v %v %d", j.q.jobs, j.q.ready, j.q.workers)
	}
}

// Java: SyncQueueTest.aBurstDuringASyncCostsExactlyOneMoreSync
func TestABurstDuringASyncCostsExactlyOneMoreSync(t *testing.T) {
	j := newJobs(t, 2)
	j.q.Request(one)
	j.starts("sync r1")
	for range 10 {
		j.q.Request(one)
	}
	if !j.q.Busy(one) || j.q.Busy(two) {
		t.Error("busy is wrong")
	}
	j.let(2)
	j.ends("sync r1", "sync r1")
	if j.q.Busy(one) || j.most != 1 {
		t.Error(j.most)
	}
}

// Java: SyncQueueTest.aRequestForASyncOnlyQueuedIsThatSync
func TestARequestForASyncOnlyQueuedIsThatSync(t *testing.T) {
	j := newJobs(t, 1)
	j.q.Request(three)
	j.starts("sync r3")
	for range 2 {
		j.q.Request(one)
		j.q.Remove(two)
	}
	if len(j.q.ready) != 2 {
		t.Error(j.q.ready)
	}
	j.let(3)
	j.ends("sync r3", "sync r1", "remove r2")
	if j.q.Busy(one) || j.q.Busy(two) {
		t.Error("still busy")
	}
}

// Java: SyncQueueTest.aRemovalAskedWhileTheSameRemovalRunsIsFoldedIntoIt
func TestARemovalAskedWhileTheSameRemovalRunsIsFoldedIntoIt(t *testing.T) {
	j := newJobs(t, 1)
	j.q.Remove(one)
	j.starts("remove r1")
	j.q.Remove(one)
	j.let(1)
	j.ends("remove r1")
}

func TestNoMoreJobsThanTheWidthRunAtOnceAndTheOldestIsNext(t *testing.T) {
	j := newJobs(t, 2)
	var want []string
	for i := range 6 {
		j.q.Request(repo(fmt.Sprint(i), fmt.Sprint("n", i)))
		want = append(want, fmt.Sprint("sync ", i))
	}
	for range 2 {
		select {
		case <-j.started:
		case <-time.After(patience):
			t.Fatal("two do not run at once")
		}
	}
	select {
	case s := <-j.started:
		t.Fatalf("%s started as the third", s)
	case <-time.After(50 * time.Millisecond):
	}
	for i := 2; i < 6; i++ {
		j.let(1)
		j.starts(want[i])
	}
	j.let(2)
	j.idle(j.q.Wait)
	slices.Sort(j.ran)
	if j.most != 2 || !slices.Equal(j.ran, want) {
		t.Fatal(j.most, j.ran)
	}
}

func TestARemovalWaitsForTheRunningSyncOfItsMirrorAndForNoOther(t *testing.T) {
	j := newJobs(t, 2)
	j.q.Request(one)
	j.starts("sync r1")
	j.q.Remove(one)
	j.q.Remove(two)
	j.starts("remove r2")
	select {
	case s := <-j.started:
		t.Fatalf("%s started beside the sync", s)
	case <-time.After(50 * time.Millisecond):
	}
	j.let(2)
	j.starts("remove r1")
	j.let(1)
	j.ends("sync r1", "remove r2", "remove r1")
}

func TestTheLastRequestIsTheOneThatRunsNext(t *testing.T) {
	j := newJobs(t, 1)
	j.q.Request(one)
	j.starts("sync r1")
	j.q.Remove(one)
	j.q.Request(one)
	j.let(1)
	j.starts("sync r1")
	j.q.Request(one)
	j.q.Remove(one)
	j.let(1)
	j.starts("remove r1")
	// A sync that waits behind the removal, and a removal after it all the same.
	j.q.Request(one)
	j.q.Remove(one)
	j.let(1)
	j.starts("remove r1")
	j.q.Request(one)
	j.let(2)
	j.ends("sync r1", "sync r1", "remove r1", "remove r1", "sync r1")
}

func TestARepositoryMadeAgainUnderItsNameSharesItsMirrorsTurn(t *testing.T) {
	j := newJobs(t, 2)
	j.q.Request(one)
	j.starts("sync r1")
	again := repo("r9", "one")
	j.q.Request(again)
	if !j.q.Busy(again) {
		t.Error("not busy")
	}
	j.let(2)
	j.ends("sync r1", "sync r9")
}

func TestAJobThatPanicsEndsOnlyItselfAndIsLogged(t *testing.T) {
	var log bytes.Buffer
	started, held := make(chan struct{}), make(chan struct{})
	runs := 0
	q := NewQueue(1, func(context.Context, platform.Repo) {
		if runs++; runs == 1 {
			close(started)
			<-held
			panic("broken")
		}
	}, nil, logging.New(&log, slog.LevelInfo))
	q.Request(one)
	<-started
	q.Request(one)
	q.Request(two)
	close(held)
	q.Wait()
	if runs != 3 || q.Busy(one) || !strings.Contains(log.String(), "a job on p/one could not be finished") {
		t.Fatal(runs, log.String())
	}
}

func TestAStopEndsWhatRunsAndDropsWhatWaits(t *testing.T) {
	j := newJobs(t, 1)
	j.q.Request(one)
	j.starts("sync r1")
	j.q.Request(one)
	j.q.Remove(two)
	j.q.Stop()
	j.q.Request(three)
	j.q.Remove(one)
	j.ends("sync r1")
	j.q.Stop()
}

// A job may ask the queue for more, as a sync that finds its listing old does.
func TestAJobMayUseTheQueue(t *testing.T) {
	var q *Queue
	var ran []string
	q = NewQueue(1, func(_ context.Context, r platform.Repo) {
		ran = append(ran, "sync "+r.ID)
		if q.Busy(r) {
			q.Remove(r)
			q.Remove(two)
		}
	}, func(_ context.Context, r platform.Repo) { ran = append(ran, "remove "+r.ID) }, logging.Discard())
	q.Request(one)
	q.Wait()
	if want := []string{"sync r1", "remove r1", "remove r2"}; !slices.Equal(ran, want) {
		t.Fatal(ran)
	}
}

// Many askers at once: nothing runs twice at once, and every repository is
// synced after its last request.
func TestManyAskersLoseNothing(t *testing.T) {
	const repos, askers, rounds = 5, 8, 50
	var mu sync.Mutex
	asked, seen, running := [repos]int{}, [repos]int{}, [repos]bool{}
	index := func(r platform.Repo) int { return int(r.ID[0] - '0') }
	q := NewQueue(3, func(_ context.Context, r platform.Repo) {
		i := index(r)
		mu.Lock()
		if running[i] {
			t.Errorf("%v runs twice", r)
		}
		running[i], seen[i] = true, asked[i]
		mu.Unlock()
		time.Sleep(50 * time.Microsecond)
		mu.Lock()
		running[i] = false
		mu.Unlock()
	}, nil, logging.Discard())
	var all sync.WaitGroup
	for a := range askers {
		all.Go(func() {
			for n := range rounds {
				i := (a + n) % repos
				mu.Lock()
				asked[i]++
				mu.Unlock()
				q.Request(repo(fmt.Sprint(i), fmt.Sprint("n", i)))
			}
		})
	}
	all.Wait()
	q.Wait()
	if seen != asked {
		t.Fatalf("asked %v, last sync saw %v", asked, seen)
	}
}

package gitstore

import (
	"context"
	"slices"
	"sync"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
)

// upkeep runs maintain for one mirror at a time, beside the syncs: a mirror that
// is being packed anew must not keep its next push waiting.
type upkeep struct {
	maintain func(context.Context, platform.Repo)
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	mu      sync.Mutex
	working bool            // a goroutine works off waiting
	waiting []platform.Repo // each mirror once, oldest first
	current *turn           // nil while none runs
}

type turn struct {
	mirror string // RelativePath
	cancel context.CancelFunc
	done   chan struct{}
}

func newUpkeep(maintain func(context.Context, platform.Repo)) *upkeep {
	u := &upkeep{maintain: maintain}
	u.ctx, u.cancel = context.WithCancel(context.Background())
	return u
}

// ask has repo's mirror looked after soon.
func (u *upkeep) ask(repo platform.Repo) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ctx.Err() != nil || slices.ContainsFunc(u.waiting, sameMirror(repo)) {
		return
	}
	u.waiting = append(u.waiting, repo)
	if !u.working {
		u.working = true
		u.wg.Go(u.work)
	}
}

// end returns once nothing of the upkeep runs or waits in repo's mirror.
func (u *upkeep) end(repo platform.Repo) {
	u.mu.Lock()
	u.waiting = slices.DeleteFunc(u.waiting, sameMirror(repo))
	t := u.current
	u.mu.Unlock()
	if t != nil && t.mirror == repo.RelativePath() {
		t.cancel()
		<-t.done
	}
}

func (u *upkeep) stop() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.cancel()
	u.waiting = nil
}

func (u *upkeep) work() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for len(u.waiting) > 0 {
		repo := u.waiting[0]
		u.waiting = u.waiting[1:]
		ctx, cancel := context.WithCancel(u.ctx)
		t := &turn{repo.RelativePath(), cancel, make(chan struct{})}
		u.current = t
		u.mu.Unlock()
		u.maintain(ctx, repo)
		cancel()
		u.mu.Lock()
		u.current = nil
		close(t.done)
	}
	u.working = false
}

func sameMirror(repo platform.Repo) func(platform.Repo) bool {
	return func(other platform.Repo) bool { return other.RelativePath() == repo.RelativePath() }
}

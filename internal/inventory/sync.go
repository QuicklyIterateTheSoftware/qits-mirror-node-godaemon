// Package inventory deletes from the two caches what qits-artifacts no longer
// has. Java: Inventory, InventorySync.
//
// At start and every Config.Interval it reads two paged lists of qits-artifacts:
// its files, for artifactstore's registry part, and its image digests, for
// imagestore. What is held and not listed is deleted. The node asks, nobody tells
// it: one that was off while qits-artifacts cleaned up catches up at its start.
// The artifacts volume's old mirror part is never touched.
//
// # What keeps a file
//
// A mistake here empties the cache of a machine that builds releases. So:
//
//   - A list deletes only when all of it was read and nothing about it was odd;
//     README.md, "When a cached file is deleted", has the cases.
//   - What was put in place, or for an image read, since the moment before the
//     first page was asked for stays: the page that would name it may have gone by.
//   - What is being served or filled stays. The stores know that, so the Sync must
//     be given the very Store values that the servers work with.
package inventory

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

// stopLimit is how long Stop waits.
const stopLimit = 2 * time.Second

// Config is what a Sync works with.
type Config struct {
	// Artifacts and Images are the stores that are served from, nil for a part
	// that is off.
	Artifacts *artifactstore.Store
	Images    *imagestore.Store
	// Registry is qits-artifacts' origin, without a slash at its end.
	Registry string
	// Interval is from the end of one run to the start of the next.
	Interval time.Duration
	Client   *http.Client // stream.NewClient(stream.ConnectLimit)
	Tokens   *token.Source
	Log      *slog.Logger
}

// Sync is the inventory sync.
type Sync struct {
	c      Config
	reader reader

	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	started bool
	running sync.WaitGroup
}

// New starts nothing and touches nothing.
func New(c Config) *Sync {
	s := &Sync{c: c, reader: reader{
		client: c.Client, tokens: c.Tokens, origin: c.Registry,
		limits:  stream.Limits{Head: answerLimit, Idle: answerLimit},
		maxPage: maxPage, maxEntries: maxEntries,
	}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s
}

// Start begins the first run and does not wait. It does nothing when both parts
// are off, the second time, and after a Stop.
func (s *Sync) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.ctx.Err() != nil || s.c.Artifacts == nil && s.c.Images == nil {
		return
	}
	s.started = true
	s.c.Log.Info(fmt.Sprintf("the inventory sync runs now and every %s", s.c.Interval))
	s.running.Go(func() {
		for {
			s.runLogged()
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(s.c.Interval):
			}
		}
	})
}

// Stop ends a run where it is, without a log line, and waits a moment for that.
// No file is deleted after it, except one that a disk that hangs is still at.
func (s *Sync) Stop() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	ended := make(chan struct{})
	go func() { s.running.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(stopLimit):
	}
}

func (s *Sync) runLogged() {
	defer func() {
		if bug := recover(); bug != nil {
			s.c.Log.Error("inventory sync: the run failed", "error", fmt.Sprint(bug), "stack", string(debug.Stack()))
		}
	}()
	s.run()
}

// run syncs the parts that are on, once.
func (s *Sync) run() []outcome {
	var outcomes []outcome
	if s.c.Artifacts != nil {
		outcomes = append(outcomes, s.registry())
	}
	if s.c.Images != nil {
		outcomes = append(outcomes, s.images())
	}
	if s.ctx.Err() != nil {
		return outcomes // broken off: its numbers say nothing
	}
	for _, o := range outcomes {
		if o.reason == nil {
			s.c.Log.Info(o.summary())
			if o.kind == "registry files" {
				s.c.Log.Info(fmt.Sprintf("artifacts: the registry part holds %d files, %d bytes", o.heldFiles, o.heldBytes))
			}
		} else {
			s.c.Log.Warn(o.summary())
		}
	}
	return outcomes
}

// outcome is one part's run.
type outcome struct {
	kind   string
	reason error // why nothing was deleted, nil when the list was whole
	// kept is listed. The others are not: young was put in place since the read
	// began, busy is in use or could not be deleted.
	kept, deleted, young, busy int
	// heldFiles and heldBytes are what remains in registry/ after a whole run.
	heldFiles int
	heldBytes int64
}

// summary is the log line. The change-over from the Java daemon compares it.
func (o outcome) summary() string {
	if o.reason != nil {
		return fmt.Sprintf("inventory sync, %s: nothing deleted because %s", o.kind, o.reason)
	}
	return fmt.Sprintf("inventory sync, %s: %d kept, %d deleted, %d skipped (%d written since the read began, %d in use)",
		o.kind, o.kept, o.deleted, o.young+o.busy, o.young, o.busy)
}

// list reads one list and logs its size, which decides how much memory a run takes.
func (s *Sync) list(k kind) (map[string]struct{}, error) {
	listed, pages, err := s.reader.read(s.ctx, k)
	if err == nil {
		s.c.Log.Info(fmt.Sprintf("inventory sync: qits-artifacts lists %d %s on %d pages", len(listed), k.field, pages))
	}
	return listed, err
}

// registry syncs the artifacts cache.
func (s *Sync) registry() outcome {
	o := outcome{kind: "registry files"}
	began := time.Now() // before the first page
	listed, err := s.list(files)
	if err != nil {
		o.reason = err
		return o
	}
	held, err := s.c.Artifacts.Held(s.ctx, artifactstore.Registry)
	if err != nil {
		o.reason = fmt.Errorf("the cache could not be listed (%w)", err)
		return o
	}
	for _, f := range held {
		if s.ctx.Err() != nil {
			return o
		}
		if isListed(listed, f.Path) {
			o.kept++
			o.heldFiles++
			o.heldBytes += f.Size
			continue
		}
		removal, err := s.c.Artifacts.Remove(artifactstore.Registry, f.Path, began)
		if err != nil {
			s.c.Log.Warn(fmt.Sprintf("inventory sync: registry%s could not be deleted (%v)", f.Path, err))
			o.busy++
			o.heldFiles++
			o.heldBytes += f.Size
			continue
		}
		switch removal {
		case artifactstore.Deleted:
			o.deleted++
			s.c.Log.Debug("inventory sync: deleted registry" + f.Path)
		case artifactstore.Young:
			o.young++
			o.heldFiles++
			o.heldBytes += f.Size
		case artifactstore.Busy:
			o.busy++
			o.heldFiles++
			o.heldBytes += f.Size
		}
	}
	return o
}

// isListed is whether path is listed, or the file that it is a checksum of:
// qits-artifacts makes the checksums itself and lists none.
func isListed(listed map[string]struct{}, path string) bool {
	if _, ok := listed[path]; ok {
		return true
	}
	for _, suffix := range []string{".md5", ".sha1", ".sha256", ".sha512"} {
		if of, ok := strings.CutSuffix(path, suffix); ok {
			_, ok = listed[of]
			return ok
		}
	}
	return false
}

// images syncs the image cache.
func (s *Sync) images() outcome {
	o := outcome{kind: "images"}
	began := time.Now()
	listed, err := s.list(digests)
	if err != nil {
		o.reason = fmt.Errorf("qits-artifacts' digests: %w", err)
		return o
	}
	for _, hex := range s.c.Images.HeldDigests() {
		if s.ctx.Err() != nil {
			return o
		}
		digest := "sha256:" + hex
		if _, ok := listed[digest]; ok {
			o.kept++
			continue
		}
		switch s.c.Images.Remove(hex, began) {
		case imagestore.Deleted:
			o.deleted++
			s.c.Log.Debug("inventory sync: deleted " + digest)
		case imagestore.Young:
			o.young++
		case imagestore.Busy, imagestore.Failed:
			o.busy++
		}
	}
	return o
}

package names

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"time"
)

const (
	// Every is from one check to the next.
	Every = 30 * time.Second
	// Patience is how long every check must fail: a router that restarts, or a
	// laptop on its way to another network, is back before that.
	Patience = 5 * time.Minute
)

// Watch repeats a Check. Every and Patience are the usual ones when they are 0.
type Watch struct {
	Check    Check
	Every    time.Duration
	Patience time.Duration
}

// Run is nil when ctx ends, and an error once every check has failed for the time
// of Patience. The first check comes after Every, because the start has just made one.
func (w Watch) Run(ctx context.Context, log *slog.Logger) error {
	patience := cmp.Or(w.Patience, Patience)
	next := time.NewTicker(cmp.Or(w.Every, Every))
	defer next.Stop()
	var since time.Time // of the first check that failed, zero after a good one
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-next.C:
		}
		err := w.Check.Run(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err == nil && since.IsZero():
		case err == nil:
			log.Info(fmt.Sprintf("the name server check is good again after %s", time.Since(since).Round(time.Second)))
			since = time.Time{}
		case since.IsZero():
			since = time.Now()
			log.Warn(fmt.Sprintf("%v. The mirror ends if this lasts %s", err, patience))
		case time.Since(since) >= patience:
			return fmt.Errorf("the name server check has failed for %s: %w", time.Since(since).Round(time.Second), err)
		}
	}
}

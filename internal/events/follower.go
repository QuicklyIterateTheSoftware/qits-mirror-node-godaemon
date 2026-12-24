// Package events follows the platform's event stream for what the githost
// announces about repositories. Java: EventFollower, SseParser and RepoEvent.
//
// The stream never replays. Whatever happens while it is down is lost, so
// whoever listens reads everything again on each Connected.
package events

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const (
	// IdleLimit is three of the service's keepalives missed: a connection can stay
	// open on this side long after the other is gone.
	IdleLimit = 60 * time.Second
	// FirstBackoff is the wait before the first reconnect. It doubles up to
	// MaxBackoff, and starts again after a connect.
	FirstBackoff = 1 * time.Second
	MaxBackoff   = 30 * time.Second

	headLimit = 30 * time.Second
	// maxFrame bounds what one frame may hold in memory, in bytes.
	maxFrame = 8 << 20
)

// Listener is told what happens on the stream, always from the goroutine of
// Run. While one of its methods runs, nothing is read, so each must return soon.
type Listener interface {
	// Connected: the stream answered 200, nothing pushed from here on is missed.
	Connected()
	// Disconnected follows each Connected, when the stream ended for any reason,
	// a stop included.
	Disconnected()
	// Frame gets one event's data. A panic in it is logged and ends that frame only.
	Frame(data string)
}

// Config is what a Follower needs. The three durations are the constants above
// when zero.
type Config struct {
	Client    *http.Client // stream.NewClient's
	EventsURL string       // qits-events' origin
	Tokens    *token.Source
	Listener  Listener
	Log       *slog.Logger

	IdleLimit, FirstBackoff, MaxBackoff time.Duration
}

// Follower keeps one connection to the event stream.
type Follower struct {
	c            Config
	url          string
	limits       stream.Limits
	maxFrame     int
	sleep        func(context.Context, time.Duration)
	wasConnected bool
}

// NewFollower connects to nothing yet.
func NewFollower(c Config) *Follower {
	defaultTo := func(d *time.Duration, value time.Duration) {
		if *d == 0 {
			*d = value
		}
	}
	defaultTo(&c.IdleLimit, IdleLimit)
	defaultTo(&c.FirstBackoff, FirstBackoff)
	defaultTo(&c.MaxBackoff, MaxBackoff)
	return &Follower{
		c:        c,
		url:      c.EventsURL + "/events/api/stream?names=" + strings.Join(names, ","),
		limits:   stream.Limits{Head: headLimit, Idle: c.IdleLimit},
		maxFrame: maxFrame,
		sleep:    sleep,
	}
}

// Run follows the stream until ctx ends, and nothing else ends it: every refusal
// is tried again, also a 401 or a 404, so that a mirror whose client is refused
// for a while recovers by itself. Call it once.
func (f *Follower) Run(ctx context.Context) {
	backoff := f.c.FirstBackoff
	for ctx.Err() == nil {
		connected, trouble := f.follow(ctx)
		if ctx.Err() != nil {
			break
		}
		if connected {
			backoff = f.c.FirstBackoff
		}
		again := ""
		if f.wasConnected {
			again = " (every repository is fetched again once it connects)"
		}
		f.c.Log.Warn(fmt.Sprintf("%s; reconnecting in %d s%s", trouble, int64(backoff.Seconds()), again))
		f.sleep(ctx, backoff)
		backoff = min(2*backoff, f.c.MaxBackoff)
	}
	f.c.Log.Info("event stream stopped")
}

// follow is one connection, from the request to its end. It answers whether the
// stream was open at all and what ended it.
func (f *Follower) follow(ctx context.Context) (connected bool, trouble string) {
	bearer, err := f.c.Tokens.Token(ctx)
	if err != nil {
		return false, fmt.Sprintf("the stream could not be opened (%s)", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return false, fmt.Sprintf("the stream could not be opened (%s)", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := stream.Do(f.c.Client, req, f.limits)
	if err != nil {
		return false, fmt.Sprintf("the stream could not be opened (%s)", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			f.c.Tokens.Drop(bearer)
		}
		return false, fmt.Sprintf("the stream answered %d", resp.StatusCode)
	}
	if ctx.Err() != nil {
		return false, ""
	}
	how := "connected to"
	if f.wasConnected {
		how = "connected again to"
	}
	f.wasConnected = true
	f.c.Log.Info(how + " " + f.url)
	f.c.Listener.Connected()
	defer f.c.Listener.Disconnected()
	return true, f.read(ctx, resp.Body)
}

func (f *Follower) read(ctx context.Context, body io.Reader) (trouble string) {
	var parser Parser
	lines := lineReader{in: bufio.NewReader(body), left: f.maxFrame}
	for {
		line, err := lines.next()
		if ctx.Err() != nil {
			return ""
		}
		if idle, ok := errors.AsType[*stream.IdleError](err); ok {
			return fmt.Sprintf("the stream sent nothing, not even a keepalive, for %d s", int64(idle.Limit.Seconds()))
		}
		if err == io.EOF {
			return "the stream ended"
		}
		if err != nil {
			return fmt.Sprintf("the stream dropped (%s)", err)
		}
		if line == "" {
			lines.left = f.maxFrame
		}
		if event, ok := parser.Accept(line); ok {
			f.frame(event.Data)
		}
	}
}

func (f *Follower) frame(data string) {
	defer func() {
		if bug := recover(); bug != nil {
			f.c.Log.Error("a frame could not be handled; the stream carries on",
				"error", fmt.Sprint(bug), "stack", string(debug.Stack()))
		}
	}()
	f.c.Listener.Frame(data)
}

func sleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

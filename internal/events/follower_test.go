package events

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const patience = 20 * time.Second

// heard is a Listener that hands on what it is told, "+", "-" or the frame.
type heard struct {
	c       chan string
	onFrame func(string)
}

func (h heard) Connected()    { h.c <- "+" }
func (h heard) Disconnected() { h.c <- "-" }
func (h heard) Frame(data string) {
	h.c <- data
	if h.onFrame != nil {
		h.onFrame(data)
	}
}

type buffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// follow is a running Follower and what a test sees of it.
type follow struct {
	t      *testing.T
	f      *Follower
	heard  heard
	log    *buffer
	minted atomic.Int32
	stop   context.CancelFunc
	ended  chan struct{}
}

// newFollow makes a follower of a stream that h serves; tokens are t1, t2, ….
func newFollow(t *testing.T, h http.HandlerFunc) *follow {
	t.Helper()
	w := &follow{t: t, heard: heard{c: make(chan string, 100)}, log: &buffer{}, ended: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = fmt.Fprintf(rw, `{"access_token":"t%d","expires_in":3600}`, w.minted.Add(1))
			return
		}
		h(rw, r)
	}))
	t.Cleanup(server.Close)
	client := stream.NewClient(stream.ConnectLimit)
	t.Cleanup(client.CloseIdleConnections)
	w.f = NewFollower(Config{
		Client: client, EventsURL: server.URL, Listener: w.heard, Log: logging.New(w.log, slog.LevelInfo),
		Tokens:       token.New(token.Config{Client: client, URL: server.URL + "/token", ClientID: "id"}),
		IdleLimit:    patience,
		FirstBackoff: time.Millisecond, MaxBackoff: 4 * time.Millisecond,
	})
	return w
}

func (w *follow) run() {
	ctx, cancel := context.WithCancel(context.Background())
	w.stop = cancel
	go func() {
		w.f.Run(ctx)
		close(w.ended)
	}()
	w.t.Cleanup(w.end)
}

// end stops the follower and waits for it.
func (w *follow) end() {
	w.t.Helper()
	w.stop()
	select {
	case <-w.ended:
	case <-time.After(patience):
		w.t.Error("the follower does not stop")
	}
}

func (w *follow) hears(want ...string) {
	w.t.Helper()
	for _, s := range want {
		select {
		case got := <-w.heard.c:
			if got != s {
				w.t.Fatalf("heard %q, want %q", got, s)
			}
		case <-time.After(patience):
			w.t.Fatalf("timed out waiting for %q; log:\n%s", s, w.log)
		}
	}
}

func (w *follow) logged(want string) {
	w.t.Helper()
	for deadline := time.Now().Add(patience); !strings.Contains(w.log.String(), want); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			w.t.Fatalf("not logged: %s\n%s", want, w.log)
		}
	}
}

func send(w http.ResponseWriter, text string) {
	_, _ = io.WriteString(w, text)
	_ = http.NewResponseController(w).Flush()
}

func untilGone(r *http.Request) { <-r.Context().Done() }

func TestTheStreamIsAskedForTheEightNamesWithTheBearerAndItsFramesArriveInOrder(t *testing.T) {
	asked := make(chan *http.Request, 1)
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		asked <- r.Clone(context.Background())
		send(rw, ":open\n\ndata:one\n\n:keepalive\n\nid:7\ndata:two\ndata:lines\n\n")
		untilGone(r)
	})
	w.run()
	w.hears("+", "one", "two\nlines")
	r := <-asked
	if r.Method != "GET" || r.RequestURI != "/events/api/stream?names=SCMPublishCommit,SCMPublishTag,SCMDeleteBranch,"+
		"SCMDeleteTag,RepositoryArchived,RepositoryUnarchived,RepositoryRenamed,RepositoryDeleted" {
		t.Error(r.Method, r.RequestURI)
	}
	if r.Header.Get("Authorization") != "Bearer t1" || r.Header.Get("Accept") != "text/event-stream" {
		t.Error(r.Header)
	}
	w.end()
	w.hears("-")
	w.logged("event stream stopped")
	if strings.Contains(w.log.String(), "reconnecting") {
		t.Errorf("a stop is no trouble:\n%s", w.log)
	}
}

func TestASilentStreamIsDroppedAndOpenedAgain(t *testing.T) {
	var opened atomic.Int32
	dropped := make(chan struct{}, 10)
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		send(rw, ":open\n\n")
		if opened.Add(1) == 1 {
			untilGone(r)
			dropped <- struct{}{}
			return
		}
		send(rw, "data:again\n\n")
		untilGone(r)
	})
	w.f.limits.Idle = 100 * time.Millisecond
	w.run()
	w.hears("+", "-", "+", "again")
	<-dropped
	w.logged("the stream sent nothing, not even a keepalive, for 0 s; reconnecting in 0 s (every repository is fetched again once it connects)")
	w.logged("connected again to ")
}

func TestKeepalivesKeepAStreamForLongerThanTheIdleLimit(t *testing.T) {
	const idle = 2 * time.Second
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		send(rw, ":open\n\n")
		for start := time.Now(); time.Since(start) < idle+idle/2; time.Sleep(idle / 20) {
			send(rw, ":keepalive\n\n")
		}
		send(rw, "data:late\n\n")
		untilGone(r)
	})
	w.f.limits.Idle = idle
	w.run()
	w.hears("+", "late")
}

func TestTheDefaultsAreJavas(t *testing.T) {
	f := NewFollower(Config{})
	if f.limits != (stream.Limits{Head: 30 * time.Second, Idle: 60 * time.Second}) ||
		f.c.FirstBackoff != time.Second || f.c.MaxBackoff != 30*time.Second {
		t.Fatal(f.limits, f.c)
	}
}

func TestTheWaitDoublesToItsLimitAndStartsAgainAfterAConnect(t *testing.T) {
	var asked atomic.Int32
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		if n := asked.Add(1); n == 8 {
			send(rw, "data:x\n\n") // and the stream ends
			return
		} else if n == 9 {
			// Not a mere close: the transport itself asks again after that.
			c, _, _ := http.NewResponseController(rw).Hijack()
			_, _ = io.WriteString(c, "no HTTP\r\n\r\n")
			_ = c.Close()
			return
		}
		rw.WriteHeader(503)
	})
	w.f.c.FirstBackoff, w.f.c.MaxBackoff = FirstBackoff, MaxBackoff
	waits := make(chan time.Duration)
	w.f.sleep = func(ctx context.Context, d time.Duration) {
		select {
		case waits <- d:
		case <-ctx.Done():
		}
	}
	w.run()
	var got []time.Duration
	for range 11 {
		select {
		case d := <-waits:
			got = append(got, d/time.Second)
		case <-time.After(patience):
			t.Fatal(got)
		}
	}
	if want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 1, 2, 4, 8}; !slices.Equal(got, want) {
		t.Fatal(got)
	}
	w.hears("+", "x", "-")
	w.logged(`msg="the stream answered 503; reconnecting in 16 s"`)
	w.logged(`the stream ended; reconnecting in 1 s (every`)
	w.logged(`the stream could not be opened (`)
}

func TestARefusedTokenIsReplacedForTheNextTry(t *testing.T) {
	asked := make(chan string, 100)
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		bearer := r.Header.Get("Authorization")
		asked <- bearer
		if bearer == "Bearer t1" {
			rw.WriteHeader(401)
			return
		}
		send(rw, "data:in\n\n")
		untilGone(r)
	})
	w.run()
	w.hears("+", "in")
	if a, b := <-asked, <-asked; a != "Bearer t1" || b != "Bearer t2" || len(asked) != 0 {
		t.Fatal(a, b, len(asked))
	}
	w.logged("the stream answered 401; reconnecting in ")
}

// Another refusal keeps the token, and none ends the follower.
func TestEveryOtherRefusalIsTriedAgainWithTheSameToken(t *testing.T) {
	statuses := []int{400, 403, 404, 204, 302, 500}
	var n atomic.Int32
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		if i := int(n.Add(1)); i <= len(statuses) {
			rw.Header().Set("Location", "/elsewhere")
			rw.WriteHeader(statuses[i-1])
			return
		}
		send(rw, "data:"+r.Header.Get("Authorization")+"\n\n")
		untilGone(r)
	})
	w.run()
	w.hears("+", "Bearer t1")
}

func TestATokenThatCannotBeHadIsTriedAgain(t *testing.T) {
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(500) })
	w.f.c.Tokens = token.New(token.Config{Client: w.f.c.Client, URL: w.f.c.EventsURL + "/no-token", ClientID: "id"})
	w.run()
	w.logged("the stream could not be opened (the token endpoint answered 500 for id); reconnecting in ")
}

func TestAFrameThatCannotBeHandledIsLoggedAndTheStreamGoesOn(t *testing.T) {
	var opened atomic.Int32
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		opened.Add(1)
		send(rw, "data:bad\n\ndata:good\n\n")
		untilGone(r)
	})
	w.f.c.Listener = heard{c: w.heard.c, onFrame: func(data string) {
		if data == "bad" {
			var none *follow
			none.log = nil
		}
	}}
	w.run()
	w.hears("+", "bad", "good")
	w.logged("a frame could not be handled; the stream carries on")
	if opened.Load() != 1 {
		t.Error("the stream was opened again")
	}
}

func TestAStreamThatBreaksInsideAFrameLosesThatFrameOnly(t *testing.T) {
	var opened atomic.Int32
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		if opened.Add(1) == 1 {
			send(rw, "data:whole\n\ndata:half")
			panic(http.ErrAbortHandler)
		}
		send(rw, "data:next\n\n")
		untilGone(r)
	})
	w.run()
	w.hears("+", "whole", "-", "+", "next")
	w.logged("the stream dropped (")
}

func TestAFrameLargerThanTheLimitDropsTheStream(t *testing.T) {
	for name, frame := range map[string]string{
		"one line": "data:" + strings.Repeat("x", 2000), "many lines": strings.Repeat("data\n", 400),
	} {
		t.Run(name, func(t *testing.T) {
			var opened atomic.Int32
			w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
				if opened.Add(1) == 1 {
					// Many small ones do not add up.
					send(rw, strings.Repeat(":"+strings.Repeat("k", 500)+"\n\n", 10)+frame)
					untilGone(r)
					return
				}
				send(rw, "data:next\n\n")
				untilGone(r)
			})
			w.f.maxFrame = 1000
			w.run()
			w.hears("+", "-", "+", "next")
			w.logged("the stream dropped (a frame is larger than the mirror reads)")
		})
	}
}

func TestAStopEndsEveryWait(t *testing.T) {
	arrived := make(chan struct{}, 100)
	for name, h := range map[string]http.HandlerFunc{
		"for the head": func(_ http.ResponseWriter, r *http.Request) {
			arrived <- struct{}{}
			untilGone(r)
		},
		"for a frame": func(rw http.ResponseWriter, r *http.Request) {
			send(rw, ":open\n\n")
			arrived <- struct{}{}
			untilGone(r)
		},
		"between two tries": func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(503)
			arrived <- struct{}{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFollow(t, h)
			w.f.c.FirstBackoff = time.Hour
			w.run()
			<-arrived
			if name == "between two tries" {
				w.logged("reconnecting in 3600 s")
			}
			w.end()
			close(w.heard.c)
			var told string
			for s := range w.heard.c {
				told += s
			}
			if told != "" && told != "+-" {
				t.Fatalf("heard %q", told)
			}
			w.logged("event stream stopped")
		})
	}
}

func TestNoFrameArrivesAfterAStop(t *testing.T) {
	w := newFollow(t, func(rw http.ResponseWriter, r *http.Request) {
		send(rw, "data:one\n\ndata:two\n\n")
		untilGone(r)
	})
	w.f.c.Listener = heard{c: w.heard.c, onFrame: func(string) { w.stop() }}
	w.run()
	w.hears("+", "one", "-")
}

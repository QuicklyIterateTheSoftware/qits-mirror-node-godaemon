package images

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// Store and upstream together, put together as imagestore's package comment says
// a server must.

func openStore(t *testing.T) (*imagestore.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := imagestore.Open(dir, 1<<30, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

// pull is one GET of a blob. client gets the bytes, as they arrive when teed.
func pull(ctx, fills context.Context, s *imagestore.Store, u *RegistryUpstream, url, hex string, client io.Writer, teed bool) (int, error) {
	defer s.Pin(hex)()
	for range 2 {
		if h, ok := s.Held(hex); ok {
			s.Read(hex)
			file, err := os.Open(h.File)
			if err != nil {
				return 502, err
			}
			defer func() { _ = file.Close() }()
			_, err = stream.Copy(client, file)
			return 200, err
		}
		fill, running, err := s.Begin(hex)
		if err != nil {
			return 502, err
		}
		if running != nil {
			o, err := running.Wait(ctx, imagestore.WaitLimit)
			if err != nil || !o.Held {
				return o.Status, err
			}
			continue
		}
		defer fill.Abandon(502, "the cache failed")
		resp, err := u.Send(fills, "GET", url, nil)
		if err != nil {
			fill.Abandon(502, "upstream failed: "+err.Error())
			return 502, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != 200 {
			fill.Abandon(resp.StatusCode, "upstream refused")
			return resp.StatusCode, nil
		}
		var to io.Writer = fill
		if teed {
			to = fill.Tee(client)
		}
		if _, err = stream.Copy(to, resp.Body); err != nil {
			fill.Abandon(502, "the fill failed: "+err.Error())
			return 502, err
		}
		if err := fill.Commit("", "registry.test"); err != nil {
			return 502, err
		}
		if teed {
			return 200, nil
		}
	}
	return 502, errors.New("the fill left nothing held")
}

func wantNothingLeft(t *testing.T, dir string, held ...string) {
	t.Helper()
	for sub, want := range map[string]int{"tmp": 0, "blobs/sha256": len(held)} {
		files, err := os.ReadDir(filepath.Join(dir, sub))
		if err != nil || len(files) != want {
			t.Fatalf("%s: %v %v", sub, files, err)
		}
	}
}

// Java: ImageCacheEndToEndTest.concurrentRequestsForOneDigestFillItOnce, without its HTTP server.
func TestConcurrentRequestsForOneDigestFillItOnce(t *testing.T) {
	g := newRegistry(t)
	u, _ := upstream(t, nil, nil)
	s, dir := openStore(t)
	b := content(2 << 20)
	path := "/v2/qits/app/blobs/sha256:" + hexOf(b)
	release := make(chan struct{})
	g.serve(path, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(b[:1<<20])
		<-release
		_, _ = w.Write(b[1<<20:])
	})
	type got struct {
		body   bytes.Buffer
		status int
		err    error
	}
	results := make(chan *got, 6)
	for range cap(results) {
		go func() {
			r := &got{}
			r.status, r.err = pull(t.Context(), t.Context(), s, u, g.url+path, hexOf(b), &r.body, true)
			results <- r
		}()
	}
	close(release)
	for range cap(results) {
		if r := <-results; r.status != 200 || r.err != nil || !bytes.Equal(r.body.Bytes(), b) {
			t.Fatal(r.status, r.err, r.body.Len())
		}
	}
	// And a held one asks nothing more.
	if status, err := pull(t.Context(), t.Context(), s, u, g.url+path, hexOf(b), io.Discard, true); status != 200 || err != nil {
		t.Fatal(status, err)
	}
	if requests, mints := g.counts(); requests != 1 || mints != 1 {
		t.Fatal(requests, mints)
	}
	wantNothingLeft(t, dir, hexOf(b))
}

// pipe is a client that reads a while and then leaves.
type pipe struct {
	first chan struct{}
	left  chan struct{}
	sent  int
}

func (p *pipe) Write(b []byte) (int, error) {
	if p.sent == 0 {
		close(p.first)
	}
	p.sent += len(b)
	select {
	case <-p.left:
		return 0, errors.New("the client left")
	default:
		return len(b), nil
	}
}

func TestTheFillGoesOnWhenItsFirstClientLeaves(t *testing.T) {
	g := newRegistry(t)
	u, _ := upstream(t, nil, nil)
	s, dir := openStore(t)
	b := content(1 << 20)
	path := "/v2/qits/app/blobs/sha256:" + hexOf(b)
	client := &pipe{first: make(chan struct{}), left: make(chan struct{})}
	request, leave := context.WithCancel(t.Context())
	g.serve(path, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(b[:1000])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-client.left:
		case <-time.After(patience):
		}
		_, _ = w.Write(b[1000:])
	})
	go func() {
		<-client.first // it has bytes while the fill is running
		leave()
		close(client.left)
	}()
	if status, err := pull(request, t.Context(), s, u, g.url+path, hexOf(b), client, true); status != 200 || err != nil {
		t.Fatal(status, err)
	}
	if client.sent == len(b) {
		t.Error("the client that left was still written to")
	}
	var next bytes.Buffer
	if _, err := pull(t.Context(), t.Context(), s, u, g.url+path, hexOf(b), &next, true); err != nil || !bytes.Equal(next.Bytes(), b) {
		t.Fatal(err, next.Len())
	}
	if requests, _ := g.counts(); requests != 1 {
		t.Fatal(requests)
	}
	wantNothingLeft(t, dir, hexOf(b))
}

func TestAFillThatDoesNotReachItsEndIsNotHeldAndCanBeRepeated(t *testing.T) {
	b := content(300_000)
	head := func(w http.ResponseWriter, n int) {
		w.Header().Set("Content-Length", "300000")
		_, _ = w.Write(b[:n])
		_ = http.NewResponseController(w).Flush()
	}
	const silent = "the upstream falls silent"
	for name, c := range map[string]struct {
		answer func(stop context.CancelFunc) http.HandlerFunc
		want   func(error) bool
	}{
		"the last byte is missing": {func(context.CancelFunc) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) { head(w, len(b)-1); panic(http.ErrAbortHandler) }
		}, func(err error) bool { return err != nil }},
		"the last byte is missing and no length says so": {func(context.CancelFunc) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b[:len(b)-1]) }
		}, func(err error) bool { var m *imagestore.MismatchError; return errors.As(err, &m) }},
		silent: {func(context.CancelFunc) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { head(w, 1000); <-r.Context().Done() }
		}, func(err error) bool { var i *stream.IdleError; return errors.As(err, &i) }},
		"the daemon stops": {func(stop context.CancelFunc) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { head(w, 1000); stop(); <-r.Context().Done() }
		}, func(err error) bool { return errors.Is(err, context.Canceled) }},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRegistry(t)
			clock := newTicking()
			u, _ := upstream(t, clock, func(c *Config) {
				if name == silent {
					c.Limits = stream.Limits{Head: patience, Idle: 200 * time.Millisecond}
				}
			})
			s, dir := openStore(t)
			path := "/v2/qits/app/blobs/sha256:" + hexOf(b)
			fills, stop := context.WithCancel(t.Context())
			defer stop()
			g.serve(path, c.answer(stop))
			status, err := pull(t.Context(), fills, s, u, g.url+path, hexOf(b), io.Discard, true)
			if status != 502 || !c.want(err) {
				t.Fatal(status, err)
			}
			if requests, _ := g.counts(); requests != 1 || len(clock.slept) != 0 {
				t.Fatal("a body that broke off was repeated", requests)
			}
			wantNothingLeft(t, dir)
			g.serveBytes(path, b)
			u, _ = upstream(t, nil, nil)
			if status, err := pull(t.Context(), t.Context(), s, u, g.url+path, hexOf(b), io.Discard, false); status != 200 || err != nil {
				t.Fatal(status, err)
			}
			wantNothingLeft(t, dir, hexOf(b))
		})
	}
}

// Java: ImageCacheEndToEndTest.bytesThatAreNotTheirDigestAreNeverStored, its blobs.
func TestALyingUpstreamIsAskedAgainAndNothingIsHeld(t *testing.T) {
	g := newRegistry(t)
	u, _ := upstream(t, nil, nil)
	s, dir := openStore(t)
	hex := hexOf(content(4096))
	g.serveBytes("/v2/a/blobs/sha256:"+hex, content(4096))
	for range 2 {
		var client bytes.Buffer
		status, err := pull(t.Context(), t.Context(), s, u, g.url+"/v2/a/blobs/sha256:"+hex, hex, &client, false)
		if status != 502 || err == nil || !strings.Contains(err.Error(), "not sha256:"+hex) || client.Len() != 0 {
			t.Fatal(status, err, client.Len())
		}
	}
	if requests, _ := g.counts(); requests != 2 {
		t.Fatal(requests)
	}
	wantNothingLeft(t, dir)
}

package images

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/doors"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	indexType = "application/vnd.oci.image.index.v1+json"
	blobType  = "application/octet-stream"
	plenty    = int64(1) << 30
	// fast is how much faster than ours the retries' clock runs.
	fast = 10
)

// cache is a Server on a port, wired as an images-only mirror. When the test ends
// it checks that no fill and no pin is left.
type cache struct {
	*Server
	t        *testing.T
	url      string
	dir      string
	store    *imagestore.Store
	log      *logs
	listener *httptest.Server
	running  sync.WaitGroup // the handlers
	shut     sync.Once
}

type options struct {
	dir        string
	maxBytes   int64
	wait       time.Duration
	limits     stream.Limits
	writeLimit time.Duration
	around     func(http.Handler) http.Handler
}

func newStandIn(t *testing.T) *standin.Registry {
	t.Helper()
	g, err := standin.StartRegistry("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	return g
}

func startCache(t *testing.T, registryURL string, o options) *cache {
	t.Helper()
	if o.dir == "" {
		o.dir = t.TempDir()
	}
	if o.maxBytes == 0 {
		o.maxBytes = plenty
	}
	store, err := imagestore.Open(o.dir, o.maxBytes, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	u, l := upstream(t, nil, func(c *Config) {
		c.ClientID, c.ClientSecret = standin.RegistryClientID, standin.RegistryClientSecret
		c.Budget = 2 * time.Second
		c.Limits = o.limits
		c.Now = func() time.Time { return began.Add(fast * time.Since(began)) }
		c.Sleep = func(ctx context.Context, d time.Duration) error { return sleep(ctx, d/fast) }
	})
	c := &cache{t: t, dir: o.dir, store: store, log: l,
		Server: NewServer(ServerConfig{Store: store, Upstream: u, RegistryURL: registryURL, Log: u.c.Log, WaitLimit: o.wait})}
	parts := doors.Parts{Images: c.WhyNotReady}
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !parts.Serve(w, r) {
			c.ServeHTTP(w, r)
		}
	})
	if o.around != nil {
		h = o.around(h)
	}
	inner := h
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.running.Add(1)
		defer c.running.Done()
		inner.ServeHTTP(w, r)
	})
	c.listener = httptest.NewUnstartedServer(nil)
	c.listener.Listener = smallBuffers{c.listener.Listener}
	c.listener.Config = stream.NewServer(h, stream.ServerOptions{WriteLimit: o.writeLimit, Log: u.c.Log})
	c.listener.Start()
	c.url = c.listener.URL
	t.Cleanup(c.close)
	return c
}

// smallBuffers makes a client that does not read felt after some 100 KiB.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		_ = c.(*net.TCPConn).SetWriteBuffer(32 * 1024)
	}
	return c, err
}

// close stops the cache in the order the daemon does.
func (c *cache) close() {
	c.shut.Do(func() {
		c.Stop()
		_ = c.listener.Config.Close()
		ended := make(chan struct{})
		go func() { c.running.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(patience):
			c.t.Error("a request goes on after the stop")
			return
		}
		c.listener.Close()
		if left, err := os.ReadDir(filepath.Join(c.dir, "tmp")); err != nil || len(left) != 0 {
			c.t.Error("a fill was not ended", left, err)
		}
		for _, hex := range c.store.HeldDigests() {
			if r := c.store.Remove(hex, time.Now().Add(-1000*time.Hour)); r == imagestore.Busy {
				c.t.Error("still pinned:", hex)
			}
		}
	})
}

type reply struct {
	status int
	header http.Header
	body   []byte
	err    error // the answer or its body broke off
}

func (r reply) code() string {
	var body struct {
		Errors []struct{ Code, Message string }
	}
	if json.Unmarshal(r.body, &body) != nil || len(body.Errors) != 1 {
		return "no OCI error: " + string(r.body)
	}
	return body.Errors[0].Code
}

func (c *cache) do(ctx context.Context, method, path string, header http.Header) reply {
	ctx, cancel := context.WithTimeout(ctx, 2*patience)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, nil)
	if err != nil {
		return reply{err: err}
	}
	for name, values := range header {
		req.Header[name] = values
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		return reply{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, b, err}
}

func (c *cache) get(path string) reply {
	return c.do(c.t.Context(), http.MethodGet, path, nil)
}

func (c *cache) head(path string) reply {
	return c.do(c.t.Context(), http.MethodHead, path, nil)
}

// start is get in the background.
func (c *cache) start(path string) <-chan reply {
	got := make(chan reply, 1)
	go func() { got <- c.get(path) }()
	return got
}

func (c *cache) want(r reply, status int, body []byte) {
	c.t.Helper()
	if r.err != nil || r.status != status || (body != nil && !bytes.Equal(r.body, body)) {
		c.t.Fatalf("%d, %d bytes, %v; want %d, %d bytes", r.status, len(r.body), r.err, status, len(body))
	}
}

func (c *cache) wantRefusal(r reply, status int, code, message string) {
	c.t.Helper()
	want := `{"errors":[{"code":"` + code + `","message":"` + message + `"}]}`
	if r.err != nil || r.status != status || string(r.body) != want {
		c.t.Fatalf("%d %s %v; want %d %s", r.status, r.body, r.err, status, want)
	}
}

func (c *cache) holds(digest string) bool {
	_, err := os.Stat(filepath.Join(c.dir, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:")))
	return err == nil
}

func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(patience):
		t.Fatal("waited too long for " + what)
		panic("unreachable")
	}
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("waited too long until " + what)
		}
	}
}

// waiting blocks until n requests wait for a fill that another one leads. Only the
// goroutines' stacks tell.
func waiting(t *testing.T, n int) {
	t.Helper()
	stacks := make([]byte, 4<<20)
	eventually(t, "the others wait", func() bool {
		return strings.Count(string(stacks[:runtime.Stack(stacks, true)]), "imagestore.(*Running).Wait(") == n
	})
}

// gate is an upstream's answer that stops after the first half of b.
type gate struct {
	b       []byte
	reached chan struct{} // closed once half is on its way
	open    chan struct{}
}

func newGate(b []byte) *gate {
	return &gate{b: b, reached: make(chan struct{}), open: make(chan struct{})}
}

func (g *gate) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Length", strconv.Itoa(len(g.b)))
	_, _ = w.Write(g.b[:len(g.b)/2])
	_ = http.NewResponseController(w).Flush()
	close(g.reached)
	select {
	case <-g.open:
		_, _ = w.Write(g.b[len(g.b)/2:])
	case <-r.Context().Done():
	}
}

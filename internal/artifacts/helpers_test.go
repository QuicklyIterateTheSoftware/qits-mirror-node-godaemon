package artifacts

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/doors"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

// patience is what a test waits for something that must happen. A limit under
// test is far shorter, and what must not be cut stays far below the limit.
const patience = 20 * time.Second

const (
	jar      = demo + "/1.2.3/demo-1.2.3.jar"
	metadata = demo + "/maven-metadata.xml"
	lodash   = "/artifacts/npm/npmjs/lodash"
	tarball  = lodash + "/-/lodash-4.17.21.tgz"
	// model is named like a Maven release, on a branch that moves.
	model = "/artifacts/huggingface/hf/ns/model/resolve/main/onnx/1.0/onnx-1.0.json"
)

// platform is qits-artifacts and the token endpoint, on a real server.
type platform struct {
	*httptest.Server
	mu       sync.Mutex
	handlers map[string]http.HandlerFunc // by raw path; 404 without one
	requests []request
	minted   int
	noTokens bool
}

type request struct {
	method, target string
	header         http.Header
}

func newPlatform(t *testing.T) *platform {
	p := &platform{handlers: map[string]http.HandlerFunc{}}
	p.Server = httptest.NewServer(p)
	t.Cleanup(p.shut)
	return p
}

// shut does not wait for handlers.
func (p *platform) shut() {
	_ = p.Listener.Close()
	p.CloseClientConnections()
	go p.Server.Close()
}

func (p *platform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, _, _ := strings.Cut(r.RequestURI, "?")
	p.mu.Lock()
	if path == "/token" {
		p.minted++
		minted, refuse := p.minted, p.noTokens
		p.mu.Unlock()
		if refuse {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"mirror-token-%d","expires_in":3600}`, minted)
		return
	}
	p.requests = append(p.requests, request{r.Method, r.RequestURI, r.Header.Clone()})
	handler := p.handlers[path]
	p.mu.Unlock()
	if handler == nil {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	handler(w, r)
}

func (p *platform) handle(path string, h http.HandlerFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handlers[path] = h
}

func (p *platform) answer(path string, status int, contentType, body string) {
	p.handle(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

// sends answers path with these very bytes and then ends the connection.
func (p *platform) sends(path, text string) {
	p.handle(path, func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			panic(err)
		}
		_, _ = io.WriteString(c, text)
		_ = c.Close()
	})
}

// asked are the requests for path, "" for all.
func (p *platform) asked(path string) []request {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []request
	for _, r := range p.requests {
		if of, _, _ := strings.Cut(r.target, "?"); path == "" || of == path {
			out = append(out, r)
		}
	}
	return out
}

func (p *platform) hits(path string) int { return len(p.asked(path)) }

func (p *platform) withoutTokens(refuse bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.noTokens = refuse
}

func (p *platform) mints() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.minted
}

// mirror is the proxy behind a real server, with the platform behind it.
type mirror struct {
	t *testing.T
	*platform
	proxy   *Proxy
	address string
	log     *lines
	arrived atomic.Int64 // requests
	running atomic.Int64 // of them, those without an end
}

type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// smallBuffers makes a client that stops reading noticeable after a few KiB.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		_ = c.(*net.TCPConn).SetWriteBuffer(16 * 1024)
	}
	return c, err
}

// newMirror is not started. adjust changes the limits.
func newMirror(t *testing.T, adjust ...func(*limits)) *mirror {
	t.Helper()
	m := &mirror{t: t, platform: newPlatform(t), log: &lines{}}
	store := artifactstore.New(filepath.Join(t.TempDir(), "artifacts"), 1000, nil)
	if err := store.Prepare(); err != nil {
		t.Fatal(err)
	}
	client := stream.NewClient(ConnectLimit)
	t.Cleanup(client.CloseIdleConnections)
	proxy, err := New(Config{
		Store: store, Registry: m.URL, GoModulePrefix: prefix, Client: client,
		Tokens: token.New(token.Config{Client: client, URL: m.URL + "/token", ClientID: "node", ClientSecret: "s"}),
		Log:    logging.New(m.log, slog.LevelDebug),
	})
	if err != nil {
		t.Fatal(err)
	}
	proxy.limits.upstream = patience
	proxy.limits.firstRetry = 10 * time.Millisecond
	for _, change := range adjust {
		change(&proxy.limits)
	}
	m.proxy = proxy
	parts := doors.Parts{Artifacts: proxy.NotReady}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := stream.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.arrived.Add(1)
		m.running.Add(1)
		defer m.running.Add(-1)
		if !parts.Serve(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}), stream.ServerOptions{Log: logging.Discard()})
	go func() { _ = server.Serve(smallBuffers{l}) }()
	m.address = l.Addr().String()
	t.Cleanup(func() {
		proxy.Stop()
		_ = server.Close()
		if text := m.log.String(); strings.Contains(text, "mirror-token") || strings.Contains(text, "lease-secret") {
			t.Error("a secret is in the log: " + text)
		}
	})
	return m
}

// answer is what a client got. err is a body that broke off.
type answer struct {
	status int
	header http.Header
	body   string
	err    error
}

// is fails the test unless a is this answer, whole.
func (a answer) is(t *testing.T, status int, body string) {
	t.Helper()
	if a.status != status || a.body != body || a.err != nil {
		t.Fatalf("%d %.300q %v, want %d %.300q", a.status, a.body, a.err, status, body)
	}
}

// lease is a client's side. A http.Client would parse a redirect's target.
var lease = &http.Transport{DisableCompression: true, DisableKeepAlives: true, ResponseHeaderTimeout: 2 * patience}

// open sends a request with headers, given as name, value, …. path is below
// /artifacts/registry unless it says otherwise.
func (m *mirror) open(ctx context.Context, method, path string, headers ...string) (*http.Response, error) {
	if !strings.HasPrefix(path, here) && !strings.HasPrefix(path, "/ready") {
		path = here + path
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+m.address+path, nil)
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return lease.RoundTrip(req)
}

func (m *mirror) send(method, path string, headers ...string) answer {
	resp, err := m.open(context.Background(), method, path, headers...)
	if err != nil {
		return answer{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, resp.Header, string(body), err}
}

func (m *mirror) get(path string, headers ...string) answer {
	return m.send(http.MethodGet, path, headers...)
}

// gets asks n times at once and returns when all of them wait for an answer.
func (m *mirror) gets(n int, path string) <-chan answer {
	m.t.Helper()
	before := m.arrived.Load()
	answers := make(chan answer, n)
	for range n {
		go func() { answers <- m.get(path) }()
	}
	eventually(m.t, "the requests", func() bool { return m.arrived.Load() == before+int64(n) })
	time.Sleep(50 * time.Millisecond) // from the handler's first line to its wait
	return answers
}

// raw sends text on a connection of its own.
func (m *mirror) raw(text string) (net.Conn, *bufio.Reader) {
	m.t.Helper()
	c, err := net.Dial("tcp", m.address)
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { _ = c.Close() })
	_ = c.(*net.TCPConn).SetReadBuffer(16 * 1024)
	_ = c.SetDeadline(time.Now().Add(patience))
	if _, err := io.WriteString(c, text); err != nil {
		m.t.Fatal(err)
	}
	return c, bufio.NewReader(c)
}

// status is the answer's to a request line that no client library would send.
func (m *mirror) status(method, target string) int {
	m.t.Helper()
	_, r := m.raw(method + " " + target + " HTTP/1.1\r\nHost: node\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(r, &http.Request{Method: method})
	if err != nil {
		m.t.Fatal(target, err)
	}
	return resp.StatusCode
}

func (m *mirror) held(path string) bool {
	hit, err := m.proxy.Store.Open(artifactstore.Registry, path)
	if err != nil {
		return false
	}
	_ = hit.Close()
	return true
}

// nothingLeft fails when path is stored or an unfinished file is on the disk.
func (m *mirror) nothingLeft(path string) {
	m.t.Helper()
	if m.held(path) {
		m.t.Error(path + " was stored")
	}
	if names := m.hidden(); names != nil {
		m.t.Error("left on the disk: ", names)
	}
}

func (m *mirror) hidden() []string {
	var names []string
	_ = filepath.WalkDir(m.proxy.Store.Root(), func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasPrefix(entry.Name(), ".") {
			names = append(names, name)
		}
		return nil
	})
	return names
}

func eventually(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !holds(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting: " + what)
		}
	}
}

func within[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(patience):
		t.Fatal("timed out waiting: " + what)
		panic("unreachable")
	}
}

func flush(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }

func packument(origin string) string {
	return `{"versions":{"4.17.21":{"dist":{"tarball":"` + origin + tarball + `","integrity":"sha512-ü"}}}}`
}

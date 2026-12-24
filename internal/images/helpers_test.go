package images

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	patience     = 20 * time.Second
	clientID     = "node-mirror-client"
	clientSecret = "s3cret-of-the-client"
	manifestType = "application/vnd.oci.image.manifest.v1+json"
)

// registry is the platform's registry behind the edge: 401 with a challenge for
// every /v2/ request without the newest token, which /token gives for HTTP Basic.
type registry struct {
	url string

	mu        sync.Mutex
	challenge func(name string) []string // the WWW-Authenticate lines, the usual one when nil
	answers   map[string]http.HandlerFunc
	fail      []int  // the next statuses instead of an answer
	mints     []int  // the next statuses instead of a token
	token     string // the /token answer, with %s for the token
	requests  []string
	asked     []string // the /token queries
	minted    int
}

func newRegistry(t *testing.T) *registry {
	t.Helper()
	g := &registry{answers: map[string]http.HandlerFunc{}, token: `{"token":"%s","expires_in":300}`}
	s := httptest.NewServer(g)
	t.Cleanup(s.Close)
	g.url = s.URL
	return g
}

func next(list *[]int) int {
	if len(*list) == 0 {
		return 0
	}
	first := (*list)[0]
	*list = (*list)[1:]
	return first
}

func (g *registry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.URL.Path == "/token" {
		g.asked = append(g.asked, r.URL.RawQuery)
		if id, secret, _ := r.BasicAuth(); id != clientID || secret != clientSecret {
			w.WriteHeader(401)
			return
		}
		if status := next(&g.mints); status != 0 {
			w.WriteHeader(status)
			return
		}
		g.minted++
		_, _ = io.WriteString(w, strings.Replace(g.token, "%s", g.current(), 1))
		return
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
	name, _, _ = strings.Cut(name, "/blobs/")
	refuse := func() {
		lines := []string{fmt.Sprintf(`Bearer realm="%s/token",service="registry.test",scope="repository:%s:pull"`, g.url, name)}
		if g.challenge != nil {
			lines = g.challenge(name)
		}
		w.Header()["Www-Authenticate"] = lines
		w.WriteHeader(401)
	}
	if g.minted == 0 || r.Header.Get("Authorization") != "Bearer "+g.current() {
		refuse()
		return
	}
	g.requests = append(g.requests, r.Method+" "+r.URL.Path)
	switch status := next(&g.fail); {
	case status == 401:
		refuse()
	case status != 0:
		w.WriteHeader(status)
	case g.answers[r.URL.Path] == nil:
		w.WriteHeader(404)
	default:
		answer := g.answers[r.URL.Path]
		g.mu.Unlock()
		defer g.mu.Lock()
		answer(w, r)
	}
}

func (g *registry) current() string { return "registry-token-" + strconv.Itoa(g.minted) }

func (g *registry) serve(path string, h http.HandlerFunc) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answers[path] = h
}

func (g *registry) serveBytes(path string, b []byte) {
	g.serve(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	})
}

func (g *registry) counts() (requests, mints int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.requests), len(g.asked)
}

func (g *registry) set(change func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change()
}

// logs is what a RegistryUpstream logged. At its end every test holds that no
// secret and no signature is in there.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func clean(t *testing.T, what, text string) {
	t.Helper()
	for _, secret := range []string{clientSecret, "registry-token", "signature",
		base64.StdEncoding.EncodeToString([]byte(clientID + ":" + clientSecret))} {
		if strings.Contains(text, secret) {
			t.Errorf("%s holds %q: %s", what, secret, text)
		}
	}
}

// ticking is a clock that only Sleep moves, or the test.
type ticking struct {
	mu     sync.Mutex
	now    time.Time
	slept  []time.Duration
	before func(time.Duration) // a sleep
}

func newTicking() *ticking { return &ticking{now: time.UnixMilli(1_000_000)} }

func (c *ticking) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *ticking) Sleep(_ context.Context, d time.Duration) error {
	if c.before != nil {
		c.before(d)
	}
	c.advance(d)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slept = append(c.slept, d)
	return nil
}

func (c *ticking) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// upstream is a RegistryUpstream on clock; change may adjust its Config.
func upstream(t *testing.T, clock *ticking, change func(*Config)) (*RegistryUpstream, *logs) {
	t.Helper()
	client := stream.NewClient(5 * time.Second)
	t.Cleanup(client.CloseIdleConnections)
	l := &logs{}
	// Not logging.New: its redacting would hide what must not get there at all.
	c := Config{Client: client, ClientID: clientID, ClientSecret: logging.Secret(clientSecret),
		Log: slog.New(slog.NewTextHandler(l, nil))}
	if clock != nil {
		c.Now, c.Sleep = clock.Now, clock.Sleep
	}
	if change != nil {
		change(&c)
	}
	t.Cleanup(func() { clean(t, "the log", l.String()) })
	return NewRegistryUpstream(c), l
}

func send(t *testing.T, u *RegistryUpstream, url string) (*http.Response, error) {
	t.Helper()
	resp, err := u.Send(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		clean(t, "the error", err.Error())
		if resp != nil {
			t.Fatal("an answer and an error")
		}
		return nil, err
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, nil
}

func wantStatus(t *testing.T, u *RegistryUpstream, url string, status int) *http.Response {
	t.Helper()
	resp, err := send(t, u, url)
	if err != nil || resp.StatusCode != status {
		t.Fatalf("%v %v, want %d", resp, err, status)
	}
	return resp
}

// closedPort is a loopback address nobody listens on, as long as nobody takes it.
func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func content(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func hexOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

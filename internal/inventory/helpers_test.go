package inventory

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json/v2"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const (
	jar     = "/artifacts/maven/maven/eu/x/lib/1.0/lib-1.0.jar"
	pom     = "/artifacts/maven/maven/eu/x/lib/1.0/lib-1.0.pom"
	goneJar = "/artifacts/maven/maven/eu/x/lib/0.9/lib-0.9.jar"
	tgz     = "/artifacts/npm/npm/@qits/x/-/x-1.0.0.tgz"
	goneTgz = "/artifacts/npm/npm/@qits/x/-/x-0.9.0.tgz"

	// patience is what a test waits for something that must happen.
	patience = 20 * time.Second
)

// old is well before any run.
var old = time.UnixMilli(1_000_000)

// world is qits-artifacts with the token endpoint, and a node's two caches.
type world struct {
	t         *testing.T
	server    *httptest.Server
	client    *http.Client
	log       *lines
	artifacts *artifactstore.Store
	imagesDir string

	mu     sync.Mutex
	lists  map[string]http.HandlerFunc // by path; 404 without one
	asked  []string                    // path, query and Authorization
	minted int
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

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, log: &lines{}, lists: map[string]http.HandlerFunc{}, imagesDir: filepath.Join(t.TempDir(), "images")}
	w.server = httptest.NewServer(w)
	t.Cleanup(w.server.Close)
	w.client = stream.NewClient(stream.ConnectLimit)
	t.Cleanup(w.client.CloseIdleConnections)
	w.artifacts = artifactstore.New(filepath.Join(t.TempDir(), "artifacts"), 1<<62, nil)
	if err := w.artifacts.Prepare(); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	if r.URL.Path == "/token" {
		w.minted++
		n := w.minted
		w.mu.Unlock()
		_, _ = fmt.Fprintf(rw, `{"access_token":"token-%d","expires_in":3600}`, n)
		return
	}
	w.asked = append(w.asked, r.RequestURI+" "+r.Header.Get("Authorization"))
	list := w.lists[r.URL.Path]
	w.mu.Unlock()
	rw.Header().Set("Content-Type", "application/json")
	if list == nil {
		rw.WriteHeader(404)
		return
	}
	list(rw, r)
}

func (w *world) handle(k kind, h http.HandlerFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lists[k.path] = h
}

// answers gives one answer after the other, and the last one from then on.
func (w *world) answers(k kind, status int, bodies ...string) {
	var mu sync.Mutex
	w.handle(k, func(rw http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		body := bodies[0]
		if len(bodies) > 1 {
			bodies = bodies[1:]
		}
		mu.Unlock()
		rw.WriteHeader(status)
		_, _ = io.WriteString(rw, body)
	})
}

// serve answers entries in order, size on a page, as qits-artifacts does.
func (w *world) serve(k kind, size int, entries ...string) {
	sorted := slices.Sorted(slices.Values(entries))
	w.handle(k, func(rw http.ResponseWriter, r *http.Request) {
		from := 0
		if after := r.URL.Query().Get("after"); after != "" {
			from = slices.Index(sorted, after) + 1
		}
		to := min(from+size, len(sorted))
		var next *string
		if to < len(sorted) {
			next = &sorted[to-1]
		}
		_, _ = io.WriteString(rw, page(k.field, next, sorted[from:to]...))
	})
}

func page(field string, next *string, entries ...string) string {
	body, err := json.Marshal(map[string]any{field: slices.Concat([]string{}, entries), "next": next})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func (w *world) files(paths ...string)        { w.serve(files, 2, paths...) }
func (w *world) digests(hexDigests ...string) { w.serve(digests, 2, hexDigests...) }

func (w *world) requests(k kind) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, a := range w.asked {
		if strings.HasPrefix(a, k.path) {
			out = append(out, a)
		}
	}
	return out
}

func (w *world) sync(artifacts bool, images *imagestore.Store, interval time.Duration) *Sync {
	c := Config{
		Images: images, Registry: w.server.URL, Interval: interval, Client: w.client,
		Tokens: token.New(token.Config{Client: w.client, URL: w.server.URL + "/token", ClientID: "id", ClientSecret: "s"}),
		Log:    logging.New(w.log, slog.LevelDebug),
	}
	if artifacts {
		c.Artifacts = w.artifacts
	}
	s := New(c)
	w.t.Cleanup(s.Stop)
	return s
}

func (w *world) syncRegistry() outcome { return w.sync(true, nil, time.Hour).registry() }

func (w *world) syncImages(images *imagestore.Store) outcome {
	return w.sync(false, images, time.Hour).images()
}

// cached puts a registry file in place, with that mtime, and answers its name.
func (w *world) cached(path string, mtime time.Time) string {
	w.t.Helper()
	return w.put(artifactstore.Registry, path, mtime)
}

func (w *world) put(part artifactstore.Part, path string, mtime time.Time) string {
	w.t.Helper()
	d, err := w.artifacts.Create(part, path)
	if err != nil {
		w.t.Fatal(err)
	}
	_, _ = io.WriteString(d, "bytes of "+path)
	if err := d.Commit("application/octet-stream"); err != nil {
		w.t.Fatal(err)
	}
	name := filepath.Join(w.artifacts.Root(), string(part)) + path
	w.setTime(name, mtime)
	return name
}

func (w *world) setTime(name string, mtime time.Time) {
	w.t.Helper()
	if err := os.Chtimes(name, mtime, mtime); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) typeOf(path string) string {
	return filepath.Join(w.artifacts.Root(), ".content-types", "registry") + path
}

func hexOf(c string) string { return strings.Repeat(c, 64) }

func (w *world) blob(hex string) string { return filepath.Join(w.imagesDir, "blobs", "sha256", hex) }

// held writes a digest before the store is opened.
func (w *world) held(hex string, mtime time.Time, manifest bool) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(w.blob(hex)), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(w.blob(hex), []byte("bytes of "+hex), 0o600); err != nil {
		w.t.Fatal(err)
	}
	if manifest {
		if err := os.WriteFile(w.blob(hex)+".type", []byte("application/vnd.oci.image.manifest.v1+json"), 0o644); err != nil {
			w.t.Fatal(err)
		}
	}
	w.setTime(w.blob(hex), mtime)
}

func (w *world) openImages() *imagestore.Store {
	w.t.Helper()
	s, err := imagestore.Open(w.imagesDir, 1<<40, logging.Discard())
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func there(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}

func (w *world) stays(names ...string) {
	w.t.Helper()
	for _, name := range names {
		if !there(name) {
			w.t.Error("deleted:", name)
		}
	}
}

func (w *world) goes(names ...string) {
	w.t.Helper()
	for _, name := range names {
		if there(name) {
			w.t.Error("kept:", name)
		}
	}
}

// want compares the counts of a run whose list was whole.
func (w *world) want(o outcome, kept, deleted, young, busy int) {
	w.t.Helper()
	if o.reason != nil || o.kept != kept || o.deleted != deleted || o.young != young || o.busy != busy {
		w.t.Errorf("%s; want %d kept, %d deleted, %d young, %d busy", o.summary(), kept, deleted, young, busy)
	}
}

// refuses expects a run that deleted nothing, and each part in its reason.
func (w *world) refuses(o outcome, parts ...string) {
	w.t.Helper()
	if o.reason == nil {
		w.t.Fatal("the list was believed: " + o.summary())
	}
	for _, part := range parts {
		if !strings.Contains(o.reason.Error(), part) {
			w.t.Errorf("%q is not in %q", part, o.reason)
		}
	}
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never:", what)
		}
	}
}

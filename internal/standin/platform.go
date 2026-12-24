package standin

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

// Platform is everything the mirror dials, on one port: the token endpoint, the
// projects' and the githost's listing of one project, the event stream, and a
// githost that is a directory of bare repositories behind the real
// "git http-backend". Every door but the token endpoint wants the newest token.
type Platform struct {
	ProjectID, Slug string
	Origin          string
	// Upstream is the directory of the bare repositories, <projectId>/<name>.git.
	Upstream string
	Client   *http.Client

	t      testing.TB
	home   string
	git    string
	frames chan string

	mu           sync.Mutex
	repositories map[string]string // id to name
	minted       int
	streamOpen   bool
	generation   chan struct{} // closed to end every open stream
	connects     int
	mints        []string // the forms of the token requests
	requests     []string // to the githost's repositories: "<method> <path> <Authorization>"
	intercept    func(w http.ResponseWriter, r *http.Request) bool
}

// NewPlatform serves until the test ends. The stream answers 503 until OpenStream.
func NewPlatform(t testing.TB) *Platform {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	p := &Platform{ProjectID: "0b6cbfde-9945-4d78-b980-1dac2e1e1a7a", Slug: "demo", Upstream: t.TempDir(),
		Client: stream.NewClient(stream.ConnectLimit), t: t, home: t.TempDir(), git: git,
		frames: make(chan string, 1000), repositories: map[string]string{}, generation: make(chan struct{})}
	server := httptest.NewUnstartedServer(p)
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	server.Start()
	p.Origin = server.URL
	t.Cleanup(func() {
		p.DropStreams()
		server.CloseClientConnections()
		server.Close()
		p.Client.CloseIdleConnections()
	})
	return p
}

// GithostURL is the setting of that name.
func (p *Platform) GithostURL() string { return p.Origin + "/git" }

// Tokens asks this platform for tokens.
func (p *Platform) Tokens() *token.Source {
	return token.New(token.Config{Client: p.Client, URL: p.Origin + "/idp/token", ClientID: "node-mirror-client", ClientSecret: "s3cret", Audience: "qits-platform"})
}

// Bare is where the githost has the repository of that name.
func (p *Platform) Bare(name string) string {
	return filepath.Join(p.Upstream, p.ProjectID, name+".git")
}

// Seed makes a repository with one commit on main, whose id it answers.
func (p *Platform) Seed(name string) string {
	p.t.Helper()
	return Commit(p.t, Bare(p.t, p.Bare(name)), "refs/heads/main", "first commit of "+name)
}

// List has the listing name the repository; "" as the name takes it out.
func (p *Platform) List(id, name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.repositories[id] = name; name == "" {
		delete(p.repositories, id)
	}
}

// RevokeTokens has every token refused that was minted so far.
func (p *Platform) RevokeTokens() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.minted++
}

// Token is the one that is accepted now.
func (p *Platform) Token() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprintf("minted-token-%d", p.minted)
}

// Intercept has f see every request to the githost's repositories first, after
// its token was checked; it answers whether it has answered. nil ends that.
func (p *Platform) Intercept(f func(http.ResponseWriter, *http.Request) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.intercept = f
}

// Requests are those to the githost's repositories so far.
func (p *Platform) Requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

// TokenRequests are the forms that were sent for a token.
func (p *Platform) TokenRequests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.mints)
}

// OpenStream has the event stream answer 200 from now on.
func (p *Platform) OpenStream() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streamOpen = true
}

// DropStreams ends every open stream.
func (p *Platform) DropStreams() {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.generation)
	p.generation = make(chan struct{})
}

// Connects is how often the stream was opened.
func (p *Platform) Connects() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connects
}

// Send puts a frame on the stream.
func (p *Platform) Send(frame string) { p.frames <- frame }

// Frame is an event as the platform sends it: its payload is JSON in a string.
func Frame(name string, payload map[string]string) string {
	if payload == nil {
		payload = map[string]string{}
	}
	inner, _ := json.Marshal(payload)
	outer, _ := json.Marshal(map[string]string{"name": name, "payload": string(inner)})
	return string(outer)
}

func (p *Platform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/idp/token" {
		form, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.mints = append(p.mints, string(form))
		p.minted++
		p.mu.Unlock()
		answer(w, map[string]any{"access_token": p.Token(), "expires_in": 3600})
		return
	}
	if strings.HasPrefix(path, "/git/") {
		p.mu.Lock()
		p.requests = append(p.requests, r.Method+" "+path+" "+r.Header.Get("Authorization"))
		p.mu.Unlock()
	}
	if r.Header.Get("Authorization") != "Bearer "+p.Token() {
		http.Error(w, "you sent "+r.Header.Get("Authorization"), http.StatusUnauthorized)
		return
	}
	switch {
	case path == "/projects/api/projects":
		answer(w, entries("project", map[string]string{"id": p.ProjectID, "slug": p.Slug}))
	case path == "/githost/api/projects/"+p.Slug+"/repositories", path == "/githost/api/projects/"+p.ProjectID+"/repositories":
		p.mu.Lock()
		var rows []map[string]string
		for id, name := range p.repositories {
			rows = append(rows, map[string]string{"id": id, "name": name, "projectSlug": p.Slug})
		}
		p.mu.Unlock()
		answer(w, entries("repository", rows...))
	case path == "/events/api/stream":
		p.stream(w, r)
	case strings.HasPrefix(path, "/git/"):
		p.mu.Lock()
		intercept := p.intercept
		p.mu.Unlock()
		if intercept == nil || !intercept(w, r) {
			p.githost(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func answer(w http.ResponseWriter, body any) { _ = json.NewEncoder(w).Encode(body) }

func entries(field string, rows ...map[string]string) map[string]any {
	all := []map[string]any{}
	for _, row := range rows {
		all = append(all, map[string]any{field: row})
	}
	return map[string]any{"entries": all}
}

func (p *Platform) stream(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	open, generation := p.streamOpen, p.generation
	if open {
		p.connects++
	}
	p.mu.Unlock()
	if !open {
		http.Error(w, "not yet", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := ":open\n\n"
	for {
		_, _ = w.Write([]byte(chunk))
		_ = http.NewResponseController(w).Flush()
		select {
		case frame := <-p.frames:
			chunk = "data:" + frame + "\n\n"
		case <-time.After(200 * time.Millisecond):
			chunk = ":keepalive\n\n"
		case <-generation:
			return
		case <-r.Context().Done():
			return
		}
	}
}

// githost is git http-backend. net/http/cgi will do here: it refuses only chunked
// requests, which a fetch from a small repository does not send.
func (p *Platform) githost(w http.ResponseWriter, r *http.Request) {
	(&cgi.Handler{
		Path: p.git, Args: []string{"http-backend"}, Root: "/git", Dir: p.Upstream,
		Env: append(GitEnv(p.home), "GIT_PROJECT_ROOT="+p.Upstream, "GIT_HTTP_EXPORT_ALL=1",
			"GIT_PROTOCOL="+r.Header.Get("Git-Protocol")),
		Logger: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError), Stderr: io.Discard,
	}).ServeHTTP(w, r)
}

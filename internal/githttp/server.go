// Package githttp serves the bare mirrors to git clients, read-only, through
// "git http-backend". Java: GitHttpServer without the doors and the artifacts.
//
// Two requests are answered. Everything else is 403, decided before the
// repository is looked up, so a push is refused alike whether or not the mirror
// holds the repository:
//
//	GET  /git/<project>/<name>/info/refs?service=git-upload-pack
//	POST /git/<project>/<name>/git-upload-pack
//
// <project> is the project's id or slug, <name> is with or without ".git". A
// repository that is not held is 404, never asked of the githost.
//
// # When an answer is whole
//
// git streams, so most answers have begun when something goes wrong. The end of
// git's output alone proves nothing: a git that was killed ends it too, and one
// whose mirror was removed meanwhile lists the refs that were left, and exits 0.
// An answer ends cleanly only when the whole request was handed over, git exited
// with 0, and the mirror is still the one it began with. Otherwise it is a 500
// while nothing was sent, and a reset after that.
//
// # Wiring
//
//	s, err := githttp.New(githttp.Config{DataDir: ..., Servable: node.Servable, Git: runner, Log: log})
//	stream.NewServer(...)   // s is the handler of /git/
//	...
//	s.Stop(limit)           // before the listener is closed and the process exits
package githttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	// MaxExchanges is how many gits run at once. Further requests wait.
	MaxExchanges = 8
	// PatienceLimit is how long a client may send nothing of its request, and git
	// nothing of its answer. What a client may take to read is stream.WriteLimit.
	PatienceLimit = 10 * time.Minute

	uploadPack = "git-upload-pack"
)

// gitPath is /git/<project>/<name>/<rest>.
var gitPath = regexp.MustCompile(`^/git/([^/]+)/([^/]+)/(.+)$`)

var errStopping = errors.New("the mirror is stopping")

// Config is what a Server needs.
type Config struct {
	DataDir string
	// Servable is gitsync.Node.Servable: the mirror's directory below DataDir.
	Servable func(project, name string) (string, bool)
	Git      *gitstore.Runner
	Log      *slog.Logger

	Patience time.Duration // PatienceLimit when zero
}

// Server is the http.Handler of /git/, for a stream.NewServer server.
type Server struct {
	c     Config
	slots chan struct{}
	ctx   context.Context // ends at Stop
	stop  context.CancelFunc

	mu      sync.Mutex // orders running.Add before running.Wait
	running sync.WaitGroup
}

// New starts nothing.
func New(c Config) (*Server, error) {
	dir, err := filepath.Abs(c.DataDir)
	if err != nil {
		return nil, err
	}
	c.DataDir = dir
	if c.Patience == 0 {
		c.Patience = PatienceLimit
	}
	s := &Server{c: c, slots: make(chan struct{}, MaxExchanges)}
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s, nil
}

// Stop ends every git and waits for them, for at most limit; it answers whether
// all have ended. Clients whose answer has begun are reset, those that wait and
// those that come later are answered 503. net/http may still have to send that when
// Stop returns, so let the listener finish its answers before it is closed.
func (s *Server) Stop(limit time.Duration) bool {
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
	ended := make(chan struct{})
	go func() {
		s.running.Wait()
		close(ended)
	}()
	select {
	case <-ended:
		return true
	case <-time.After(limit):
		return false
	}
}

func (s *Server) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	s.running.Add(1)
	return true
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Body != http.NoBody {
		// net/http reads what is left of a body that a refusal did not look at.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.c.Patience))
	}
	target := stream.RawTarget(r)
	parts := gitPath.FindStringSubmatch(target.Path)
	if parts == nil {
		stream.Plain(w, r, http.StatusForbidden,
			"this mirror serves /git/, /artifacts/, /npm/npmjs/, /ready and /live, and nothing else\n")
		return
	}
	project, name, rest := parts[1], strings.TrimSuffix(parts[2], ".git"), parts[3]
	advertisement := r.Method == http.MethodGet && rest == "info/refs" && asksUploadPack(target.Query)
	if !advertisement && (r.Method != http.MethodPost || rest != uploadPack) {
		stream.Plain(w, r, http.StatusForbidden, "this mirror is read-only: only git-upload-pack is served\n")
		return
	}
	if !platform.IsSegment(project) || !platform.IsSegment(name) {
		stream.Plain(w, r, http.StatusNotFound, "no such repository\n")
		return
	}
	mirror, held := s.c.Servable(project, name)
	if !held {
		s.notHeld(w, r, project, name)
		return
	}
	s.serve(w, r, &exchange{s: s, w: w, r: r, project: project, name: name, mirror: mirror, rest: rest})
}

func (s *Server) notHeld(w http.ResponseWriter, r *http.Request, project, name string) {
	stream.Plain(w, r, http.StatusNotFound, "this mirror does not hold "+project+"/"+name+"\n")
}

// asksUploadPack wants every "service" to be git-upload-pack: git goes by the last
// one, Java looked at the first.
func asksUploadPack(query string) bool {
	values, err := url.ParseQuery(query)
	if err != nil || len(values["service"]) == 0 {
		return false
	}
	for _, service := range values["service"] {
		if service != uploadPack {
			return false
		}
	}
	return true
}

// serve waits for a slot, runs the exchange and ends the answer.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, e *exchange) {
	stopping := func() { fail(w, r, http.StatusServiceUnavailable, errStopping.Error()+"\n") }
	if !s.begin() {
		stopping()
		return
	}
	defer s.running.Done()
	started := time.Now()
	select {
	case s.slots <- struct{}{}:
	case <-s.ctx.Done():
		stopping()
		return
	case <-r.Context().Done():
		stream.Abort()
	}
	err := func() error {
		defer func() { <-s.slots }()
		return e.run()
	}()
	what := r.Method + " " + e.pathInfo()
	var late *overdue
	var left *clientError
	switch {
	case err == nil:
		level := slog.LevelDebug
		if r.Method == http.MethodPost {
			level, what = slog.LevelInfo, e.pathInfo()
		}
		s.c.Log.Log(context.Background(), level, fmt.Sprintf("served %s in %d ms", what, time.Since(started).Milliseconds()))
	case errors.Is(err, errStopping):
		stopping()
	case errors.As(err, &late):
		s.c.Log.Warn(fmt.Sprintf("%s ended early: %s", what, err))
		stream.Abort()
	case errors.Is(err, context.Canceled), errors.As(err, &left):
		stream.Abort()
	case errors.Is(err, errGone):
		s.notHeld(w, r, e.project, e.name)
	default:
		s.c.Log.Warn(fmt.Sprintf("%s ended early: %s", what, err))
		text := "git http-backend failed\n"
		if errors.Is(err, errNotStarted) {
			text = "the mirror could not run git\n"
		}
		fail(w, r, http.StatusInternalServerError, text)
	}
}

// fail is stream.Fail for an exchange that was cut: net/http may have taken that
// for a client that left, and would end the connection's next request at once.
func fail(w http.ResponseWriter, r *http.Request, status int, text string) {
	if !stream.Rewind(w) {
		stream.Abort()
	}
	w.Header().Set("Connection", "close")
	stream.Plain(w, r, status, text)
}

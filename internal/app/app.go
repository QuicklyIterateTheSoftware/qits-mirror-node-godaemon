// Package app wires the mirror: its directories, its two listeners and what
// answers on them. Java: Main.run and the dispatch of GitHttpServer.
//
// The git, artifacts and images parts are not ported yet. A part that is on
// answers 503 for its paths and is never ready, so the runner routes nothing to
// it. unbuilt is where each of them goes in.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/doors"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// part is one of the mirror's three; nil where it is off.
type part struct {
	handler http.Handler
	ready   doors.Readiness
}

func (p *part) readiness() doors.Readiness {
	if p == nil {
		return nil
	}
	return p.ready
}

func unbuilt(on bool, name string) *part {
	if !on {
		return nil
	}
	why := "the " + name + " part is not built into this version of the mirror"
	return &part{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stream.Plain(w, r, http.StatusServiceUnavailable, why+"\n")
		}),
		ready: func() string { return why },
	}
}

// App is a mirror that is about to run.
type App struct {
	settings  settings.Settings
	log       *slog.Logger
	listeners []*listener
}

type listener struct {
	server *http.Server
	socket net.Listener
}

// New makes the directories of the parts that are on. Its error is a sentence
// for a start that must not be tried again unchanged (exit 2).
func New(s settings.Settings, log *slog.Logger) (*App, error) {
	if s.Git {
		if err := os.MkdirAll(s.DataDir, 0o777); err != nil {
			return nil, fmt.Errorf("the data directory %s cannot be created (%w)", s.DataDir, err)
		}
	}
	if s.Images {
		if err := os.MkdirAll(s.ImagesDir, 0o777); err != nil {
			return nil, fmt.Errorf("the images directory %s cannot be opened (%w)", s.ImagesDir, err)
		}
	}
	log.Info(fmt.Sprintf("%s %s starting: %s", buildinfo.Name, buildinfo.Version, s))
	if s.Artifacts {
		if err := os.MkdirAll(s.ArtifactsDir, 0o777); err != nil {
			return nil, fmt.Errorf("the artifacts directory %s cannot be created (%w)", s.ArtifactsDir, err)
		}
	}
	return &App{settings: s, log: log}, nil
}

// Listen binds the listeners, git's and artifacts' first. Its error is a
// sentence for a port that cannot be bound (exit 1); nothing is bound then.
func (a *App) Listen() error {
	s := a.settings
	git, artifacts, images := unbuilt(s.Git, "git"), unbuilt(s.Artifacts, "artifacts"), unbuilt(s.Images, "images")
	parts := doors.Parts{Git: git.readiness(), Artifacts: artifacts.readiness(), Images: images.readiness()}
	hasMain := s.Git || s.Artifacts
	if hasMain {
		if err := a.bind(s.BindAddress, s.Port, mainHandler(parts, git, artifacts)); err != nil {
			return err
		}
		serving := ""
		if s.Git {
			serving += " git-upload-pack"
		}
		if s.Artifacts {
			serving += " artifacts"
		}
		a.log.Info(fmt.Sprintf("serving%s on %s:%d; /ready answers 503 until every part that is on is ready",
			serving, s.BindAddress, s.Port))
	}
	if s.Images {
		handler := images.handler
		if !hasMain {
			handler = withDoors(parts, handler)
		}
		if err := a.bind(s.ImagesBindAddress, s.ImagesPort, handler); err != nil {
			a.Close()
			return err
		}
		a.log.Info(fmt.Sprintf("serving the image cache on %s:%d in front of %s",
			s.ImagesBindAddress, s.ImagesPort, s.RegistryURL))
	}
	return nil
}

func (a *App) bind(address string, port int, h http.Handler) error {
	socket, err := net.Listen("tcp", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("cannot listen on %s:%d (%w)", address, port, err)
	}
	a.listeners = append(a.listeners, &listener{stream.NewServer(h, stream.ServerOptions{Log: a.log}), socket})
	return nil
}

// Addresses are the bound addresses, the main listener's first.
func (a *App) Addresses() []string {
	var out []string
	for _, l := range a.listeners {
		out = append(out, l.socket.Addr().String())
	}
	return out
}

// Run serves until ctx ends, which is an orderly stop (nil), or until a listener
// fails. Requests that are running are cut either way.
func (a *App) Run(ctx context.Context) error {
	ended := make(chan error, len(a.listeners))
	for _, l := range a.listeners {
		go func() { ended <- l.server.Serve(l.socket) }()
	}
	running := len(a.listeners)
	var failed error
	select {
	case <-ctx.Done():
	case failed = <-ended:
		running--
	}
	a.Close()
	for range running {
		<-ended
	}
	if failed != nil && !errors.Is(failed, http.ErrServerClosed) {
		return fmt.Errorf("a listener failed (%w)", failed)
	}
	return nil
}

// Close closes the listeners and every connection.
func (a *App) Close() {
	for _, l := range a.listeners {
		_ = l.server.Close()
		_ = l.socket.Close() // the server knows its socket only once it serves
	}
}

func withDoors(parts doors.Parts, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !parts.Serve(w, r) {
			next.ServeHTTP(w, r)
		}
	})
}

// mainHandler is the listener that git and artifacts share.
func mainHandler(parts doors.Parts, git, artifacts *part) http.Handler {
	return withDoors(parts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := stream.RawTarget(r).Path
		switch {
		case path == "/artifacts" || strings.HasPrefix(path, "/artifacts/"):
			if artifacts == nil {
				stream.Plain(w, r, http.StatusNotFound, "the artifacts part of this mirror is off\n")
				return
			}
			artifacts.handler.ServeHTTP(w, r)
		case strings.HasPrefix(path, "/git/"):
			if git == nil {
				stream.Plain(w, r, http.StatusNotFound, "the git part of this mirror is off\n")
				return
			}
			git.handler.ServeHTTP(w, r)
		default:
			stream.Plain(w, r, http.StatusForbidden,
				"this mirror serves /git/, /artifacts/, /npm/npmjs/, /ready and /live, and nothing else\n")
		}
	}))
}

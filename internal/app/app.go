// Package app wires the mirror: which parts exist, what answers on the two
// listeners, and the order in which everything starts and stops. Java: Main.run
// and the dispatch of GitHttpServer.
//
// # Start
//
// New makes the directories and opens the stores. It starts nothing and asks for
// nothing, so whatever fails in it leaves nothing behind. Listen binds the
// listeners, all or none. Run serves, and only then starts what runs by itself:
// the first token and the housekeeping of the artifacts, the inventory sync, the
// git sync, the event stream, the watch over the name servers. So /live answers
// while the parts are getting ready.
//
// # Stop
//
// Run stops on a signal, when a listener fails, and when no name server has answered
// for minutes (names.Watch). The stop is the same each time.
//
// Docker kills the container 10 s after its SIGTERM. The parts stop side by side,
// each within a limit of its own, however git, the disk, the platform and the
// clients behave:
//
//   - images: fills end, and the image listener is closed at once;
//   - inventory: up to 2 s;
//   - artifacts: up to 2 s, then it has told whoever waited that it is stopping;
//   - git over HTTP: up to gitLimit, for a git that must be killed;
//   - git sync: the event stream first, up to streamLimit, because it is what asks
//     for syncs; then the syncs, up to gitLimit;
//   - the watch over the name servers: at once, also in the middle of a check, and up
//     to watchLimit.
//
// The main listener is closed last, so that the requests that wait are told that the
// mirror is stopping. That a part has stopped only means that their answers are on
// the way: the listener takes nothing new, and gives them up to answerLimit. An
// answer to a slow client is cut then. The whole takes stopLimit at most.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifacts"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/doors"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/events"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/githttp"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitsync"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/images"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/inventory"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/names"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const (
	// streamLimit is for the event stream, which ends as soon as it is told to.
	streamLimit = 1 * time.Second
	// watchLimit is for the watch over the name servers, which ends as soon.
	watchLimit = 1 * time.Second
	// gitLimit is for git children: 2 s after their SIGTERM they are killed.
	gitLimit = 5 * time.Second
	// answerLimit is for the main listener's last answers once the parts have stopped.
	answerLimit = 2 * time.Second
	// stopLimit is for all of it. What is left of it bounds answerLimit; whoever
	// waited for a part has his answer by then, because only the git sync, for which
	// no client waits, can take that long.
	stopLimit = streamLimit + gitLimit
)

// App is a mirror that is about to run. The parts are nil where they are off.
type App struct {
	settings settings.Settings
	log      *slog.Logger

	git       *gitPart
	artifacts *artifacts.Proxy
	images    *images.Server
	inventory *inventory.Sync // nil with git alone

	watch   names.Watch
	unwatch context.CancelFunc
	watched chan error // the watch's error, if it has one; closed when it has ended

	main, image *listener
}

// gitPart is the git sync and its HTTP side.
type gitPart struct {
	node     *gitsync.Node
	http     *githttp.Server
	follower *events.Follower

	unfollow context.CancelFunc
	followed chan struct{} // closed when the follower has ended
}

type listener struct {
	server *http.Server
	socket net.Listener
}

// New makes the directories and opens the stores of the parts that are on, and
// starts nothing. Its error is a sentence for a start that must not be tried
// again unchanged (exit 2).
func New(s settings.Settings, watch names.Watch, log *slog.Logger) (*App, error) {
	if s.Git {
		if err := os.MkdirAll(s.DataDir, 0o777); err != nil {
			return nil, fmt.Errorf("the data directory %s cannot be created (%w)", s.DataDir, err)
		}
	}
	// Two stores of one type each, not interfaces: the inventory sync knows a part
	// that is off by its nil.
	var imageStore *imagestore.Store
	var artifactStore *artifactstore.Store
	if s.Images {
		var err error
		if imageStore, err = imagestore.Open(s.ImagesDir, s.ImagesMaxBytes, log); err != nil {
			return nil, fmt.Errorf("the images directory %s cannot be opened (%w)", s.ImagesDir, err)
		}
	}
	log.Info(fmt.Sprintf("%s %s starting: %s", buildinfo.Name, buildinfo.Version, s))
	if s.Artifacts {
		artifactStore = artifactstore.New(s.ArtifactsDir, s.ArtifactsMirrorMaxBytes, nil)
		if err := artifactStore.Prepare(); err != nil {
			return nil, fmt.Errorf("the artifacts directory %s cannot be created (%w)", s.ArtifactsDir, err)
		}
	}

	client := stream.NewClient(stream.ConnectLimit)
	tokens := token.New(token.Config{Client: client, URL: s.TokenURL, ClientID: s.ClientID,
		ClientSecret: s.ClientSecret, Audience: s.Audience})
	a := &App{settings: s, watch: watch, log: log}
	var err error
	if s.Git {
		if a.git, err = newGitPart(s, client, tokens, log); err != nil {
			return nil, err
		}
	}
	if s.Artifacts {
		if a.artifacts, err = artifacts.New(artifacts.Config{Store: artifactStore, Registry: s.RegistryURL,
			GoModulePrefix: s.GoModulePrefix, Client: stream.NewClient(artifacts.ConnectLimit), Tokens: tokens, Log: log}); err != nil {
			return nil, err
		}
	}
	if s.Images {
		a.images = images.NewServer(images.ServerConfig{Store: imageStore, RegistryURL: s.RegistryURL, Log: log,
			Upstream: images.NewRegistryUpstream(images.Config{Client: client, ClientID: s.ClientID,
				ClientSecret: s.ClientSecret, Log: log})})
	}
	if s.Artifacts || s.Images {
		a.inventory = inventory.New(inventory.Config{Artifacts: artifactStore, Images: imageStore,
			Registry: s.RegistryURL, Interval: s.InventoryInterval, Client: client, Tokens: tokens, Log: log})
	}
	return a, nil
}

func newGitPart(s settings.Settings, client *http.Client, tokens *token.Source, log *slog.Logger) (*gitPart, error) {
	git := gitstore.NewRunner("git", gitstore.Environment(os.LookupEnv), gitstore.Timeout)
	store := gitstore.New(gitstore.Config{DataDir: s.DataDir, GithostURL: s.GithostURL, Git: git, Tokens: tokens, Log: log})
	directory := platform.NewDirectory(platform.Config{Client: client, ProjectsURL: s.ProjectsURL,
		GithostURL: s.GithostAPIURL(), Tokens: tokens, Log: log})
	node := gitsync.NewNode(gitsync.Config{List: directory.List, Store: store, Parallelism: s.SyncParallelism, Log: log})
	server, err := githttp.New(githttp.Config{DataDir: s.DataDir, Servable: node.Servable, Git: git, Log: log})
	if err != nil {
		return nil, fmt.Errorf("the data directory %s cannot be used (%w)", s.DataDir, err)
	}
	follower := events.NewFollower(events.Config{Client: client, EventsURL: s.EventsURL, Tokens: tokens, Listener: node, Log: log})
	return &gitPart{node: node, http: server, follower: follower}, nil
}

func (g *gitPart) start() {
	g.node.Start()
	var ctx context.Context
	ctx, g.unfollow = context.WithCancel(context.Background())
	g.followed = make(chan struct{})
	go func() {
		defer close(g.followed)
		g.follower.Run(ctx)
	}()
}

// stop ends the stream and then the syncs. It is false when something still runs.
func (g *gitPart) stop() bool {
	g.unfollow()
	ended := true
	select {
	case <-g.followed:
	case <-time.After(streamLimit):
		ended = false
	}
	return g.node.Stop(gitLimit) && ended
}

// Listen binds the listeners, git's and artifacts' first. Its error is a
// sentence for a port that cannot be bound (exit 1); nothing is bound then.
func (a *App) Listen() error {
	s := a.settings
	var parts doors.Parts
	var git, proxy http.Handler // nil for a part that is off
	if a.git != nil {
		parts.Git, git = a.git.node.NotReadyBecause, a.git.http
	}
	if a.artifacts != nil {
		parts.Artifacts, proxy = a.artifacts.NotReady, a.artifacts
	}
	if a.images != nil {
		parts.Images = a.images.WhyNotReady
	}
	var err error
	if git != nil || proxy != nil {
		if a.main, err = a.bind(s.BindAddress, s.Port, mainHandler(parts, git, proxy)); err != nil {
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
	if a.images != nil {
		var handler http.Handler = a.images
		if a.main == nil {
			handler = withDoors(parts, handler)
		}
		if a.image, err = a.bind(s.ImagesBindAddress, s.ImagesPort, handler); err != nil {
			a.main.close()
			return err
		}
		a.log.Info(fmt.Sprintf("serving the image cache on %s:%d in front of %s",
			s.ImagesBindAddress, s.ImagesPort, s.RegistryURL))
	}
	return nil
}

func (a *App) bind(address string, port int, h http.Handler) (*listener, error) {
	socket, err := net.Listen("tcp", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("cannot listen on %s:%d (%w)", address, port, err)
	}
	return &listener{stream.NewServer(h, stream.ServerOptions{Log: a.log}), socket}, nil
}

func (a *App) listeners() []*listener {
	var bound []*listener
	for _, l := range []*listener{a.main, a.image} {
		if l != nil {
			bound = append(bound, l)
		}
	}
	return bound
}

// Addresses are the bound addresses, the main listener's first.
func (a *App) Addresses() []string {
	var out []string
	for _, l := range a.listeners() {
		out = append(out, l.socket.Addr().String())
	}
	return out
}

// Run serves until ctx ends, which is an orderly stop (nil), or until a listener
// fails or the watch over the name servers gives up. Call it once, after Listen. The
// package comment says what becomes of the requests that are running then.
func (a *App) Run(ctx context.Context) error {
	listeners := a.listeners()
	ended := make(chan error, len(listeners))
	for _, l := range listeners {
		go func() { ended <- l.server.Serve(l.socket) }()
	}
	a.start()
	running := len(listeners)
	var failed error
	select {
	case <-ctx.Done():
	case err := <-ended:
		running--
		failed = fmt.Errorf("a listener failed (%w)", err)
	case failed = <-a.watched:
	}
	a.stop()
	for range running {
		<-ended
	}
	return failed
}

// start begins what runs by itself. Nothing of it waits.
func (a *App) start() {
	if a.artifacts != nil {
		a.artifacts.Start()
	}
	if a.inventory != nil {
		a.inventory.Start()
	}
	if a.git != nil {
		a.git.start()
	}
	var ctx context.Context
	ctx, a.unwatch = context.WithCancel(context.Background())
	a.watched = make(chan error, 1) // Run may have ended for another reason
	go func() {
		defer close(a.watched)
		if err := a.watch.Run(ctx, a.log); err != nil {
			a.watched <- err
		}
	}()
}

// stop ends everything; the package comment has the order and the limits.
func (a *App) stop() {
	began := time.Now()
	var parts sync.WaitGroup
	parts.Go(func() {
		a.unwatch()
		select {
		case <-a.watched:
		case <-time.After(watchLimit):
			a.log.Warn("the watch over the name servers did not end in time")
		}
	})
	if a.images != nil {
		parts.Go(func() {
			a.images.Stop()
			a.image.close()
		})
	}
	if a.inventory != nil {
		parts.Go(a.inventory.Stop)
	}
	if a.artifacts != nil {
		parts.Go(a.artifacts.Stop)
	}
	if a.git != nil {
		parts.Go(func() {
			if !a.git.http.Stop(gitLimit) {
				a.log.Warn("a git that served a client did not end in time")
			}
		})
		parts.Go(func() {
			if !a.git.stop() {
				a.log.Warn("the git sync did not end in time")
			}
		})
	}
	parts.Wait()
	a.main.finish(min(answerLimit, stopLimit-time.Since(began)))
	a.main.close()
}

// finish takes no request any more and waits for the answers that are being given,
// for at most limit. A handler's end is not enough: net/http sends what it wrote
// only after that.
func (l *listener) finish(limit time.Duration) {
	if l != nil {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		_ = l.server.Shutdown(ctx) // its error is the limit's, and close cuts what is left
	}
}

// close ends the listener and every connection. A nil one was never bound.
func (l *listener) close() {
	if l != nil {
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

// mainHandler is the listener that git and artifacts share; nil is a part that
// is off.
func mainHandler(parts doors.Parts, git, artifacts http.Handler) http.Handler {
	return withDoors(parts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := stream.RawTarget(r).Path
		switch {
		case path == "/artifacts" || strings.HasPrefix(path, "/artifacts/"):
			if artifacts == nil {
				stream.Plain(w, r, http.StatusNotFound, "the artifacts part of this mirror is off\n")
				return
			}
			artifacts.ServeHTTP(w, r)
		case strings.HasPrefix(path, "/git/"):
			if git == nil {
				stream.Plain(w, r, http.StatusNotFound, "the git part of this mirror is off\n")
				return
			}
			git.ServeHTTP(w, r)
		default:
			stream.Plain(w, r, http.StatusForbidden,
				"this mirror serves /git/, /artifacts/, /npm/npmjs/, /ready and /live, and nothing else\n")
		}
	}))
}

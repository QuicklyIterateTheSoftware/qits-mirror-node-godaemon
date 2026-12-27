package artifacts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const (
	// here is where qits-artifacts is found on this mirror.
	here = "/artifacts/registry"
	// npmPaths begins the path of a tarball url in an npm lockfile.
	npmPaths = "/artifacts/npm/"
	// npmDefault is the registry the runner makes a lease's npm default.
	npmDefault = here + npmPaths + "npmjs"
)

// ConnectLimit is what Config.Client's connections may take.
const ConnectLimit = 30 * time.Second

// rewritesAtOnce bounds the memory for JSON bodies: each is held twice.
const rewritesAtOnce = 2

// limits are constants, apart from the tests.
type limits struct {
	upstream    time.Duration // without a header, and without a byte
	rewrite     int           // the largest JSON body that is held to be rewritten
	rewriteWait time.Duration // for one of the rewrites' slots
	firstRetry  time.Duration // of the first token; doubles
	maxRetry    time.Duration
	trimEvery   time.Duration
	stop        time.Duration // that Stop waits
}

// Config is what a Proxy works with.
type Config struct {
	// Store is prepared: its Prepare had no error.
	Store *artifactstore.Store
	// Registry is qits-artifacts' origin, without a slash at its end.
	Registry string
	// GoModulePrefix is the platform's; "" forwards every Go lookup.
	GoModulePrefix string
	Client         *http.Client // stream.NewClient(ConnectLimit)
	Tokens         *token.Source
	Log            *slog.Logger
}

// Proxy answers /artifacts/…: a file that never changes from the store, where it
// is put on first use, and everything else from qits-artifacts every time. It is
// an http.Handler for a stream.NewServer server.
type Proxy struct {
	Config
	registry *url.URL
	links    *regexp.Regexp // the targets of a Link header that are the registry's
	limits   limits

	// ctx ends with Stop. Downloads run under it, not under a client's request.
	ctx     context.Context
	cancel  context.CancelFunc
	running sync.WaitGroup

	mu        sync.Mutex
	downloads map[string]*download
	noToken   string // why no token was ever obtained, "" once one was

	rewrites chan struct{}
	trimDue  chan struct{}
}

// New starts nothing and touches nothing.
func New(c Config) (*Proxy, error) {
	registry, err := url.Parse(c.Registry)
	if err != nil {
		return nil, errors.New("the registry's url cannot be asked")
	}
	p := &Proxy{
		Config:   c,
		registry: registry,
		// The registry names itself, or only a path. "//host/…" is another host.
		links: regexp.MustCompile(`<(?:` + regexp.QuoteMeta(c.Registry) + `)?(/[^/>][^>]*>)`),
		limits: limits{
			upstream:    30 * time.Second,
			rewrite:     64 << 20, // what qits-artifacts takes from npmjs; vite's packument had 39 MB in 2026-12
			rewriteWait: 30 * time.Second,
			firstRetry:  time.Second,
			maxRetry:    30 * time.Second,
			trimEvery:   time.Hour,
			stop:        2 * time.Second,
		},
		downloads: map[string]*download{},
		noToken:   "no token has been obtained yet",
		rewrites:  make(chan struct{}, rewritesAtOnce),
		trimDue:   make(chan struct{}, 1),
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	return p, nil
}

// Start begins what runs in the background: getting a first token, without which
// the part is not ready, and the volume's housekeeping. It does not wait. Call
// it once, after the listeners are up.
func (p *Proxy) Start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() == nil {
		p.running.Go(p.firstToken)
		p.running.Go(p.keepVolume)
	}
}

// Stop breaks off every download, which deletes its unfinished file, and every
// forwarded answer, and waits a moment for the downloads. Whoever still waits is
// told that the mirror is stopping. Those answers may still be on their way when it
// returns, so let the listener finish them before it is closed.
func (p *Proxy) Stop() {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	ended := make(chan struct{})
	go func() { p.running.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(p.limits.stop): // a disk that hangs must not hold up the stop
	}
}

// NotReady is the part's doors.Readiness: "" once a token was obtained and while
// a file can be made in the store.
func (p *Proxy) NotReady() string {
	p.mu.Lock()
	why := p.noToken
	p.mu.Unlock()
	if why == "" && !p.Store.Writable() {
		why = "the artifacts directory " + p.Store.Root() + " is not writable"
	}
	return why
}

func (p *Proxy) firstToken() {
	for wait := p.limits.firstRetry; ; wait = min(2*wait, p.limits.maxRetry) {
		_, err := p.Tokens.Token(p.ctx)
		if p.ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		if err == nil {
			p.noToken = ""
		} else {
			p.noToken = "no token yet: " + err.Error()
		}
		p.mu.Unlock()
		if err == nil {
			p.Log.Info("artifacts: a token was obtained; the cache is ready once its directory is writable")
			return
		}
		p.Log.Warn(fmt.Sprintf("artifacts: no token yet (%v); trying again in %d s", err, wait/time.Second))
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// keepVolume sweeps once, then trims: at once, every hour and when trimDue says
// so, never two at a time.
func (p *Proxy) keepVolume() {
	swept, err := p.Store.Sweep(p.ctx)
	if p.ctx.Err() != nil {
		return
	}
	if swept.Files > 0 {
		p.Log.Info(fmt.Sprintf("artifacts: deleted %d unfinished files of an earlier process (%d bytes)",
			swept.Files, swept.Bytes))
	}
	if err != nil {
		p.Log.Warn(fmt.Sprintf("artifacts: not every unfinished file could be deleted (%v)", err))
	}
	logged := p.trim(false)
	hourly := time.NewTicker(p.limits.trimEvery)
	defer hourly.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-hourly.C:
		case <-p.trimDue:
		}
		logged = p.trim(logged) || logged
	}
}

// trim is false when it failed. The first that did not is logged in any case,
// later ones when there was something to do.
func (p *Proxy) trim(logged bool) bool {
	trim, err := p.Store.TrimMirror(p.ctx)
	if err != nil {
		if p.ctx.Err() == nil {
			p.Log.Warn(fmt.Sprintf("artifacts: the mirror part could not be trimmed (%v)", err))
		}
		return false
	}
	limit := p.Store.MirrorCap()
	if trim.Evicted > 0 || trim.HeldAfter > limit {
		p.Log.Info(fmt.Sprintf("artifacts: the mirror part held %d bytes over its %d cap; evicted %d"+
			" least-recently-read files (%d bytes), kept %d in use; it holds %d bytes",
			trim.HeldBefore, limit, trim.Evicted, trim.EvictedBytes, trim.Busy, trim.HeldAfter))
	} else if !logged {
		p.Log.Info(fmt.Sprintf("artifacts: the mirror part holds %d bytes of its %d cap", trim.HeldAfter, limit))
	}
	return true
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		stream.Plain(w, r, http.StatusMethodNotAllowed, "the artifacts mirror is read-only: GET and HEAD only\n")
		return
	}
	// The whole target, not stream.RawTarget: "GET http://host/…" is a 404 here.
	target, ok := route(r.RequestURI)
	if !ok {
		stream.Plain(w, r, http.StatusNotFound,
			"no such artifacts upstream: /artifacts/registry/ or /artifacts/mirror/\n")
		return
	}
	path, _, hasQuery := strings.Cut(target, "?")
	if why := refusal(path); why != "" {
		stream.Plain(w, r, http.StatusBadRequest, why+"\n")
		return
	}
	if module := foreignGoModule(path, p.GoModulePrefix); module != "" {
		stream.Plain(w, r, http.StatusNotFound,
			"not found: "+module+" is not under the platform's module prefix "+p.GoModulePrefix+"\n")
		return
	}
	if !javaURI(target) {
		stream.Plain(w, r, http.StatusBadRequest, "not a forwardable url\n")
		return
	}
	if cacheable(path, hasQuery) && p.fromCache(w, r, path) {
		return
	}
	p.forward(w, r, path, target)
}

// route answers the path, with its query, that a request's target asks of
// qits-artifacts: what follows /artifacts/registry. Two more shapes are what npm
// makes of a lockfile's tarball urls when it moves them to its default registry
// (replace-registry-host=always): npm 11 puts the lockfile's path under the
// registry's own, older ones only change the host. Neither is a path that the
// registry itself has.
func route(target string) (string, bool) {
	if nested, ok := strings.CutPrefix(target, npmDefault); ok && strings.HasPrefix(nested, npmPaths) {
		return nested, true
	}
	if strings.HasPrefix(target, npmPaths) {
		return target, true
	}
	rest, ok := strings.CutPrefix(target, "/artifacts/")
	part, _, _ := strings.Cut(rest, "/")
	name, _, _ := strings.Cut(part, "?")
	return rest[len(part):], ok && name == "registry"
}

const (
	alphanumeric = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	inPath       = alphanumeric + "-_.!~*'():@&=+$,;/"
	inQuery      = inPath + "?[]"
)

// javaURI is whether java.net.URI takes target, a path with its query and
// fragment, behind an origin. It refuses characters and escapes that Go's parser
// lets pass.
func javaURI(target string) bool {
	target, fragment, _ := strings.Cut(target, "#")
	path, query, _ := strings.Cut(target, "?")
	return legal(path, inPath) && legal(query, inQuery) && legal(fragment, inQuery)
}

func legal(text, allowed string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case strings.IndexByte(allowed, c) >= 0:
		case c > 0xA0: // Java reads a raw byte as Latin-1, and there these are visible
		case c == '%' && i+2 < len(text) && isHex(text[i+1]) && isHex(text[i+2]):
			i += 2
		default:
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

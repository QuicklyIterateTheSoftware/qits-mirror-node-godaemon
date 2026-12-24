package images

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	// TeeThreshold is the largest blob, by its upstream Content-Length, that is
	// filled whole before it is sent.
	TeeThreshold = 1 << 20
	// MaxManifest is twice the 4 MiB that registries may refuse beyond.
	MaxManifest = 8 << 20

	digestHeader = "Docker-Content-Digest"
	// defaultAccept is what a manifest is asked with when the client names nothing.
	defaultAccept = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, " +
		"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"
	defaultManifestType = "application/vnd.oci.image.manifest.v1+json"

	stopping = "the cache is stopping"
)

var (
	// repositoryName is the distribution spec's grammar, slashes included.
	repositoryName = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagName        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	registryPath   = regexp.MustCompile(`^/v2/r/(.+)/(manifests|blobs)/([^/]+)$`)
	writeOrListing = regexp.MustCompile(`^/v2/(?:_catalog|.+/blobs/uploads(?:/.*)?|.+/tags/list)$`)
)

// ServerConfig is a Server's.
type ServerConfig struct {
	Store    *imagestore.Store
	Upstream *RegistryUpstream
	// RegistryURL is the registry's origin, without a slash at its end.
	RegistryURL string
	Log         *slog.Logger
	// WaitLimit replaces imagestore.WaitLimit, for tests.
	WaitLimit time.Duration
}

// Server answers /v2/ from the store, and fills the store from the registry. It
// has no write path. It must be served by a stream.NewServer.
//
// A fill belongs to the daemon and not to the request that began it: it goes on
// when that client leaves, and ends at Stop.
type Server struct {
	c    ServerConfig
	host string // the registry's, for the texts
	ctx  context.Context
	stop context.CancelFunc
}

// NewServer asks for nothing yet.
func NewServer(c ServerConfig) *Server {
	if c.WaitLimit <= 0 {
		c.WaitLimit = imagestore.WaitLimit
	}
	s := &Server{c: c, host: c.RegistryURL}
	if u, err := url.Parse(c.RegistryURL); err == nil {
		s.host = u.Hostname()
	}
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s
}

// Stop ends every fill and every wait; from then on a request that needs the
// registry is answered 503. It does not wait for the requests that are running.
// One that is writing to a slow client ends when the listener is closed, so
// close that next.
func (s *Server) Stop() { s.stop() }

// WhyNotReady is the images part's doors.Readiness: "" when it can serve.
func (s *Server) WhyNotReady() string {
	if s.ctx.Err() != nil {
		return "the image listener is not bound"
	}
	if !s.c.Store.Writable() {
		return s.c.Store.Dir() + " is not writable"
	}
	return ""
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		// No request's body matters here. Without this net/http would wait for it
		// before it sends the answer.
		_ = http.NewResponseController(w).EnableFullDuplex()
	}
	path := stream.RawTarget(r).Path
	head := r.Method == http.MethodHead
	switch {
	case path != "/v2" && !strings.HasPrefix(path, "/v2/"):
		refuse(w, r, 404, "NAME_UNKNOWN", "this cache serves the registry API under /v2/ only")
		return
	case r.Method != http.MethodGet && !head:
		refuse(w, r, 405, "UNSUPPORTED", "this cache is read-only: only GET and HEAD are served")
		return
	case path == "/v2" || path == "/v2/":
		answer(w, r, 200, "application/json", []byte("{}"))
		return
	case writeOrListing.MatchString(path):
		refuse(w, r, 405, "UNSUPPORTED", "this cache serves manifests and blobs, nothing else")
		return
	}
	parts := registryPath.FindStringSubmatch(path)
	if parts == nil {
		if strings.HasPrefix(path, "/v2/r/") {
			refuse(w, r, 404, "NAME_UNKNOWN", "not a manifest or blob path")
		} else {
			refuse(w, r, 404, "NAME_UNKNOWN", "this cache serves /v2/r/ only")
		}
		return
	}
	e := &exchange{s: s, w: w, r: r, head: head, name: parts[1], manifest: parts[2] == "manifests", ref: parts[3]}
	if !repositoryName.MatchString(e.name) {
		refuse(w, r, 400, "NAME_INVALID", "not a repository name: "+e.name)
		return
	}
	hex, isDigest := imagestore.ParseDigest(e.ref)
	switch {
	case isDigest:
		e.hex = hex
	case !e.manifest:
		refuse(w, r, 400, "DIGEST_INVALID", "not a sha256 digest: "+e.ref)
		return
	case !tagName.MatchString(e.ref):
		refuse(w, r, 400, "MANIFEST_INVALID", "not a sha256 digest or a tag: "+e.ref)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	e.ctx = ctx
	e.run()
}

// refuse answers with an OCI error body.
func refuse(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	answer(w, r, status, "application/json", errorBody(code, message))
}

// answer sends body, on HEAD the headers alone and without a length, as Java.
func answer(w http.ResponseWriter, r *http.Request, status int, contentType string, body []byte) {
	h := w.Header()
	h.Set("Docker-Distribution-API-Version", "registry/2.0")
	h.Set("Content-Type", contentType)
	if r.Method != http.MethodHead {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func errorBody(code, message string) []byte {
	type one struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string][]one{"errors": {{code, message}}}) // strings always encode
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// codeFor is the OCI error code for a status of the upstream's.
func codeFor(status int, manifest bool) string {
	switch status {
	case 401:
		return "UNAUTHORIZED"
	case 403:
		return "DENIED"
	case 404:
		if manifest {
			return "MANIFEST_UNKNOWN"
		}
		return "BLOB_UNKNOWN"
	case 429:
		return "TOOMANYREQUESTS"
	}
	return "UNKNOWN"
}

// filled keeps Java's words: the change-over reads this line as proof.
func (s *Server) filled(hex string, size int64, started time.Time) {
	s.c.Log.Info(fmt.Sprintf("filled sha256:%s from %s (%d bytes in %d ms)",
		hex, s.host, size, time.Since(started).Milliseconds()))
}

func (s *Server) warn(format string, args ...any) { s.c.Log.Warn(fmt.Sprintf(format, args...)) }

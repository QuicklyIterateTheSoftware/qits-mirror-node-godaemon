package standin

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// The one client that Registry gives a token.
const (
	RegistryClientID     = "node-mirror-client"
	RegistryClientSecret = "s3cret-of-the-client"
	registryToken        = "registry-token-1"
)

// Registry (Java: StandInRegistry) is the platform's registry behind its edge: every /v2/ request without
// the token is answered 401 with a Bearer challenge that names /token, and /token
// answers only HTTP Basic of the client above. A second port is blob storage, so
// another origin, that a blob can be redirected to.
//
// What it serves is keyed by "<name>/manifests/<ref>" and "<name>/blobs/<digest>".
// The bytes need not be the digest's. It is safe for many goroutines.
type Registry struct {
	server, storage *http.Server
	url, storageURL string

	mu                              sync.Mutex
	answers                         map[string]http.HandlerFunc
	stored                          map[string][]byte
	fail, next, nextWith            int
	requests, tokens, storageLogins []string
	accepts                         [][]string
	others                          http.Handler
}

// StartRegistry listens on address, "127.0.0.1:0" for any free port.
func StartRegistry(address string) (*Registry, error) {
	g := &Registry{answers: map[string]http.HandlerFunc{}, stored: map[string][]byte{}}
	var err error
	if g.server, g.url, err = serve(address, g.answer); err != nil {
		return nil, err
	}
	if g.storage, g.storageURL, err = serve("127.0.0.1:0", g.fromStorage); err != nil {
		_ = g.server.Close()
		return nil, err
	}
	return g, nil
}

func serve(address string, h http.HandlerFunc) (*http.Server, string, error) {
	l, err := net.Listen("tcp", address)
	if err != nil {
		return nil, "", err
	}
	s := &http.Server{Handler: h}
	go func() { _ = s.Serve(l) }()
	return s, "http://" + l.Addr().String(), nil
}

// Close closes both ports and every connection.
func (g *Registry) Close() {
	_ = g.server.Close()
	_ = g.storage.Close()
}

// URL is the registry's origin.
func (g *Registry) URL() string { return g.url }

// Digest is b's, "sha256:…".
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Handle answers key with h.
func (g *Registry) Handle(key string, h http.HandlerFunc) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answers[key] = h
}

// Put answers key with b, a manifest with the digest that b really has.
func (g *Registry) Put(key, contentType string, b []byte) {
	g.Handle(key, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		if strings.Contains(key, "/manifests/") {
			w.Header().Set("Docker-Content-Digest", Digest(b))
		}
		if r.Method != http.MethodHead {
			_, _ = w.Write(b)
		}
	})
}

// Blob puts b under its digest, and answers that.
func (g *Registry) Blob(name string, b []byte) string {
	g.Put(name+"/blobs/"+Digest(b), "application/octet-stream", b)
	return Digest(b)
}

// Manifest puts json under its digest, which it answers, and under tag.
func (g *Registry) Manifest(name, tag, mediaType, json string) string {
	digest := Digest([]byte(json))
	g.Put(name+"/manifests/"+digest, mediaType, []byte(json))
	g.Put(name+"/manifests/"+tag, mediaType, []byte(json))
	return digest
}

// BlobInStorage is Blob, with a redirect to the storage.
func (g *Registry) BlobInStorage(name string, b []byte) string {
	digest := Digest(b)
	g.mu.Lock()
	g.stored["/storage/"+digest] = b
	g.mu.Unlock()
	g.Handle(name+"/blobs/"+digest, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", g.storageURL+"/storage/"+digest+"?signature=of-the-storage")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	return digest
}

// Remove answers key with 404 from now on.
func (g *Registry) Remove(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.answers, key)
}

// Others answers whatever is not below /v2/, for qits-artifacts has its other
// doors on the same origin.
func (g *Registry) Others(h http.Handler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.others = h
}

// FailWith answers everything with status, a 401 with a new challenge; 0 ends it.
func (g *Registry) FailWith(status int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fail = status
}

// FailNext answers the next count requests with status.
func (g *Registry) FailNext(count, status int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next, g.nextWith = count, status
}

// Count is how many requests with the token asked for exactly method and key.
func (g *Registry) Count(method, key string) int {
	n := 0
	for _, line := range g.Requests() {
		if line == method+" /v2/"+key {
			n++
		}
	}
	return n
}

// Requests are "METHOD /path" of every request with the token, in order.
func (g *Registry) Requests() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.requests)
}

// Accepts are the Accept lines of every manifest request with the token.
func (g *Registry) Accepts() [][]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.accepts)
}

// TokenRequests are the queries of every request for a token.
func (g *Registry) TokenRequests() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.tokens)
}

// StorageAuthorizations is the Authorization header of every request to the
// storage, "" where there was none.
func (g *Registry) StorageAuthorizations() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.storageLogins)
}

func (g *Registry) answer(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		g.token(w, r)
		return
	}
	key, isAPI := strings.CutPrefix(r.URL.Path, "/v2/")
	if !isAPI {
		g.mu.Lock()
		others := g.others
		g.mu.Unlock()
		if others == nil {
			others = http.NotFoundHandler()
		}
		others.ServeHTTP(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+registryToken {
		g.challenge(w, key)
		return
	}
	g.mu.Lock()
	g.requests = append(g.requests, r.Method+" "+r.URL.Path)
	if strings.Contains(key, "/manifests/") {
		g.accepts = append(g.accepts, slices.Clone(r.Header.Values("Accept")))
	}
	status := g.fail
	if g.next > 0 {
		g.next--
		status = g.nextWith
	}
	h := g.answers[key]
	g.mu.Unlock()
	switch {
	case status == 401:
		g.challenge(w, key)
	case status != 0:
		refuse(w, status, "UNKNOWN")
	case h == nil:
		refuse(w, 404, "MANIFEST_UNKNOWN")
	default:
		h(w, r)
	}
}

func refuse(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"errors":[{"code":%q}]}`, code)
}

func (g *Registry) challenge(w http.ResponseWriter, key string) {
	name, _, _ := strings.Cut(key, "/manifests/")
	name, _, _ = strings.Cut(name, "/blobs/")
	w.Header().Set("WWW-Authenticate",
		fmt.Sprintf(`Bearer realm="%s/token",service="registry.test",scope="repository:%s:pull"`, g.url, name))
	refuse(w, 401, "UNAUTHORIZED")
}

func (g *Registry) token(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.tokens = append(g.tokens, r.URL.RawQuery)
	g.mu.Unlock()
	if id, secret, _ := r.BasicAuth(); id != RegistryClientID || secret != RegistryClientSecret {
		w.WriteHeader(401)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"token":"`+registryToken+`","expires_in":300}`)
}

func (g *Registry) fromStorage(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.storageLogins = append(g.storageLogins, r.Header.Get("Authorization"))
	b, ok := g.stored[r.URL.Path]
	g.mu.Unlock()
	if !ok {
		w.WriteHeader(404)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	_, _ = w.Write(b)
}

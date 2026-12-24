package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// exchange is one GET or HEAD of a manifest or a blob.
type exchange struct {
	s         *Server
	w         http.ResponseWriter
	r         *http.Request
	ctx       context.Context // ends with the client or with the daemon; never a fill's
	head      bool
	manifest  bool
	name, ref string
	hex       string // "" for a tag
}

// run turns what the methods below could not answer themselves into an answer.
func (e *exchange) run() {
	var err error
	if e.hex == "" {
		err = e.tag()
	} else {
		err = e.digest()
	}
	switch {
	case err == nil:
	case e.s.ctx.Err() != nil:
		e.fail(503, stopping)
	case errors.Is(err, context.Canceled): // the client left
		stream.Abort()
	default:
		e.s.warn("%s %s failed: %v", e.r.Method, stream.RawTarget(e.r).Path, err)
		e.fail(502, "the cache failed: "+err.Error())
	}
}

func (e *exchange) fail(status int, message string) {
	if !stream.Rewind(e.w) {
		stream.Abort()
	}
	refuse(e.w, e.r, status, "UNKNOWN", message)
}

// refuse answers for the upstream, on HEAD with the length its body would have.
func (e *exchange) refuse(status int, code, message string) {
	if e.head {
		e.w.Header().Set("Content-Length", strconv.Itoa(len(errorBody(code, message))))
	}
	refuse(e.w, e.r, status, code, message)
}

func (e *exchange) refused(status int) {
	e.refuse(status, codeFor(status, e.manifest), fmt.Sprintf("upstream %s answered %d", e.s.host, status))
}

// --- by digest: from disk, or one fill ---

func (e *exchange) digest() error {
	store := e.s.c.Store
	// Until the last byte was sent, so that what is found or filled stays.
	defer store.Pin(e.hex)()
	if done, err := e.serveHeld(); done || err != nil {
		return err
	}
	if e.head {
		return e.passHead()
	}
	fill, running, err := store.Begin(e.hex)
	if err != nil {
		return err
	}
	if running != nil {
		outcome, err := running.Wait(e.ctx, e.s.c.WaitLimit)
		if err != nil {
			return err
		}
		if !outcome.Held {
			e.refuse(outcome.Status, codeFor(outcome.Status, e.manifest), outcome.Reason)
			return nil
		}
		return e.serveFilled()
	}
	// Whatever way this handler is left, a panic among them.
	defer fill.Abandon(502, "the cache failed")
	return e.fill(fill)
}

// serveHeld sends the entry from disk, and is false when there is none. One that
// was filled as a blob has no media type; asked for as a manifest it is none.
func (e *exchange) serveHeld() (bool, error) {
	held, ok := e.s.c.Store.Held(e.hex)
	if !ok || (e.manifest && held.MediaType == "") {
		return false, nil
	}
	e.s.c.Store.Read(e.hex)
	contentType := held.MediaType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if e.head {
		e.headers(contentType, strconv.FormatInt(held.Size, 10), "sha256:"+e.hex)
		return true, nil
	}
	file, err := os.Open(held.File)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	e.headers(contentType, strconv.FormatInt(held.Size, 10), "sha256:"+e.hex)
	n, err := stream.Copy(e.w, io.LimitReader(file, held.Size))
	var client *stream.WriteError
	switch {
	case errors.As(err, &client):
		stream.Abort()
	case err == nil && n < held.Size:
		err = fmt.Errorf("%s is shorter than it was", held.File)
	}
	return true, err
}

// serveFilled is serveHeld after a fill that ended well.
func (e *exchange) serveFilled() error {
	done, err := e.serveHeld()
	if !done && err == nil {
		e.refuse(502, "UNKNOWN", "the fill of sha256:"+e.hex+" left nothing held")
	}
	return err
}

// headers are a 200's; what is "" is not sent.
func (e *exchange) headers(contentType, length, digest string) {
	h := e.w.Header()
	h.Set("Docker-Distribution-API-Version", "registry/2.0")
	h.Set("Content-Type", contentType)
	if length != "" {
		h.Set("Content-Length", length)
	}
	if digest != "" {
		h.Set(digestHeader, digest)
	}
}

// passHead is upstream's answer about a digest that is not held. Nothing is
// filled.
func (e *exchange) passHead() error {
	resp, err := e.ask(e.ctx)
	if resp == nil {
		return err
	}
	_ = resp.Body.Close()
	if !ok(resp) {
		e.refused(resp.StatusCode)
		return nil
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	e.headers(contentType, resp.Header.Get("Content-Length"), "sha256:"+e.hex)
	return nil
}

// fill leads the fill. An error it returns ends the fill in digest's defer.
func (e *exchange) fill(fill *imagestore.Fill) error {
	s, started := e.s, time.Now()
	resp, err := s.c.Upstream.Send(s.ctx, http.MethodGet, e.url(), e.accept())
	if err != nil {
		if s.ctx.Err() != nil {
			fill.Abandon(503, stopping)
			return err
		}
		text := "upstream " + s.host + " failed: " + err.Error()
		fill.Abandon(502, text)
		s.warn("GET %s from %s failed: %v", e.ref, s.host, err)
		e.refuse(502, "UNKNOWN", text)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if !ok(resp) {
		_ = resp.Body.Close()
		fill.Abandon(resp.StatusCode, fmt.Sprintf("upstream %s answered %d", s.host, resp.StatusCode))
		e.refused(resp.StatusCode)
		return nil
	}
	length := int64(-1)
	if resp.Header.Get("Content-Length") != "" {
		length = resp.ContentLength
	}
	if e.manifest && length > MaxManifest {
		_ = resp.Body.Close()
		fill.Abandon(502, fmt.Sprintf("a manifest over %d bytes", MaxManifest))
		e.refuse(502, "MANIFEST_INVALID", fmt.Sprintf("upstream answered a manifest over %d", MaxManifest))
		return nil
	}
	if !e.manifest && (length < 0 || length > TeeThreshold) {
		return e.tee(fill, resp, length, started)
	}

	body, mediaType := io.Reader(resp.Body), ""
	if e.manifest {
		body, mediaType = &capped{resp.Body, MaxManifest}, typeOf(resp)
	}
	if _, err := stream.Copy(fill, body); err != nil {
		if s.ctx.Err() != nil {
			fill.Abandon(503, stopping)
			return err
		}
		fill.Abandon(502, "the fill from "+s.host+" failed: "+err.Error())
		e.refuse(502, "UNKNOWN", "the fill from "+s.host+" failed")
		return nil
	}
	if err := fill.Commit(mediaType, s.host); err != nil {
		var lie *imagestore.MismatchError
		if !errors.As(err, &lie) {
			return err
		}
		e.refuse(502, "DIGEST_INVALID", "upstream answered bytes that are not sha256:"+e.hex)
		return nil
	}
	s.filled(e.hex, fill.Size(), started)
	return e.serveFilled()
}

// tee fills a large blob and sends it to this client as it arrives. The client
// has its 200 before the bytes are proven, so only a reset can still tell it that
// they are wrong.
func (e *exchange) tee(fill *imagestore.Fill, resp *http.Response, length int64, started time.Time) error {
	s := e.s
	announced := ""
	if length >= 0 {
		announced = strconv.FormatInt(length, 10)
	}
	e.headers("application/octet-stream", announced, "sha256:"+e.hex)
	if _, err := stream.Copy(fill.Tee(e.w), resp.Body); err != nil {
		if s.ctx.Err() != nil {
			fill.Abandon(503, stopping)
			return err
		}
		fill.Abandon(502, "the fill from "+s.host+" failed: "+err.Error())
		s.warn("the fill of sha256:%s from %s failed: %v", e.hex, s.host, err)
		stream.Abort()
	}
	if err := fill.Commit("", s.host); err != nil {
		var lie *imagestore.MismatchError
		if !errors.As(err, &lie) {
			s.warn("%s %s failed: %v", e.r.Method, stream.RawTarget(e.r).Path, err)
		}
		stream.Abort()
	}
	s.filled(e.hex, fill.Size(), started)
	return nil
}

// --- by tag: always upstream ---

func (e *exchange) tag() error {
	if e.head {
		return e.tagHead()
	}
	s, started := e.s, time.Now()
	// The daemon's context: the manifest is stored even when the client leaves.
	resp, err := e.ask(s.ctx)
	if resp == nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !ok(resp) {
		_ = resp.Body.Close()
		e.refused(resp.StatusCode)
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifest+1))
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > MaxManifest {
		e.refuse(502, "MANIFEST_INVALID", fmt.Sprintf("upstream answered a manifest over %d", MaxManifest))
		return nil
	}
	sum := sha256.Sum256(body)
	tagged := hex.EncodeToString(sum[:])
	if named := resp.Header.Get(digestHeader); strings.HasPrefix(named, "sha256:") && named != "sha256:"+tagged {
		s.warn("upstream %s named %s for %s:%s but its bytes are sha256:%s; not stored",
			s.host, named, e.name, e.ref, tagged)
		e.refuse(502, "DIGEST_INVALID", "upstream's digest does not match its manifest")
		return nil
	}
	mediaType := typeOf(resp)
	if err := e.keep(tagged, mediaType, body, started); err != nil {
		return err
	}
	// What the upstream just answered, byte for byte what is stored.
	e.headers(mediaType, strconv.Itoa(len(body)), "sha256:"+tagged)
	_, _ = e.w.Write(body)
	return nil
}

// keep stores a tag's manifest under its digest, or waits for the fill that is
// doing it. How that one ends does not matter: the client gets body.
func (e *exchange) keep(tagged, mediaType string, body []byte, started time.Time) error {
	store := e.s.c.Store
	defer store.Pin(tagged)()
	if held, ok := store.Held(tagged); !ok || held.MediaType == "" {
		fill, running, err := store.Begin(tagged)
		if err != nil {
			return err
		}
		if running != nil {
			if _, err := running.Wait(e.ctx, e.s.c.WaitLimit); err != nil {
				return err
			}
		} else {
			defer fill.Abandon(502, "the cache failed")
			if _, err := fill.Write(body); err != nil {
				return err
			}
			if err := fill.Commit(mediaType, e.s.host); err != nil {
				return err
			}
			e.s.filled(tagged, fill.Size(), started)
		}
	}
	if held, ok := store.Held(tagged); ok && held.MediaType != "" {
		store.Read(tagged)
	}
	return nil
}

func (e *exchange) tagHead() error {
	resp, err := e.ask(e.ctx)
	if resp == nil {
		return err
	}
	_ = resp.Body.Close()
	if !ok(resp) {
		e.refused(resp.StatusCode)
		return nil
	}
	named := resp.Header.Get(digestHeader)
	if tagged, isDigest := imagestore.ParseDigest(named); isDigest {
		store := e.s.c.Store
		defer store.Pin(tagged)()
		if held, ok := store.Held(tagged); ok && held.MediaType != "" {
			store.Read(tagged)
			e.headers(held.MediaType, strconv.FormatInt(held.Size, 10), named)
			return nil
		}
	}
	e.headers(typeOf(resp), resp.Header.Get("Content-Length"), named)
	return nil
}

// --- the upstream ---

// ask sends the client's method. Without an answer the client has been given a
// 502 already, or the error says why not: ctx ended.
func (e *exchange) ask(ctx context.Context) (*http.Response, error) {
	resp, err := e.s.c.Upstream.Send(ctx, e.r.Method, e.url(), e.accept())
	if err == nil {
		return resp, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	e.s.warn("%s %s from %s failed: %v", e.r.Method, e.ref, e.s.host, err)
	e.refuse(502, "UNKNOWN", "upstream "+e.s.host+" failed: "+err.Error())
	return nil, nil
}

func (e *exchange) url() string {
	kind := "blobs"
	if e.manifest {
		kind = "manifests"
	}
	return e.s.c.RegistryURL + "/v2/" + e.name + "/" + kind + "/" + e.ref
}

// accept is all of the client's request that the upstream sees.
func (e *exchange) accept() http.Header {
	if !e.manifest {
		return nil
	}
	if accept := e.r.Header["Accept"]; len(accept) > 0 {
		return http.Header{"Accept": accept}
	}
	return http.Header{"Accept": {defaultAccept}}
}

func ok(resp *http.Response) bool { return resp.StatusCode >= 200 && resp.StatusCode < 300 }

// typeOf is a manifest's media type, without parameters.
func typeOf(resp *http.Response) string {
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if mediaType = strings.TrimSpace(mediaType); mediaType == "" {
		return defaultManifestType
	}
	return mediaType
}

// capped fails once more than left bytes were read, before they are passed on.
type capped struct {
	r    io.Reader
	left int64
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return 0, fmt.Errorf("the answer is over %d bytes", MaxManifest)
	}
	return n, err
}

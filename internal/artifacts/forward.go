package artifacts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// answerHeaders are all that a client is told of the upstream's. Content-Length
// is handled where the body is.
var answerHeaders = []string{
	"Content-Type",
	"Content-Encoding",
	"ETag",
	"Last-Modified",
	"Location",
	"Cache-Control",
	"Accept-Ranges",
	"Content-Range",
	"Link",
	"X-Repo-Commit",
	"X-Linked-Etag",
	"X-Linked-Size",
	"X-Error-Code",
	"X-Error-Message",
}

var errStopping = errors.New("the mirror is stopping")

// reason replaces the error of a request that Stop broke off.
func (p *Proxy) reason(err error) error {
	if p.ctx.Err() != nil {
		return errStopping
	}
	return err
}

// ask sends a request for target, byte for byte, with the mirror's own token,
// and once more with a new one when that is refused.
func (p *Proxy) ask(ctx context.Context, method, target string, header http.Header) (*http.Response, error) {
	target, _, _ = strings.Cut(target, "#")
	if path, query, _ := strings.Cut(target, "?"); query == "" {
		target = path
	}
	header.Set("User-Agent", buildinfo.Name+"/"+buildinfo.Version)
	for again := false; ; again = true {
		token, err := p.Tokens.Token(ctx)
		if err != nil {
			return nil, p.reason(err)
		}
		header.Set("Authorization", "Bearer "+token)
		resp, err := p.send(ctx, method, target, header)
		if err != nil {
			return nil, p.reason(err)
		}
		if resp.StatusCode < 200 {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("it answered %d", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusUnauthorized || again {
			return resp, nil
		}
		_ = resp.Body.Close()
		p.Tokens.Drop(token)
	}
}

// send sends one request, and once more when the first try brought nothing at
// all: a connection that is refused or closed at once is what a client meets
// while the platform replaces a service. Java's client does the same.
func (p *Proxy) send(ctx context.Context, method, target string, header http.Header) (*http.Response, error) {
	began, left := time.Now(), p.limits.upstream
	for again := false; ; again = true {
		var heard atomic.Bool
		req := (&http.Request{
			Method: method,
			// Opaque goes out as it is; Path and RawPath may be escaped anew.
			URL:    &url.URL{Scheme: p.registry.Scheme, Host: p.registry.Host, Opaque: p.registry.EscapedPath() + target},
			Header: header.Clone(),
		}).WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotFirstResponseByte: func() { heard.Store(true) },
		}))
		resp, err := stream.Do(p.Client, req, stream.Limits{Head: left, Idle: p.limits.upstream})
		if _, late := errors.AsType[*stream.HeadError](err); late {
			return nil, &stream.HeadError{Limit: p.limits.upstream}
		}
		if err == nil || again || heard.Load() || ctx.Err() != nil || timedOut(err) {
			return resp, err
		}
		left = max(left-time.Since(began), time.Millisecond) // both tries share it; 0 is no limit
	}
}

func timedOut(err error) bool {
	network, ok := errors.AsType[net.Error](err)
	return ok && network.Timeout()
}

// asked is what the upstream is told of a client's request: never its
// Authorization, and not its Accept-Encoding, because bodies are rewritten and
// handed on as they come. A part of a file only makes sense for what is relayed:
// a rewritten body has other offsets, and a cached file is sent whole.
func asked(r *http.Request, parts bool) http.Header {
	names := []string{"Accept", "If-None-Match", "If-Modified-Since"}
	if parts {
		names = append(names, "Range", "If-Range")
	}
	header := http.Header{}
	for _, name := range names {
		if value := r.Header.Get(name); strings.TrimSpace(value) != "" {
			header.Set(name, value)
		}
	}
	return header
}

// forward answers with what the upstream answers now.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, path, target string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(p.ctx, cancel)()
	resp, err := p.ask(ctx, r.Method, target, asked(r, relayed(path)))
	if errors.Is(err, errStopping) {
		stream.Plain(w, r, http.StatusServiceUnavailable, "the mirror is stopping\n")
		return
	}
	if err != nil {
		stream.Plain(w, r, http.StatusBadGateway, "the upstream could not be reached: "+err.Error()+"\n")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	header := w.Header()
	stream.Keep(header, resp.Header, answerHeaders...)
	host, named := ownHost(r.Host)
	local := "http://" + host + here
	if link := header.Get("Link"); link != "" && named {
		header.Set("Link", p.links.ReplaceAllString(link, "<"+local+"$1"))
	}
	isJSON := strings.Contains(strings.ToLower(header.Get("Content-Type")), "json") && !relayed(path)
	if r.Method == http.MethodHead {
		if !isJSON { // a rewritten body has another length
			stream.Keep(header, resp.Header, "Content-Length")
		}
		w.WriteHeader(resp.StatusCode)
		return
	}
	body := io.Reader(resp.Body)
	stream.Keep(header, resp.Header, "Content-Length")
	if isJSON && named && resp.StatusCode == http.StatusOK && !encoded(resp.Header) {
		text, err := p.rewritten(ctx, resp, local)
		switch {
		case err == nil:
			header.Set("Content-Length", strconv.Itoa(len(text)))
			body = bytes.NewReader(text)
		case errors.Is(err, errTooLarge):
			p.Log.Warn(fmt.Sprintf("artifacts: %s is over %d bytes; forwarded without rewriting its tarball urls",
				path, p.limits.rewrite))
			header.Del("Content-Length")
			body = io.MultiReader(bytes.NewReader(text), body)
		case !errors.Is(err, errNoSlot):
			p.broken(w, r, path, err)
			return
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := stream.Copy(w, body); err != nil {
		p.broken(w, r, path, err)
	}
}

// broken ends an answer that cannot be finished. It says so in the log when that
// was not the client's own doing.
func (p *Proxy) broken(w http.ResponseWriter, r *http.Request, path string, err error) {
	err = p.reason(err)
	_, client := errors.AsType[*stream.WriteError](err)
	_, stalled := errors.AsType[*stream.StalledError](err)
	if r.Context().Err() == nil && (!client || stalled) {
		p.Log.Warn(fmt.Sprintf("artifacts: %s ended early: %v", path, err))
	}
	stream.Fail(w, r, http.StatusBadGateway, "the upstream failed: "+err.Error()+"\n")
}

var (
	errTooLarge = errors.New("the body is too large to be rewritten")
	errNoSlot   = errors.New("too many bodies are being rewritten")
)

// rewritten reads an answer's body and answers it with its tarball urls on
// local. After errNoSlot nothing was read of it; after errTooLarge text is what
// was. Only so many bodies are held here at once.
func (p *Proxy) rewritten(ctx context.Context, resp *http.Response, local string) (text []byte, err error) {
	wait := time.NewTimer(p.limits.rewriteWait)
	defer wait.Stop()
	select {
	case p.rewrites <- struct{}{}:
		defer func() { <-p.rewrites }()
	case <-wait.C:
		return nil, errNoSlot
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	largest := int64(p.limits.rewrite)
	switch {
	case resp.ContentLength > largest:
		return nil, errTooLarge
	case resp.ContentLength >= 0:
		text = make([]byte, resp.ContentLength)
		_, err = io.ReadFull(resp.Body, text)
	default:
		text, err = io.ReadAll(io.LimitReader(resp.Body, largest+1))
	}
	if err != nil {
		return nil, err
	}
	if int64(len(text)) > largest {
		return text, errTooLarge
	}
	return rewriteTarballs(text, p.Registry, local), nil
}

func encoded(header http.Header) bool {
	encoding := strings.TrimSpace(header.Get("Content-Encoding"))
	return encoding != "" && !strings.EqualFold(encoding, "identity")
}

var authority = regexp.MustCompile(`^([A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])(?::([0-9]*))?$`)

// ownHost is the address under which the client reached this mirror, as its Host
// header has it, and false when it is no address.
func ownHost(header string) (string, bool) {
	parts := authority.FindStringSubmatch(header)
	if parts == nil {
		return "", false
	}
	host, port := parts[1], parts[2]
	if port == "" {
		return host, true
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", false
	}
	if number == 0 {
		return host, true
	}
	return host + ":" + strconv.FormatUint(number, 10), true
}

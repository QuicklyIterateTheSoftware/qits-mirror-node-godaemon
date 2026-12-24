package stream

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

// ConnectLimit is how long a connection to an upstream may take. The artifacts
// part alone allows 30 s (Java: ArtifactsProxy.client).
const ConnectLimit = 10 * time.Second

// NewClient is the client for the daemon's own requests, see the package
// comment. connect bounds the TCP connection and then the TLS handshake. Share
// one: it keeps the connections.
func NewClient(connect time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: connect}).DialContext,
			TLSHandshakeTimeout: connect,
			DisableCompression:  true,
			ForceAttemptHTTP2:   true,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     30 * time.Second,
			// One HTTP/2 connection carries every request to a host. Without a ping,
			// one that died silently would fail each of them until TCP gives up.
			// And what it may send ahead of a slow reader waits in memory, by default
			// 4 MiB for each answer. There is no limit for the connection as a whole:
			// with one, enough stalled clients would hold up every other answer.
			HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second,
				MaxReceiveBufferPerStream: 1 << 20},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Limits bound one request to an upstream. Zero is no limit.
type Limits struct {
	// Head is from the start, connecting included, until the answer's headers.
	Head time.Duration
	// Idle is how long one read of the body may wait for bytes. Time the caller
	// spends between two reads, on a slow client for example, does not count.
	Idle time.Duration
}

// HeadError is an upstream that did not answer within Limits.Head.
type HeadError struct{ Limit time.Duration }

func (e *HeadError) Error() string { return "the upstream did not answer within " + seconds(e.Limit) }

// IdleError is an upstream that sent nothing for Limits.Idle.
type IdleError struct{ Limit time.Duration }

func (e *IdleError) Error() string { return "the upstream sent nothing for " + seconds(e.Limit) }

func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + " s"
}

// Do sends req through client's transport within l; of the client itself it
// uses nothing, so a redirect is always the answer. The caller closes the
// answer's body, which it may do from another goroutine to end a read. The error
// never holds the request's URL: a redirect's target carries a signature in its
// query.
func Do(client *http.Client, req *http.Request, l Limits) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	var head *time.Timer
	if l.Head > 0 {
		head = time.AfterFunc(l.Head, cancel)
	}
	// Not client.Do: it parses a redirect's Location even when it does not follow
	// it, and quotes one it cannot parse, signature and all, in its error.
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	resp, err := transport.RoundTrip(req.WithContext(ctx))
	// A Stop that comes too late means the context is cancelled, or about to be:
	// an answer that arrived in that moment has a body that will break.
	if head != nil && !head.Stop() {
		if err == nil {
			_ = resp.Body.Close()
		}
		cancel()
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, &HeadError{l.Head}
	}
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &body{ReadCloser: resp.Body, cancel: cancel, idle: l.Idle}
	return resp, nil
}

// body is an answer's body whose reads are each bounded.
type body struct {
	io.ReadCloser
	cancel context.CancelFunc
	idle   time.Duration
	timer  *time.Timer
	failed error
}

func (b *body) Read(p []byte) (int, error) {
	if b.failed != nil {
		return 0, b.failed
	}
	if b.idle <= 0 {
		return b.ReadCloser.Read(p)
	}
	if b.timer == nil {
		// Cancelling the request is what wakes a blocked read, on HTTP/1 and HTTP/2.
		b.timer = time.AfterFunc(b.idle, b.cancel)
	} else {
		b.timer.Reset(b.idle)
	}
	n, err := b.ReadCloser.Read(p)
	if !b.timer.Stop() {
		// Whatever this read returned, an end of the body included: the request is
		// cancelled, so nothing after it can be trusted.
		b.failed = &IdleError{b.idle}
		return 0, b.failed
	}
	return n, err
}

func (b *body) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

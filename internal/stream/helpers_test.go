package stream

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
)

// patience is what a test waits for something that must happen. A limit under
// test is far shorter, and what must not be cut stays far below the limit.
const patience = 20 * time.Second

// smallBuffers makes a client that stops reading noticeable after a few KiB.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		_ = c.(*net.TCPConn).SetWriteBuffer(16 * 1024)
	}
	return c, err
}

// serve runs h on a NewServer server and answers its address.
func serve(t *testing.T, limit time.Duration, h http.HandlerFunc) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(h, ServerOptions{WriteLimit: limit, Log: logging.Discard()})
	go func() { _ = server.Serve(smallBuffers{l}) }()
	t.Cleanup(func() { _ = server.Close() })
	return l.Addr().String()
}

// upstream is a plain net/http server that plays the platform.
func upstream(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func newClient(t *testing.T) *http.Client {
	t.Helper()
	c := NewClient(ConnectLimit)
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func request(t *testing.T, ctx context.Context, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func get(t *testing.T, client *http.Client, url string, l Limits) *http.Response {
	t.Helper()
	resp, err := Do(client, request(t, t.Context(), url), l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// raw sends text on a connection of its own and leaves the reading to the test.
func raw(t *testing.T, address, text string) (*net.TCPConn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.(*net.TCPConn).SetReadBuffer(16 * 1024)
	_ = c.SetDeadline(time.Now().Add(patience))
	if _, err := io.WriteString(c, text); err != nil {
		t.Fatal(err)
	}
	return c.(*net.TCPConn), bufio.NewReader(c)
}

// within is what c delivers before patience runs out.
func within[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(patience):
		t.Fatal("timed out waiting: " + what)
		panic("unreachable")
	}
}

// zeros is an endless body.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func flush(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }

package stream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// WriteLimit is how long a client may take to accept one chunk of an answer.
const WriteLimit = 10 * time.Minute

// ServerOptions adjust NewServer.
type ServerOptions struct {
	// WriteLimit replaces the constant WriteLimit, for tests.
	WriteLimit time.Duration
	// Log gets what net/http has to say, a handler's panic among it.
	Log *slog.Logger
}

// NewServer is a server for h whose answers behave as the package comment says.
func NewServer(h http.Handler, o ServerOptions) *http.Server {
	if o.WriteLimit <= 0 {
		o.WriteLimit = WriteLimit
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &http.Server{
		Handler:                      answering{h, o.WriteLimit},
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     slog.NewLogLogger(o.Log.Handler(), slog.LevelWarn),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
	}
}

type connKey struct{}

type answering struct {
	next  http.Handler
	limit time.Duration
}

func (h answering) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a := &answer{w: w, control: http.NewResponseController(w), limit: h.limit}
	// Until the handler returned, any close of the connection is a reset: an
	// Abort's, a panic's, a stopping server's, and the one net/http does by itself
	// the moment a write fails, before the handler hears of it.
	conn, _ := r.Context().Value(connKey{}).(interface{ SetLinger(int) error })
	if conn != nil {
		_ = conn.SetLinger(0)
	}
	whole := false
	defer func() {
		if !whole {
			// net/http flushes before it closes; that must not wait for the client.
			_ = a.control.SetWriteDeadline(time.Unix(1, 0))
		}
	}()
	h.next.ServeHTTP(a, r)
	if a.broken {
		return
	}
	a.send()
	a.extend()
	if conn != nil {
		_ = conn.SetLinger(-1)
	}
	whole = true
}

// StalledError is a client that took nothing for the write limit.
type StalledError struct{ Limit time.Duration }

func (e *StalledError) Error() string {
	if e.Limit >= time.Minute && e.Limit%time.Minute == 0 {
		return "the client read nothing for " + strconv.FormatInt(int64(e.Limit/time.Minute), 10) + " minutes"
	}
	return "the client read nothing for " + seconds(e.Limit)
}

// answer is the http.ResponseWriter of NewServer's handlers.
type answer struct {
	w       http.ResponseWriter
	control *http.ResponseController
	limit   time.Duration
	status  int
	sent    bool // status and headers went to net/http and cannot be taken back
	broken  bool // a write to the client failed
}

func (a *answer) Header() http.Header { return a.w.Header() }

// Unwrap is for http.ResponseController.
func (a *answer) Unwrap() http.ResponseWriter { return a.w }

func (a *answer) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		a.w.WriteHeader(status)
		return
	}
	if a.status == 0 {
		a.status = status
	}
}

func (a *answer) send() {
	if a.sent {
		return
	}
	a.sent = true
	if a.status == 0 {
		a.status = http.StatusOK
	}
	if h := a.w.Header(); len(h["Content-Type"]) == 0 {
		h["Content-Type"] = nil // present and empty: net/http neither guesses nor sends one
	}
	a.w.WriteHeader(a.status)
}

// extend fails only for a writer without a connection, which has no client to
// wait for.
func (a *answer) extend() { _ = a.control.SetWriteDeadline(time.Now().Add(a.limit)) }

func (a *answer) Write(p []byte) (int, error) {
	a.send()
	written := 0
	for {
		a.extend()
		n, err := a.w.Write(p[written:min(len(p), written+ChunkSize)])
		written += n
		if err != nil {
			return written, a.failed(err)
		}
		if written == len(p) {
			return written, nil
		}
	}
}

// FlushError is what http.ResponseController.Flush calls.
func (a *answer) FlushError() error {
	a.send()
	a.extend()
	if err := a.control.Flush(); err != nil {
		return a.failed(err)
	}
	return nil
}

// Flush implements http.Flusher.
func (a *answer) Flush() { _ = a.FlushError() }

func (a *answer) failed(err error) error {
	if errors.Is(err, http.ErrBodyNotAllowed) {
		return err // a 204 or 304 is whole without the body
	}
	a.broken = true
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return &StalledError{a.limit}
	}
	return err
}

func answerOf(w http.ResponseWriter) *answer {
	for {
		if a, ok := w.(*answer); ok {
			return a
		}
		wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			panic("stream: this http.ResponseWriter is not from a stream.NewServer server")
		}
		w = wrapper.Unwrap()
	}
}

// Rewind forgets the status and every header set so far, so that another answer
// can be given. It is false, and does nothing, once a byte was sent. w is from a
// NewServer server.
func Rewind(w http.ResponseWriter) bool {
	a := answerOf(w)
	if a.sent {
		return false
	}
	clear(a.w.Header())
	a.status = 0
	return true
}

// Abort ends the handler and resets the client's connection. It does not return.
func Abort() { panic(http.ErrAbortHandler) }

// Fail ends a request that went wrong: with a plain-text answer while nothing
// was sent, else with Abort. Return after it.
func Fail(w http.ResponseWriter, r *http.Request, status int, text string) {
	if !Rewind(w) {
		Abort()
	}
	Plain(w, r, status, text)
}

// Plain answers with text as text/plain, on HEAD with the headers alone.
func Plain(w http.ResponseWriter, r *http.Request, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, text)
	}
}

// Keep copies the first value of each named header that src has.
func Keep(dst, src http.Header, names ...string) {
	for _, name := range names {
		if values := src.Values(name); len(values) > 0 {
			dst.Set(name, values[0])
		}
	}
}

// Target is what a client asked for, byte for byte.
type Target struct {
	// Path is not decoded and not cleaned.
	Path string
	// Query is what follows the first "?", and HasQuery whether there was one.
	Query    string
	HasQuery bool
}

// RawTarget is r's target as it was sent. For the absolute form
// ("GET http://host/path") Path begins after the host; r.RequestURI still has
// the whole.
func RawTarget(r *http.Request) Target {
	path, query, hasQuery := strings.Cut(r.RequestURI, "?")
	if !strings.HasPrefix(path, "/") {
		if _, rest, absolute := strings.Cut(path, "://"); absolute {
			_, afterHost, _ := strings.Cut(rest, "/")
			path = "/" + afterHost
		}
	}
	return Target{path, query, hasQuery}
}

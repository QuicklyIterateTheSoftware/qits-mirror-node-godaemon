package githttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

var (
	errNotStarted = errors.New("cannot start git http-backend")
	errGone       = errors.New("the mirror is gone")
)

// clientError is a client that left, or did not send its request to the end.
type clientError struct{ err error }

func (e *clientError) Error() string { return e.err.Error() }
func (e *clientError) Unwrap() error { return e.err }

// overdue is a client that is still there and kept us waiting past a limit.
type overdue struct{ what string }

func (e *overdue) Error() string { return e.what }

// exchange is one request handed to one git http-backend.
type exchange struct {
	s                           *Server
	w                           http.ResponseWriter
	r                           *http.Request
	project, name, mirror, rest string

	clientsTurn atomic.Bool // git waits for the request, so its silence is not its own
}

func (e *exchange) pathInfo() string { return "/" + e.mirror + "/" + e.rest }

// run is nil when the answer is whole. When it returns, git and its children have
// ended and nothing uses the request or the answer any more.
func (e *exchange) run() error {
	patience := e.s.c.Patience
	ctx, cancel := context.WithCancelCause(e.r.Context())
	defer cancel(nil)
	defer context.AfterFunc(e.s.ctx, func() { cancel(errStopping) })()

	before, err := os.Open(e.dir()) // and kept open, so that no new mirror gets its inode
	if errors.Is(err, fs.ErrNotExist) {
		return errGone
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errNotStarted, err)
	}
	defer before.Close()
	cmd := exec.CommandContext(ctx, e.s.c.Git.Binary(),
		"-c", "http.receivepack=false", "-c", "uploadpack.allowFilter=true", "http-backend")
	cmd.Env = append(e.s.c.Git.Environment(), e.cgi()...)
	var complaint head
	cmd.Stderr = &complaint
	ended := gitstore.Whole(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("%w: %w", errNotStarted, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("%w: %w", errNotStarted, err)
	}
	if err := cmd.Start(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("%w: %w", errNotStarted, err)
	}

	silence := time.AfterFunc(patience, func() {
		if !e.clientsTurn.Load() {
			cancel(fmt.Errorf("git sent nothing for %s", patience))
		}
	})
	defer silence.Stop()
	// git may answer before it has read the request.
	_ = http.NewResponseController(e.w).EnableFullDuplex()
	fed := make(chan struct{})
	var unfed error // read it after fed
	go func() {
		defer close(fed)
		if unfed = e.feed(stdin, silence); unfed != nil {
			cancel(unfed) // before stdin is closed: git must not take what it got for the whole
		}
		_ = stdin.Close()
	}()
	uncut := e.cutWhenDone(ctx)

	status, unsent := e.relay(&patient{from: stdout, silence: silence, limit: patience})
	if unsent != nil {
		cancel(unsent)
	}
	silence.Reset(patience) // git has closed its output and may still not end
	_ = cmd.Wait()          // what it says is in the state, or in the cause
	ended()
	silence.Stop()
	broken := context.Cause(ctx) // what follows cannot break the answer any more
	// When the client has not sent all and git did not want it, net/http closes the
	// connection after the answer. Before that a moment for one that is just read:
	// the cut would then hit the connection's next request.
	grace := time.Second
	if broken != nil {
		grace = 0
	}
	select {
	case <-fed:
	case <-time.After(grace):
		_ = http.NewResponseController(e.w).SetReadDeadline(time.Unix(1, 0))
		<-fed
	}
	uncut()
	if broken != nil {
		// net/http ends the request's context at every failed read and write, so
		// the cause alone looks as if the client had left.
		var late *overdue
		if errors.As(unsent, &late) || errors.As(unfed, &late) {
			broken = late
		}
	}

	said := complaint.String()
	if said != "" {
		e.s.c.Log.Warn(fmt.Sprintf("git http-backend %s: %s", e.pathInfo(), strings.ReplaceAll(said, "\n", " ")))
	}
	switch {
	case broken != nil:
		return broken
	case !cmd.ProcessState.Success():
		return fmt.Errorf("git http-backend ended with %s", cmd.ProcessState)
	case status < 400 && strings.Contains("\n"+said, "\nfatal: "):
		// It writes a second status then, into the body, and exits with 0.
		return errors.New("git http-backend failed after its headers")
	case status < 400 && !e.unchanged(before):
		return errors.New("the mirror was removed or replaced meanwhile")
	}
	return nil
}

func (e *exchange) dir() string { return filepath.Join(e.s.c.DataDir, e.mirror) }

// unchanged says whether the mirror is still the one that was opened. Servable is
// asked too, because a mirror that cannot be renamed is deleted in its place; it is
// false before that begins.
func (e *exchange) unchanged(before *os.File) bool {
	was, err := before.Stat()
	if err != nil {
		return false
	}
	is, err := os.Stat(e.dir())
	mirror, held := e.s.c.Servable(e.project, e.name)
	return err == nil && os.SameFile(was, is) && held && mirror == e.mirror
}

// cgi is RFC 3875's variables plus git's own. No header but these four gets into
// git's environment.
func (e *exchange) cgi() []string {
	env := []string{
		"GIT_PROJECT_ROOT=" + e.s.c.DataDir,
		"GIT_HTTP_EXPORT_ALL=1",
		"PATH_INFO=" + e.pathInfo(),
		"REQUEST_METHOD=" + e.r.Method,
		"GATEWAY_INTERFACE=CGI/1.1",
		"SERVER_PROTOCOL=HTTP/1.1",
	}
	query := ""
	if e.r.Method == http.MethodGet {
		query = "service=" + uploadPack
	}
	env = append(env, "QUERY_STRING="+query)
	if host, _, err := net.SplitHostPort(e.r.RemoteAddr); err == nil {
		env = append(env, "REMOTE_ADDR="+host)
	}
	// Without a length git reads the body to its end.
	if e.r.ContentLength >= 0 {
		env = append(env, "CONTENT_LENGTH="+strconv.FormatInt(e.r.ContentLength, 10))
	}
	for _, header := range [][2]string{
		{"CONTENT_TYPE", "Content-Type"},
		{"HTTP_CONTENT_ENCODING", "Content-Encoding"}, // git inflates by itself
		{"GIT_PROTOCOL", "Git-Protocol"},
	} {
		if value := e.r.Header.Get(header[1]); strings.TrimSpace(value) != "" {
			env = append(env, header[0]+"="+value)
		}
	}
	return env
}

// feed hands the request's body to git. Its error is the client's; a git that
// stops reading has answered already.
func (e *exchange) feed(stdin io.Writer, silence *time.Timer) error {
	if e.r.Body == http.NoBody {
		return nil
	}
	control := http.NewResponseController(e.w)
	buffer := make([]byte, stream.ChunkSize)
	for {
		begun := time.Now()
		_ = control.SetReadDeadline(begun.Add(e.s.c.Patience))
		e.clientsTurn.Store(true)
		n, err := e.r.Body.Read(buffer)
		e.clientsTurn.Store(false)
		silence.Reset(e.s.c.Patience)
		if n > 0 {
			if _, err := stdin.Write(buffer[:n]); err != nil {
				return nil
			}
		}
		if err == io.EOF {
			return nil // net/http takes the deadline away and watches for the client's end
		}
		if errors.Is(err, os.ErrDeadlineExceeded) && time.Since(begun) >= e.s.c.Patience {
			return &overdue{fmt.Sprintf("the client sent nothing for %s", e.s.c.Patience)}
		}
		if err != nil {
			return &clientError{err}
		}
	}
}

// relay sends git's answer on and answers its status.
func (e *exchange) relay(out *patient) (status int, err error) {
	status, headers, body, err := readHead(out)
	if err != nil {
		return 0, err
	}
	for _, header := range headers {
		e.w.Header().Set(header[0], header[1])
	}
	e.w.Header().Del("Transfer-Encoding") // net/http's to say
	length := e.w.Header().Get("Content-Length")
	e.w.WriteHeader(status)
	sent, err := stream.Copy(e.w, body)
	var stalled *stream.StalledError
	var unwritten *stream.WriteError
	switch {
	// Sooner than that it is cutWhenDone's doing.
	case errors.As(err, &stalled) && time.Since(out.returned) >= stalled.Limit:
		return status, &overdue{stalled.Error()}
	case errors.As(err, &unwritten):
		return status, &clientError{err}
	case err != nil:
		return status, err
	}
	if length != "" && length != strconv.FormatInt(sent, 10) {
		return status, fmt.Errorf("git http-backend announced %s bytes and wrote %d", length, sent)
	}
	return status, nil
}

// cutWhenDone fails every write to the client once ctx is done, so that nothing
// waits for a client then. Call the function it returns before the answer is ended.
func (e *exchange) cutWhenDone(ctx context.Context) (uncut func()) {
	over, gone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		select {
		case <-over:
			return
		case <-ctx.Done():
		}
		// Again and again: a write that is just beginning sets its own deadline.
		for {
			_ = http.NewResponseController(e.w).SetWriteDeadline(time.Unix(1, 0))
			select {
			case <-over:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	return func() {
		close(over)
		<-gone
	}
}

// patient reads git's output. The clock of its silence runs only while somebody
// waits for it, not while a slow client is written to.
type patient struct {
	from     io.Reader
	silence  *time.Timer
	limit    time.Duration
	returned time.Time // the end of the last Read, so the begin of a write
}

func (p *patient) Read(b []byte) (int, error) {
	p.silence.Reset(p.limit)
	n, err := p.from.Read(b)
	p.silence.Stop()
	p.returned = time.Now()
	return n, err
}

// head keeps the first 8 KiB of what is written to it.
type head struct {
	mu   sync.Mutex // an output that stays open is still copied after Wait
	kept []byte
}

func (h *head) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kept = append(h.kept, p[:min(len(p), 8192-len(h.kept))]...)
	return len(p), nil
}

func (h *head) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(h.kept), "�"))
}

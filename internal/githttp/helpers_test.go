package githttp

import (
	"bufio"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	wait       = 30 * time.Second // for what must happen
	project    = "p-1"
	advertised = "/git/p-1/alpha.git/info/refs?service=git-upload-pack"
	packs      = "/git/p-1/alpha/git-upload-pack"
	// uploadHead begins a POST; a length or an encoding follows.
	uploadHead = "POST " + packs + " HTTP/1.1\r\nHost: x\r\nContent-Type: application/x-git-upload-pack-request\r\n"
	lsRefs     = "0014command=ls-refs\n00010000"
)

// world is a Server with the one mirror p-1/alpha, whose project's slug is demo.
type world struct {
	*testing.T
	s       *Server
	addr    string
	data    string
	control string // a directory that a script finds in $CONTROL
	log     standin.Log
	gone    chan struct{} // closed: the listing no longer names the mirror
}

type options struct {
	git                  string // the real one when ""
	patience, writeLimit time.Duration
}

func newWorld(t *testing.T, o options) *world {
	if o.git == "" {
		o.git = "git"
	}
	w := &world{T: t, data: t.TempDir(), control: t.TempDir(), gone: make(chan struct{})}
	standin.Commit(t, standin.Bare(t, w.mirror()), "refs/heads/main", "first")
	servable := func(p, name string) (string, bool) {
		select {
		case <-w.gone:
			return "", false
		default:
		}
		_, err := os.Stat(filepath.Join(w.mirror(), "HEAD"))
		return "p-1/alpha.git", err == nil && (p == project || p == "demo") && name == "alpha"
	}
	runner := gitstore.NewRunner(o.git, append(standin.GitEnv(t.TempDir()), "CONTROL="+w.control), time.Minute)
	s, err := New(Config{DataDir: w.data, Servable: servable, Git: runner, Log: w.log.Logger(), Patience: o.patience})
	if err != nil {
		t.Fatal(err)
	}
	w.s = s
	w.addr = serve(t, s, o.writeLimit, w.log.Logger())
	t.Cleanup(func() {
		if !s.Stop(wait) {
			t.Error("the server does not stop")
		}
	})
	return w
}

func (w *world) mirror() string { return filepath.Join(w.data, project, "alpha.git") }

func (w *world) url() string { return "http://" + w.addr + "/git/p-1/alpha.git" }

// put and has are for a script's $CONTROL.
func (w *world) put(name string) {
	w.Helper()
	if err := os.WriteFile(filepath.Join(w.control, name), nil, 0o600); err != nil {
		w.Fatal(err)
	}
}

func (w *world) has(name string) bool {
	_, err := os.Stat(filepath.Join(w.control, name))
	return err == nil
}

// lines are what scripts wrote into a file, one word each.
func (w *world) lines(name string) []string {
	raw, _ := os.ReadFile(filepath.Join(w.control, name))
	return strings.Fields(string(raw))
}

// raw sends text on a connection of its own.
func (w *world) raw(text string) *client {
	w.Helper()
	c, err := net.Dial("tcp", w.addr)
	if err != nil {
		w.Fatal(err)
	}
	w.Cleanup(func() { _ = c.Close() })
	_ = c.(*net.TCPConn).SetReadBuffer(16 * 1024)
	_ = c.SetDeadline(time.Now().Add(wait))
	cl := &client{w.T, c.(*net.TCPConn), bufio.NewReader(c)}
	cl.send(text)
	return cl
}

func (w *world) post(body, headers string) *client {
	w.Helper()
	return w.raw(uploadHead + headers + "Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body)
}

func (w *world) get(target string) *client {
	w.Helper()
	return w.raw("GET " + target + " HTTP/1.1\r\nHost: x\r\n\r\n")
}

type client struct {
	t    *testing.T
	conn *net.TCPConn
	in   *bufio.Reader
}

func (c *client) send(text string) {
	c.t.Helper()
	if _, err := io.WriteString(c.conn, text); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) head() *http.Response {
	c.t.Helper()
	resp, err := http.ReadResponse(c.in, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp
}

// want expects a whole answer.
func (c *client) want(status int, body string) *http.Response {
	c.t.Helper()
	resp := c.head()
	got, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status || string(got) != body {
		c.t.Fatalf("%d %.300q %v, want %d %q", resp.StatusCode, got, err, status, body)
	}
	return resp
}

// wantReset reads to the end, which must be a reset, and answers what came before.
func (c *client) wantReset() string {
	c.t.Helper()
	got, err := io.ReadAll(c.in)
	if !errors.Is(err, syscall.ECONNRESET) {
		c.t.Fatalf("after %.300q the connection ended in %v, not in a reset", got, err)
	}
	return string(got)
}

// smallBuffers makes a client that stops reading noticeable after a few KiB.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		_ = c.(*net.TCPConn).SetWriteBuffer(16 * 1024)
	}
	return c, err
}

// asInit makes this process what the daemon is in its container, the parent of
// every orphan below it, so that a process that nobody reaps stays as a zombie.
func asInit(t *testing.T) {
	const setChildSubreaper = 36
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, setChildSubreaper, 1, 0); errno != 0 {
		t.Fatal(errno)
	}
}

// family starts a child and a grandchild that hold the output open.
const family = `
(sleep 60 & echo $! >> "$CONTROL/pids"; wait) &
echo $! >> "$CONTROL/pids"; echo $$ >> "$CONTROL/pids"
`

// wantGone waits until none of the count processes of family is left.
func (w *world) wantGone(count int) {
	w.Helper()
	ids := w.lines("pids")
	if len(ids) != count {
		w.Fatalf("%d processes, not %d", len(ids), count)
	}
	for _, id := range ids {
		pid, _ := strconv.Atoi(id)
		standin.Await(w, "the end of process "+id, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH })
	}
}

func (w *world) family(count int) {
	w.Helper()
	standin.Await(w, "the script's processes", func() bool { return len(w.lines("pids")) == count })
}

func serve(t *testing.T, h http.Handler, limit time.Duration, log *slog.Logger) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := stream.NewServer(h, stream.ServerOptions{WriteLimit: limit, Log: log})
	go func() { _ = server.Serve(smallBuffers{l}) }()
	t.Cleanup(func() { _ = server.Close() })
	return l.Addr().String()
}

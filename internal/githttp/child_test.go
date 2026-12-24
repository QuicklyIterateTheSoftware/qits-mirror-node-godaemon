package githttp

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// A git that fails is an error answer until the first byte was sent. Everything
// after that, its exit code included, is a reset. Java ended the answer cleanly.
func TestAGitThatFailsNeverLeavesAWholeAnswer(t *testing.T) {
	const head = `printf 'A: b\r\n\r\n'; `
	for script, want := range map[string]string{
		"exit 0":                         "",
		"exit 3":                         "",
		"kill -9 $$":                     "",
		head + "exit 1":                  "",
		head + "kill -9 $$":              "",
		head + "printf part; exit 1":     "part",
		head + "printf part; kill -9 $$": "part",
		head + "printf part; echo 'fatal: x' >&2":           "part",
		"printf 'Content-Length: 9\\r\\n\\r\\npart'":        "part",
		"printf 'Content-Length: 9\\r\\n\\r\\n'":            "",
		head + "printf 'Status: 500 x\\r\\n\\r\\n'; exit 1": "Status: 500 x",
	} {
		w := newWorld(t, options{git: standin.Script(t, "cat > /dev/null\n"+script)})
		c := w.post("0000", "")
		if want == "" {
			if !c.want(500, failed).Close {
				t.Error(script, "the connection stays")
			}
		} else if got := c.wantReset(); !strings.HasPrefix(got, "HTTP/1.1 200 OK\r\n") || !strings.Contains(got, want) {
			t.Errorf("%s: %q", script, got)
		}
		if w.log.Count(" ended early: ") != 1 || w.log.Count("served ") != 0 {
			t.Error(script, w.log.String())
		}
	}
	// HTTP/1.0 has no other end than the connection's.
	w := newWorld(t, options{git: standin.Script(t, head+"printf part; exit 1")})
	w.raw("GET " + advertised + " HTTP/1.0\r\n\r\n").wantReset()

	w = newWorld(t, options{git: "/nowhere/git"})
	w.get(advertised).want(500, "the mirror could not run git\n")
	if w.log.Count("cannot start git http-backend: ") != 1 {
		t.Error(w.log.String())
	}
}

// But for the ones marked, each was sent through the Java server as well.
func TestTheHeaderBlock(t *testing.T) {
	long := strings.Repeat("a", 60000)
	for _, c := range []struct {
		block  string
		status int
		header string // what X has
		body   string
	}{
		{`X: a\r\n\r\nhello`, 200, "a", "hello"},
		{`X: a\n\nhello`, 200, "a", "hello"},
		{`X: a\n\r\nhello`, 200, "a", "hello"},
		{`X: a\r\nx:  b \r\n\r\nhello`, 200, "b", "hello"},
		{`junk\r\nX: a\r\n: b\r\n\r\nhello`, 200, "a", "hello"},
		{`Status: 404 Not Found\r\nX: a\r\n\r\ngone`, 404, "a", "gone"},
		{`status:503\r\n\r\ngone`, 503, "", "gone"},
		{`Content-Length: 5\r\n\r\nhello`, 200, "", "hello"},
		{`Transfer-Encoding: gzip\r\n\r\nhello`, 200, "", "hello"},
		{`X: a\r\n\r\n`, 200, "a", ""},
		{`X: ` + long + `\r\n\r\nhello`, 200, long, "hello"},
		{`X: ` + long + `\r\nY: ` + long + `\r\n\r\nhello`, 500, "", failed},
		{`X: ` + long + long + `\r\n\r\nhello`, 500, "", failed},
		{`Status: abc\r\n\r\nx`, 500, "", failed},
		{`Status:\r\n\r\nx`, 500, "", failed},
		{`Status: 1000 x\r\n\r\nx`, 500, "", failed}, // Java sent it
		{`Status: 99 x\r\n\r\nx`, 500, "", failed},   // Java sent it
		{`Status: 100 x\r\n\r\nx`, 500, "", failed},  // Java sent it
		{`X: a\r\nhello`, 500, "", failed},
		{`\r\nhello`, 500, "", failed},
		{`\n\nhello`, 500, "", failed}, // Java sent it
		{`X Y: a\r\n\r\nhello`, 500, "", failed},
		{`hello`, 500, "", failed},
	} {
		w := newWorld(t, options{git: standin.Script(t, "cat <<'END' | tr -d '\\n' > \"$CONTROL/f\"\n"+c.block+"\nEND\nprintf \"$(cat \"$CONTROL/f\")\"\n")})
		resp := w.get(advertised).want(c.status, c.body)
		if got := resp.Header.Get("X"); got != c.header {
			t.Errorf("%.60s: %.60q", c.block, got)
		}
	}
	// One that comes byte by byte.
	w := newWorld(t, options{git: standin.Script(t, `for c in X : ' ' a '\r' '\n' '\r' '\n' o k; do printf "$c"; sleep 0.02; done`)})
	if resp := w.get(advertised).want(200, "ok"); resp.Header.Get("X") != "a" {
		t.Error(resp.Header)
	}
}

const endless = family + `printf 'A: b\r\n\r\n'; while :; do echo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; done`

func TestAClientThatLeavesEndsGitAndAllItsChildren(t *testing.T) {
	asInit(t)
	for name, script := range map[string]string{
		"while git is silent":           family + "cat > /dev/null; wait",
		"while git writes":              endless,
		"while git ignores the signal":  "trap '' TERM" + family + "wait; sleep 60",
		"while git takes no request":    family + "wait",
		"after git closed its answer":   family + "printf 'A: b\r\n\r\n'; exec >&-; wait",
		"while its children still work": family + "printf 'A: b\r\n\r\npart'; exit 0",
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, options{git: standin.Script(t, script)})
			c := w.post("0000", "")
			w.family(3)
			time.Sleep(100 * time.Millisecond)
			_ = c.conn.Close()
			w.wantGone(3)
			if !w.s.Stop(wait) || w.log.Count("ended early") != 0 || w.log.Count("served") != 0 {
				t.Error(w.log.String())
			}
		})
	}
}

func TestAClientThatReadsNothingIsCut(t *testing.T) {
	asInit(t)
	w := newWorld(t, options{git: standin.Script(t, endless), writeLimit: time.Second})
	c := w.get(advertised)
	standin.Await(t, "the cut", func() bool { return w.log.Count("ended early: the client read nothing for 1 s") == 1 })
	w.wantGone(3)
	c.wantReset()
}

// A client that reads slowly, but reads, is served for longer than either limit.
func TestASlowClientIsServed(t *testing.T) {
	w := newWorld(t, options{writeLimit: 5 * time.Second, patience: 500 * time.Millisecond,
		git: standin.Script(t, `printf 'A: b\r\n\r\n'; head -c 1000000 /dev/zero`)})
	c := w.post("0000", "")
	body := c.head().Body
	time.Sleep(1500 * time.Millisecond)
	if n, err := io.Copy(io.Discard, body); n != 1000000 || err != nil {
		t.Error(n, err, w.log.String())
	}
}

// Nor does a limit count for the whole of an answer.
func TestASlowGitIsWaitedFor(t *testing.T) {
	w := newWorld(t, options{patience: time.Second,
		git: standin.Script(t, `cat > /dev/null; printf 'A: b\r\n\r\n'; for i in 1 2 3 4 5 6 7 8 9; do sleep 0.2; printf $i; done`)})
	w.post("0000", "").want(200, "123456789")
}

func TestAGitThatHangsIsEnded(t *testing.T) {
	asInit(t)
	for name, c := range map[string]struct{ script, sent string }{
		"before its headers":    {family + "wait", ""},
		"after its headers":     {family + "printf 'A: b\r\n\r\n'; wait", ""},
		"in its answer":         {family + "printf 'A: b\r\n\r\npart'; wait", "part"},
		"after its answer":      {"printf 'A: b\r\n\r\npart'; exec >&- 2>&-" + family + "wait", "part"},
		"with a child that has": {family + "printf 'A: b\r\n\r\npart'; exit 0", "part"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, options{git: standin.Script(t, c.script), patience: time.Second})
			// More than a pipe holds, so that git's silence also blocks the request.
			client := w.raw(uploadHead + "Content-Length: 300000\r\n\r\n")
			go func() { _, _ = client.conn.Write(make([]byte, 300000)) }()
			if c.sent == "" {
				client.want(500, failed)
			} else if got := client.wantReset(); !strings.Contains(got, c.sent) {
				t.Errorf("%q", got)
			}
			w.wantGone(3)
			// And one without a body, which starts no clock of its own.
			if client := w.get(advertised); c.sent == "" {
				client.want(500, failed)
			} else {
				client.wantReset()
			}
			w.wantGone(6)
			if w.log.Count("ended early: git sent nothing for 1s") != 2 {
				t.Error(w.log.String())
			}
		})
	}
}

// A git that answers before it has read the request, as it does when it refuses.
func TestAnEarlyAnswerArrives(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `printf 'Status: 403 Forbidden\r\n\r\nno'`)})
	w.raw(uploadHead+"Content-Length: 9000000\r\n\r\npart").want(403, "no")
	w.raw(uploadHead+"Transfer-Encoding: chunked\r\n\r\n4\r\npart\r\n").want(403, "no")
}

func TestAStopResetsWhatRunsAndRefusesWhatWaits(t *testing.T) {
	asInit(t)
	w := newWorld(t, options{git: standin.Script(t, `
case $PATH_INFO in */info/refs) `+endless+`;; esac
`+family+"wait")})
	// One whose client reads nothing, and seven that git has not answered yet.
	stalled := w.get(advertised)
	w.family(3)
	var silent []*client
	for i := range MaxExchanges - 1 {
		if i == 0 {
			silent = append(silent, w.raw(uploadHead+"Content-Length: 9\r\n\r\npart"))
		} else {
			silent = append(silent, w.post("0000", ""))
		}
		w.family(3 * (i + 2))
	}
	waiting := w.post("0000", "")
	time.Sleep(300 * time.Millisecond) // the first one's buffers are full
	begun := time.Now()
	if !w.s.Stop(wait) {
		t.Fatal("it does not stop")
	}
	if took := time.Since(begun); took > 10*time.Second {
		t.Error("the stop took", took)
	}
	w.wantGone(3 * MaxExchanges)
	stalled.wantReset()
	for _, c := range append(silent, waiting, w.get(advertised)) {
		c.want(http.StatusServiceUnavailable, "the mirror is stopping\n")
	}
	if !w.s.Stop(0) && !w.s.Stop(wait) {
		t.Error("a second stop fails")
	}
}

func TestAStopDoesNotWaitLongerThanItsLimit(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `trap '' TERM; touch "$CONTROL/begun"; while :; do sleep 0.05; done`)})
	w.get(advertised)
	standin.Await(t, "git", func() bool { return w.has("begun") })
	if w.s.Stop(100 * time.Millisecond) {
		t.Error("it says that a git has ended which ignores the signal")
	}
}

func TestWhatGitSaysIsLogged(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `cat > /dev/null; printf 'A: b\r\n\r\n'; echo "warning: one" >&2; echo two >&2; head -c 100000 /dev/zero >&2`)})
	w.post("0000", "").want(200, "")
	standin.Await(t, "the log", func() bool { return w.log.Count("served /p-1/alpha.git/git-upload-pack in ") == 1 })
	if w.log.Count("git http-backend /p-1/alpha.git/git-upload-pack: warning: one two ") != 1 || len(w.log.String()) > 40000 {
		t.Error(len(w.log.String()))
	}
}

func TestNoFilesOrGoroutinesAreLeft(t *testing.T) {
	w := newWorld(t, options{})
	files := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	w.get(advertised).head()
	before := files()
	for range 20 {
		c := w.get(advertised)
		c.head()
		_ = c.conn.Close()
	}
	standin.Await(t, "the files to be closed", func() bool { return files() <= before+2 })
}

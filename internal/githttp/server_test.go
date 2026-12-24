package githttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

const (
	refusedPath = "this mirror serves /git/, /artifacts/, /npm/npmjs/, /ready and /live, and nothing else\n"
	readOnly    = "this mirror is read-only: only git-upload-pack is served\n"
	failed      = "git http-backend failed\n"
)

// Every target here was sent to the Java server too, and answered alike but for
// the queries, see the README.
func TestOnlyTheTwoRequestsOfAnUploadPackAreServed(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `touch "$CONTROL/ran"`)})
	const query = "?service=git-upload-pack"
	for _, c := range []struct {
		method, target string
		status         int
		body           string
	}{
		{"GET", "/git/p-1/alpha.git/info/refs?service=git-receive-pack", 403, readOnly},
		{"POST", "/git/p-1/alpha.git/git-receive-pack", 403, readOnly},
		{"POST", "/git/p-1/unknown/git-receive-pack", 403, readOnly},
		{"GET", "/git/p-1/alpha.git/info/refs", 403, readOnly},
		{"GET", advertised + "&service=git-receive-pack", 403, readOnly},
		{"GET", "/git/p-1/alpha.git/info/refs?service=git-receive-pack&service=git-upload-pack", 403, readOnly},
		{"GET", advertised + "&x=%zz", 403, readOnly},
		{"GET", advertised + "#x", 403, readOnly},
		{"HEAD", advertised, 403, ""},
		{"PUT", advertised, 403, readOnly},
		{"POST", advertised, 403, readOnly},
		{"GET", packs, 403, readOnly},
		{"GET", "/git/p-1/alpha.git/HEAD", 403, readOnly},
		{"GET", "/git/p-1/alpha.git/objects/info/packs", 403, readOnly},
		{"GET", "/git/p-1/alpha.git/info/refs/" + query, 403, readOnly},
		{"GET", "/git/p-1/alpha.git//info/refs" + query, 403, readOnly},
		{"GET", "/git/p-1//alpha.git/info/refs" + query, 403, refusedPath},
		{"GET", "/git/p-1/../p-1/alpha.git/info/refs" + query, 403, readOnly},
		{"GET", "/git//p-1/alpha.git/info/refs" + query, 403, refusedPath},
		{"GET", "//git/p-1/alpha.git/info/refs" + query, 403, refusedPath},
		{"GET", "/git/p-1%2falpha.git/info/refs" + query, 403, readOnly},
		{"GET", "/git/p-1/alpha.git", 403, refusedPath},
		{"GET", "/git/p-1/../info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/../alpha/info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/p-1/%2e%2e/info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/p-1/%61lpha/info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/p-1/a%2f..%2falpha/info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/p-1/.git/info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/p-1/.alpha.git.clone/info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/p-1/" + strings.Repeat("a", 201) + "/info/refs" + query, 404, "no such repository\n"},
		{"GET", "/git/p-1/unknown.git/info/refs" + query, 404, "this mirror does not hold p-1/unknown\n"},
		{"POST", "/git/p-2/alpha/git-upload-pack", 404, "this mirror does not hold p-2/alpha\n"},
	} {
		c1 := w.raw(c.method + " " + c.target + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
		req, _ := http.NewRequest(c.method, "http://x/", nil)
		resp, err := http.ReadResponse(c1.in, req)
		if err != nil {
			t.Fatal(c.target, err)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != c.status || string(body) != c.body || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%s %s: %d %q %v", c.method, c.target, resp.StatusCode, body, err)
		}
	}
	if w.has("ran") {
		t.Error("a refused request started git")
	}
}

func TestEveryKindOfFetchWorksAndAPushDoesNot(t *testing.T) {
	w := newWorld(t, options{})
	for _, n := range []string{"second", "third", "fourth"} {
		standin.Commit(t, w.mirror(), "refs/heads/main", n)
	}
	head := standin.Git(t, w.mirror(), "rev-parse", "main")
	for _, v := range []string{"0", "1", "2"} {
		git := func(dir string, args ...string) string {
			t.Helper()
			return standin.Git(t, dir, append([]string{"-c", "protocol.version=" + v}, args...)...)
		}
		dir := t.TempDir()
		full, shallow, partial := filepath.Join(dir, "full"), filepath.Join(dir, "shallow"), filepath.Join(dir, "partial")
		git("", "clone", "--quiet", w.url(), full)
		if got := git(full, "rev-parse", "HEAD"); got != head {
			t.Error(v, got)
		}
		git(full, "fsck", "--strict")
		git("", "clone", "--quiet", "--depth", "1", "http://"+w.addr+"/git/demo/alpha", shallow)
		git(shallow, "fetch", "--quiet", "--deepen", "1")
		if got := git(shallow, "rev-list", "--count", "HEAD"); got != "2" {
			t.Error(v, got)
		}
		git(shallow, "fetch", "--quiet", "--unshallow")
		if got := git(shallow, "rev-list", "--count", "HEAD"); got != "4" {
			t.Error(v, got)
		}
		git("", "clone", "--quiet", "--bare", "--filter=blob:none", w.url(), partial)
		if got := git(partial, "rev-list", "--objects", "--missing=print", "HEAD"); !strings.Contains(got, "?") {
			t.Error(v, "the filter was not heeded")
		}
		git(full, "commit", "--quiet", "--allow-empty", "-m", "mine")
		if out, err := standin.TryGit(t, full, "push", "origin", "HEAD:refs/heads/mine"); err == nil || !strings.Contains(out, strings.TrimSpace(readOnly)) {
			t.Error(v, out, err)
		}
	}
	// git's own words reach the client although the answer ends in a reset.
	out, err := standin.TryGit(t, w.mirror(), "-c", "protocol.version=2", "fetch", w.url(), strings.Repeat("1", 40))
	if err == nil || !strings.Contains(out, "not our ref") {
		t.Error(out, err)
	}
}

func zipped(text string) string {
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	_, _ = io.WriteString(z, text)
	_ = z.Close()
	return out.String()
}

func chunked(text string, size int) string {
	var out strings.Builder
	for len(text) > 0 {
		n := min(size, len(text))
		fmt.Fprintf(&out, "%x\r\n%s\r\n", n, text[:n])
		text = text[n:]
	}
	return out.String() + "0\r\n\r\n"
}

func TestARequestBodyMayBeGzippedChunkedOrBoth(t *testing.T) {
	w := newWorld(t, options{})
	head := standin.Git(t, w.mirror(), "rev-parse", "main")
	want := "0032" + head + " HEAD\n003d" + head + " refs/heads/main\n0000"
	const v2, zip, chunks = "Git-Protocol: version=2\r\n", "Content-Encoding: gzip\r\n", "Transfer-Encoding: chunked\r\n\r\n"
	w.post(lsRefs, v2).want(200, want)
	w.post(zipped(lsRefs), v2+zip).want(200, want)
	w.raw(uploadHead+v2+chunks+chunked(lsRefs, 5)).want(200, want)
	w.raw(uploadHead+v2+zip+chunks+chunked(zipped(lsRefs), 5)).want(200, want)
	// One that arrives slowly, on a connection that serves another request then.
	slow := w.raw(uploadHead + v2 + chunks)
	for i := range lsRefs {
		slow.send("1\r\n" + lsRefs[i:i+1] + "\r\n")
		time.Sleep(2 * time.Millisecond)
	}
	slow.send("0\r\n\r\n")
	slow.want(200, want)
	slow.send("GET /git/ HTTP/1.1\r\nHost: x\r\n\r\n")
	slow.want(403, refusedPath)
	// git calls a broken one an error, in a second header block, and exits with 0.
	w.post(zipped(lsRefs)[:30], v2+zip).want(500, failed)
	w.post(lsRefs, v2+zip).want(500, failed)
}

func TestARequestThatBreaksOffIsNeverAnswered(t *testing.T) {
	w := newWorld(t, options{patience: time.Second, git: standin.Script(t, `printf 'A: b\r\n\r\n'; cat; touch "$CONTROL/took-it-for-whole"`)})
	for _, body := range []string{
		"Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\nzz\r\n", // no chunk
		"Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n",       // and then silence
		"Content-Length: 9\r\n\r\nhello",
	} {
		c := w.raw(uploadHead + body)
		if got := c.wantReset(); !strings.HasSuffix(got, "hello\r\n") && got != "" {
			t.Errorf("%q", got)
		}
	}
	if w.log.Count("the client sent nothing for 1s") != 2 {
		t.Error(w.log.String())
	}
	if w.has("took-it-for-whole") {
		t.Error("git got the part as the whole")
	}
}

// Its last byte came long after git had begun to wait, so git's clock is ahead.
func TestAClientThatStopsSendingIsNotTakenForASilentGit(t *testing.T) {
	w := newWorld(t, options{patience: time.Second, git: standin.Script(t, "sleep 0.6; cat > /dev/null; exit 1")})
	w.raw(uploadHead + "Content-Length: 99999\r\n\r\n" + strings.Repeat("x", 65536+1000)).wantReset()
	if w.log.Count("the client sent nothing for 1s") != 1 {
		t.Error(w.log.String())
	}
}

// The same limit for the body of a request that is refused.
func TestARefusalDoesNotWaitForeverForTheBody(t *testing.T) {
	w := newWorld(t, options{patience: 300 * time.Millisecond})
	c := w.raw("POST /git/p-1/alpha/git-receive-pack HTTP/1.1\r\nHost: x\r\nContent-Length: 9\r\n\r\nhello")
	c.want(403, readOnly)
}

func TestTheProtocolHeaderReachesGitAndNoOtherDoes(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `
printf 'X: y\r\n\r\n'
echo "$GIT_PROTOCOL|$QUERY_STRING|$PATH_INFO|$GIT_PROJECT_ROOT|$REQUEST_METHOD|$CONTENT_TYPE|$CONTENT_LENGTH|$HTTP_CONTENT_ENCODING|$REMOTE_ADDR"
echo "${HTTP_PROXY-none}|${HTTP_HOST-none}|${HTTP_X_EVIL-none}|${GIT_DIR-none}|${REMOTE_USER-none}|$*"
cat`)})
	const args = "-c http.receivepack=false -c uploadpack.allowFilter=true http-backend\n"
	resp := w.raw("GET " + advertised + "&a=;id HTTP/1.1\r\nHost: x\r\n\r\n")
	resp.want(403, readOnly)
	smuggled := "Git-Protocol: version=2\r\nProxy: http://evil\r\nX-Evil: x\r\nGit-Dir: /\r\nRemote-User: root\r\n" +
		"Path-Info: /etc\r\nGIT_PROJECT_ROOT: /\r\nQuery-String: x\r\nGit-Protocol: version=9\r\n"
	w.raw("GET "+advertised+"&a=b HTTP/1.1\r\nHost: x\r\n"+smuggled+"\r\n").want(200,
		"version=2|service=git-upload-pack|/p-1/alpha.git/info/refs|"+w.data+"|GET||0||127.0.0.1\nnone|none|none|none|none|"+args)
	w.post("hello", smuggled+"Content-Encoding: x-gzip\r\n").want(200,
		"version=2||/p-1/alpha.git/git-upload-pack|"+w.data+"|POST|application/x-git-upload-pack-request|5|x-gzip|127.0.0.1\nnone|none|none|none|none|"+args+"hello")
	w.raw(uploadHead+"Git-Protocol:  \r\nTransfer-Encoding: chunked\r\n\r\n"+chunked("hello", 2)).want(200,
		"||/p-1/alpha.git/git-upload-pack|"+w.data+"|POST|application/x-git-upload-pack-request|||127.0.0.1\nnone|none|none|none|none|"+args+"hello")
}

func TestTheNinthWaitsAndIsServed(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `
echo x >> "$CONTROL/begun"
while [ ! -e "$CONTROL/go" ]; do sleep 0.02; done
printf 'A: b\r\n\r\ndone'`)})
	var clients []*client
	for range MaxExchanges {
		clients = append(clients, w.get(advertised))
	}
	standin.Await(t, "eight gits", func() bool { return len(w.lines("begun")) == MaxExchanges })
	ninth, leaves := w.get(advertised), w.post("0000", "")
	time.Sleep(300 * time.Millisecond)
	if n := len(w.lines("begun")); n != 8 {
		t.Fatal(n, "gits at once")
	}
	// Refusals need no turn.
	w.get("/git/p-1/unknown/info/refs?service=git-upload-pack").want(404, "this mirror does not hold p-1/unknown\n")
	_ = leaves.conn.Close()
	w.put("go")
	for _, c := range append(clients, ninth) {
		c.want(200, "done")
	}
}

func TestAWaitingClientThatLeavesStartsNoGit(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `echo x >> "$CONTROL/begun"; sleep 60`)})
	for range MaxExchanges {
		w.get(advertised)
	}
	standin.Await(t, "eight gits", func() bool { return len(w.lines("begun")) == MaxExchanges })
	_ = w.get(advertised).conn.Close()
	time.Sleep(200 * time.Millisecond)
	if !w.s.Stop(wait) || len(w.lines("begun")) != MaxExchanges {
		t.Error(w.lines("begun"))
	}
}

// big puts size random bytes on main, which no pack makes smaller.
func (w *world) big(size int) {
	w.Helper()
	content := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(content)
	standin.CommitFile(w, w.mirror(), "refs/heads/main", "big", content)
}

func (w *world) wantMain() string {
	head := standin.Git(w, w.mirror(), "rev-parse", "main")
	want := "want " + head + " side-band-64k ofs-delta no-progress\n"
	return fmt.Sprintf("%04x%s00000009done\n", 4+len(want), want)
}

func TestAMirrorThatIsRemovedOrReplacedMeanwhileResetsTheClient(t *testing.T) {
	aside := func(w *world) {
		if err := os.Rename(w.mirror(), filepath.Join(w.data, project, ".alpha.git.clone")); err != nil {
			w.Fatal(err)
		}
	}
	for name, change := range map[string]func(*world){
		"removed": func(w *world) { aside(w); _ = os.RemoveAll(filepath.Join(w.data, project, ".alpha.git.clone")) },
		"replaced": func(w *world) {
			aside(w)
			standin.Commit(w, standin.Bare(w, w.mirror()), "refs/heads/main", "another")
		},
		"being removed in its place": func(w *world) { close(w.gone) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, options{})
			w.big(1 << 20)
			c := w.post(w.wantMain(), "")
			if resp := c.head(); resp.StatusCode != 200 {
				t.Fatal(resp.Status)
			}
			change(w)
			c.wantReset()
		})
		// What a removed mirror's git may answer: no refs, which is a whole answer to
		// a client that knows no better, and exit code 0.
		t.Run(name+" before the first byte", func(t *testing.T) {
			w := newWorld(t, options{git: standin.Script(t, `
touch "$CONTROL/begun"
while [ ! -e "$CONTROL/go" ]; do sleep 0.02; done
printf 'A: b\r\n\r\n'; [ -e "$CONTROL/empty" ] || printf 0000`)})
			c := w.get(advertised)
			standin.Await(t, "git", func() bool { return w.has("begun") })
			change(w)
			w.put("go")
			if got := c.wantReset(); !strings.Contains(got, "\r\n0000\r\n") {
				t.Errorf("%q", got)
			}
		})
	}
}

func TestAMirrorThatIsGoneWhenItsTurnComesIsNotHeld(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `
echo x >> "$CONTROL/begun"
while [ ! -e "$CONTROL/go" ]; do sleep 0.02; done
printf 'A: b\r\n\r\n'`)})
	for range MaxExchanges {
		w.get(advertised)
	}
	standin.Await(t, "eight gits", func() bool { return len(w.lines("begun")) == MaxExchanges })
	c := w.get(advertised)
	time.Sleep(200 * time.Millisecond)
	if err := os.RemoveAll(w.mirror()); err != nil {
		t.Fatal(err)
	}
	w.put("go")
	c.want(404, "this mirror does not hold p-1/alpha\n")
}

// What 200 MB cost must be far below 200 MB, in both directions.
func TestALargeAnswerAndALargeRequestAreNotHeldInMemory(t *testing.T) {
	w := newWorld(t, options{git: standin.Script(t, `
printf 'A: b\r\n\r\n'
wc -c
head -c 200000000 /dev/zero`)})
	runtime.GC()
	peak := make(chan uint64)
	done, stop := context.WithCancel(t.Context())
	go func() {
		var most uint64
		for done.Err() == nil {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			most = max(most, m.HeapAlloc)
			time.Sleep(20 * time.Millisecond)
		}
		peak <- most
	}()
	resp, err := http.Post("http://"+w.addr+packs, "", io.LimitReader(zeros{}, 200_000_000))
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	stop()
	if most := <-peak; err != nil || n != 200_000_010 || most > 40<<20 {
		t.Error(n, err, "bytes, and", most, "in memory")
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestTheAnswersHeadersAreGitsAndNoOthers(t *testing.T) {
	w := newWorld(t, options{})
	resp := w.get(advertised).head()
	names := make([]string, 0)
	for name := range resp.Header {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"Cache-Control", "Content-Type", "Date", "Expires", "Pragma"}) ||
		resp.Header.Get("Content-Type") != "application/x-git-upload-pack-advertisement" {
		t.Error(resp.Header)
	}
	// Without the content type of an upload-pack git refuses, and Java passed it on.
	c := w.raw("POST " + packs + " HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\n0000")
	if resp := c.head(); resp.StatusCode != 415 {
		t.Error(resp.Status)
	}
}

package artifacts

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
)

// slowly answers path with "whole file" in two halves and waits for next between
// them. It says when the first is out.
func (m *mirror) slowly(path string) (begun chan struct{}, next chan struct{}) {
	begun, next = make(chan struct{}, 10), make(chan struct{})
	m.handle(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "whole")
		flush(w)
		begun <- struct{}{}
		select {
		case <-next:
			_, _ = io.WriteString(w, " file")
		case <-r.Context().Done():
			begun <- struct{}{}
		}
	})
	return begun, next
}

func TestADownloadGoesOnWhenTheFirstClientLeaves(t *testing.T) {
	m := newMirror(t)
	begun, next := m.slowly(jar)
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() { _, err := m.open(ctx, "GET", jar); left <- err }()
	within(t, begun, "the download")
	others := m.gets(3, jar)
	leave()
	if err := within(t, left, "the first client's end"); err == nil {
		t.Fatal("it was answered")
	}
	eventually(t, "its request's end", func() bool { return m.running.Load() == 3 })
	close(next)
	for range 3 {
		within(t, others, "an answer").is(t, 200, "whole file")
	}
	if m.hits(jar) != 1 {
		t.Error(m.hits(jar))
	}
}

func TestADownloadGoesOnWhenEveryClientLeaves(t *testing.T) {
	m := newMirror(t)
	begun, next := m.slowly(jar)
	ctx, leave := context.WithCancel(t.Context())
	go func() { _, _ = m.open(ctx, "GET", jar) }()
	within(t, begun, "the download")
	leave()
	eventually(t, "the request's end", func() bool { return m.running.Load() == 0 })
	close(next)
	eventually(t, "the file", func() bool { return m.held(jar) })
	m.get(jar).is(t, 200, "whole file")
	if m.hits(jar) != 1 {
		t.Error(m.hits(jar))
	}
}

// Whatever does not arrive whole is a 502 for all who waited, and not stored.
func TestADownloadThatIsNotWholeIsNeitherStoredNorSent(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nContent-Type: a/b\r\n"
	for name, text := range map[string]string{
		"cut short":           head + "Content-Length: 10\r\n\r\nwhole",
		"cut after the head":  head + "Content-Length: 10\r\n\r\n",
		"cut in a chunk":      head + "Transfer-Encoding: chunked\r\n\r\na\r\nwhole",
		"cut after a chunk":   head + "Transfer-Encoding: chunked\r\n\r\n5\r\nwhole\r\n",
		"a length of letters": head + "Content-Length: ten\r\n\r\nwhole file",
		"two lengths":         head + "Content-Length: 5\r\nContent-Length: 10\r\n\r\nwhole file",
		"no answer":           "",
		"no HTTP":             "whole file\r\n\r\n",
		"another protocol":    "HTTP/1.1 101 Switching Protocols\r\nConnection: upgrade\r\nUpgrade: x\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			m := newMirror(t)
			wait := make(chan struct{})
			m.sends(jar, text)
			send := m.handlers[jar]
			m.handle(jar, func(w http.ResponseWriter, r *http.Request) { <-wait; send(w, r) })
			answers := m.gets(3, jar)
			close(wait)
			for range 3 {
				got := within(t, answers, "an answer")
				if got.status != 502 || !strings.HasPrefix(got.body, "the upstream could not be reached: ") ||
					got.header.Get("Content-Type") != "text/plain; charset=utf-8" {
					t.Error(got)
				}
			}
			m.nothingLeft(jar)
			m.answer(jar, 200, "a/b", "whole file")
			m.get(jar).is(t, 200, "whole file")
		})
	}
}

func TestADownloadWithoutALengthIsStoredWhenItSaysWhereItEnds(t *testing.T) {
	m := newMirror(t)
	m.sends(jar, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nwhole\r\n5\r\n file\r\n0\r\n\r\n")
	for range 2 {
		got := m.get(jar)
		got.is(t, 200, "whole file")
		if got.header.Get("Content-Length") != "10" || got.header.Get("Content-Type") != "application/octet-stream" {
			t.Error(got.header)
		}
	}
	if m.hits(jar) != 1 {
		t.Error(m.hits(jar))
	}
	// More than the length is not the file's.
	m.sends(tarball, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nwhole file")
	for range 2 {
		m.get(tarball).is(t, 200, "whole")
	}
}

// The store takes an empty file for one that a power cut emptied, so one that is
// rightly empty is asked for each time.
func TestAnEmptyFileOfTheUpstreamIsForwarded(t *testing.T) {
	m := newMirror(t)
	const empty = demo + "/1.2.3/demo-1.2.3.txt"
	m.answer(empty, 200, "a/b", "")
	m.sends(jar, "HTTP/1.1 200 OK\r\nContent-Type: a/b\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
	for _, path := range []string{empty, jar} {
		for n := range 2 {
			asked := m.hits(path)
			got := m.get(path)
			got.is(t, 200, "")
			if got.header.Get("Content-Type") != "a/b" {
				t.Error(got.header)
			}
			if m.hits(path) == asked {
				t.Errorf("request %d for %s was answered from the cache", n+1, path)
			}
		}
		m.nothingLeft(path)
	}
	if log := m.log.String(); strings.Contains(log, "WARN") {
		t.Error(log)
	}
}

func TestWhatMayNotBeTheFileIsForwardedAndNotStored(t *testing.T) {
	m := newMirror(t)
	// Nobody can tell whether this was the end.
	m.sends(jar, "HTTP/1.1 200 OK\r\nContent-Type: a/b\r\n\r\nwhole file?")
	m.handle(tarball, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, "packed")
	})
	for range 2 {
		m.get(jar).is(t, 200, "whole file?")
		got := m.get(tarball)
		got.is(t, 200, "packed")
		if got.header.Get("Content-Encoding") != "gzip" {
			t.Error(got.header)
		}
	}
	m.nothingLeft(jar)
	m.nothingLeft(tarball)
}

func TestAnUpstreamThatStopsSendingEndsASharedDownload(t *testing.T) {
	m := newMirror(t, func(l *limits) { l.upstream = 300 * time.Millisecond })
	begun, _ := m.slowly(jar)
	answers := m.gets(2, jar)
	within(t, begun, "the download")
	for range 2 {
		within(t, answers, "an answer").is(t, 502, "the upstream could not be reached: the upstream sent nothing for 0.3 s\n")
	}
	within(t, begun, "the upstream request's end")
	m.nothingLeft(jar)
}

func TestARefusalIsPassedToAllWhoWaited(t *testing.T) {
	m := newMirror(t)
	wait := make(chan struct{})
	long := strings.Repeat("z", maxRefusal)
	status, body := 403, long+"and more"
	m.handle(jar, func(w http.ResponseWriter, _ *http.Request) {
		<-wait
		w.Header().Set("Content-Type", "a/b")
		w.Header().Set("X-Error-Code", "Forbidden")
		w.Header().Set("X-Other", "not told")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	answers := m.gets(3, jar)
	close(wait)
	for range 3 {
		got := within(t, answers, "an answer")
		got.is(t, 403, long)
		if h := got.header; h.Get("X-Error-Code") != "Forbidden" || h.Get("Content-Length") != "65536" || h["X-Other"] != nil {
			t.Error(h)
		}
	}
	if m.hits(jar) != 1 {
		t.Error(m.hits(jar))
	}
	for _, status = range []int{204, 206, 304, 302, 416, 500} {
		body = map[bool]string{true: "", false: "x"}[status == 204 || status == 304]
		m.get(jar).is(t, status, body)
	}
	// A success cut to 64 KiB would pass for the file, so it is never cut.
	status, body = 206, long+"and more"
	m.get(jar).is(t, 206, body)
	m.nothingLeft(jar)
}

func TestAHeadNeverDownloads(t *testing.T) {
	m := newMirror(t)
	m.handle(jar, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "a/b")
		w.Header().Set("Content-Length", "10")
		w.Header().Set("ETag", `"e"`)
	})
	for range 2 {
		got := m.send(http.MethodHead, jar)
		got.is(t, 200, "")
		if got.header.Get("Content-Length") != "10" || got.header.Get("ETag") != `"e"` {
			t.Error(got.header)
		}
	}
	if asked := m.asked(jar); len(asked) != 2 || asked[0].method != "HEAD" {
		t.Error(asked)
	}
	m.nothingLeft(jar)
}

func TestARefusedTokenIsReplacedOnce(t *testing.T) {
	m := newMirror(t)
	var good string
	h := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != good {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "no")
			return
		}
		_, _ = io.WriteString(w, "yes")
	}
	m.handle(jar, h)
	m.handle(metadata, h)

	good = "Bearer mirror-token-2"
	m.get(metadata).is(t, 200, "yes") // refused 1, minted 2
	m.get(metadata).is(t, 200, "yes")
	if m.mints() != 2 || m.hits(metadata) != 3 {
		t.Error(m.mints(), m.asked(metadata))
	}
	good = "Bearer mirror-token-3"
	m.get(jar).is(t, 200, "yes")
	if m.mints() != 3 || m.hits(jar) != 2 {
		t.Error(m.mints(), m.asked(jar))
	}
	good = ""
	for _, path := range []string{metadata, tarball} {
		m.handle(path, h)
		before := m.hits(path)
		got := m.get(path)
		got.is(t, 401, "no")
		if m.hits(path) != before+2 || got.header.Get("WWW-Authenticate") != "" {
			t.Error(path, m.asked(path), got.header)
		}
	}
	m.nothingLeft(tarball)
}

func TestWithoutATokenHitsAreServedAndTheRestIsA502(t *testing.T) {
	m := newMirror(t)
	m.withoutTokens(true)
	const why = "the upstream could not be reached: the token endpoint answered 503 for node\n"
	for _, path := range []string{jar, metadata} {
		m.get(path).is(t, 502, why)
		m.send(http.MethodHead, path).is(t, 502, "")
	}
	if m.hits("") != 0 {
		t.Error(m.asked(""))
	}
	m.withoutTokens(false)
	m.answer(jar, 200, "a/b", "x")
	m.get(jar).is(t, 200, "x")
	m.withoutTokens(true)
	m.proxy.Tokens.Drop("mirror-token-" + strconv.Itoa(m.mints()))
	m.get(jar).is(t, 200, "x")
	m.get(metadata).is(t, 502, why)
}

// A disk that does not take or give a file costs the cache and nothing else.
func TestADiskThatFailsForwardsEveryRequest(t *testing.T) {
	body := strings.Repeat("whole file", 300_000)
	for name, test := range map[string]struct {
		path  string
		spoil func(t *testing.T, m *mirror)
	}{
		"no directory can be made": {jar, func(t *testing.T, m *mirror) {
			readOnly(t, filepath.Join(m.proxy.Store.Root(), "registry"))
		}},
		"no type can be written": {jar, func(t *testing.T, m *mirror) {
			readOnly(t, filepath.Join(m.proxy.Store.Root(), ".content-types"))
		}},
		"the name is too long": {lodash + "/-/" + strings.Repeat("l", 240) + ".tgz", func(*testing.T, *mirror) {}},
		"a file is in the way": {jar, func(t *testing.T, m *mirror) {
			if err := os.WriteFile(filepath.Join(m.proxy.Store.Root(), "registry", "artifacts"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		"the disk is full in the middle of the file": {jar, func(t *testing.T, m *mirror) {
			signal.Ignore(syscall.SIGXFSZ)
			var old syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
					t.Error(err)
				}
				signal.Reset(syscall.SIGXFSZ)
			})
			if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1 << 20, Max: old.Max}); err != nil {
				t.Skip("no file size limit can be set here: ", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMirror(t)
			test.spoil(t, m)
			wait := make(chan struct{})
			m.handle(test.path, func(w http.ResponseWriter, _ *http.Request) {
				<-wait
				w.Header().Set("ETag", `"e"`)
				_, _ = io.WriteString(w, body)
			})
			answers := m.gets(3, test.path)
			close(wait)
			for range 3 {
				got := within(t, answers, "an answer")
				got.is(t, 200, body)
				if got.header.Get("ETag") != `"e"` {
					t.Error("this did not come from the upstream: ", got.header)
				}
			}
			if m.hits(test.path) != 4 {
				t.Error("one try to store it and three requests, not ", m.hits(test.path))
			}
			if !strings.Contains(m.log.String(), "cannot be stored") {
				t.Error(m.log)
			}
			m.nothingLeft(test.path)
		})
	}
}

func TestAHeldFileThatCannotBeReadIsForwarded(t *testing.T) {
	m := newMirror(t)
	m.answer(jar, 200, "a/b", "x")
	m.get(jar).is(t, 200, "x")
	file := filepath.Join(m.proxy.Store.Root(), "registry", jar)
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	m.get(jar).is(t, 200, "x")
	m.send(http.MethodHead, jar).is(t, 200, "")
	if asked := m.asked(jar); len(asked) != 3 || asked[2].method != "HEAD" {
		t.Error(asked)
	}
	if !strings.Contains(m.log.String(), "is cached and cannot be read") {
		t.Error(m.log)
	}
}

// put stores body for path.
func (m *mirror) put(path, body string) {
	m.t.Helper()
	d, err := m.proxy.Store.Create(artifactstore.Registry, path)
	if err != nil {
		m.t.Fatal(err)
	}
	if _, err := io.WriteString(d, body); err != nil {
		m.t.Fatal(err)
	}
	if err := d.Commit(""); err != nil {
		m.t.Fatal(err)
	}
}

func TestAHeldFileThatGetsShorterWhileItIsSentIsCut(t *testing.T) {
	m := newMirror(t)
	m.put(jar, strings.Repeat("x", 32<<20))
	resp, err := m.open(t.Context(), "GET", jar)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := os.Truncate(filepath.Join(m.proxy.Store.Root(), "registry", jar), 100); err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, resp.Body); err == nil || n >= 32<<20 {
		t.Fatal(n, err)
	}
}

func TestAFileIsServedWholeWhileTheInventorySyncDeletesIt(t *testing.T) {
	m := newMirror(t)
	body := strings.Repeat("whole file ", 20_000)
	m.answer(jar, 200, "a/b", body)
	stop := make(chan struct{})
	removed := 0
	var syncing sync.WaitGroup
	syncing.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Microsecond):
			}
			got, err := m.proxy.Store.Remove(artifactstore.Registry, jar, time.Now().Add(time.Hour))
			if err != nil {
				t.Error(err)
			}
			if got == artifactstore.Deleted {
				removed++
			}
		}
	})
	var clients sync.WaitGroup
	for range 4 {
		clients.Go(func() {
			for range 50 {
				if got := m.get(jar); got.status != 200 || got.body != body || got.err != nil {
					t.Error(got.status, len(got.body), got.err)
				}
			}
		})
	}
	clients.Wait()
	close(stop)
	syncing.Wait()
	if removed == 0 {
		t.Error("nothing was ever deleted")
	}
}

func TestAStopEndsDownloadsAndForwardedAnswers(t *testing.T) {
	m := newMirror(t)
	begun, _ := m.slowly(jar)
	sending, _ := m.slowly(model)
	waiting := make(chan struct{}, 1)
	m.handle(metadata, func(_ http.ResponseWriter, r *http.Request) { waiting <- struct{}{}; <-r.Context().Done() })
	downloads := m.gets(3, jar)
	within(t, begun, "the download")
	unanswered := m.gets(1, metadata)
	within(t, waiting, "the forwarded request")
	cut := m.gets(1, model)
	within(t, sending, "the forwarded answer")

	m.proxy.Stop()
	m.nothingLeft(jar) // Stop waited for it
	for range 3 {
		within(t, downloads, "an answer").is(t, 502, "the upstream could not be reached: the mirror is stopping\n")
	}
	within(t, unanswered, "an answer").is(t, 503, "the mirror is stopping\n")
	if got := within(t, cut, "an answer"); got.err == nil || got.body != "whole" {
		t.Error("a truncated answer looks whole: ", got)
	}

	before := m.hits("")
	m.get(jar).is(t, 502, "the upstream could not be reached: the mirror is stopping\n")
	m.get(metadata).is(t, 503, "the mirror is stopping\n")
	m.proxy.Start()
	m.proxy.Stop()
	if m.hits("") != before {
		t.Error("a stopped mirror asks: ", m.asked("")[before:])
	}
}

func TestTheClientsHeadersDoNotChangeWhatIsStored(t *testing.T) {
	m := newMirror(t)
	m.answer(jar, 200, "a/b", "whole file")
	headers := []string{"Accept", "x/y", "Accept-Encoding", "gzip", "If-None-Match", `"e"`, "If-Modified-Since",
		"Mon, 01 Jan 2024 00:00:00 GMT", "Range", "bytes=2-", "If-Range", `"e"`, "Cookie", "a=b", "User-Agent", "npm"}
	for range 2 {
		m.get(jar, headers...).is(t, 200, "whole file")
	}
	asked := m.asked(jar)
	if len(asked) != 1 {
		t.Fatal(asked)
	}
	var names []string
	for name := range asked[0].header {
		names = append(names, name)
	}
	slices.Sort(names)
	if h := asked[0].header; !slices.Equal(names, []string{"Accept", "Authorization", "User-Agent"}) ||
		h.Get("Accept") != "*/*" || h.Get("User-Agent") != "qits-mirror-node/dev" {
		t.Error(h)
	}
}

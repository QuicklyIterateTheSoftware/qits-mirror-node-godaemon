package images

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// What a fill does when something goes wrong, or somebody leaves. That no fill and
// no pin stays behind is checked at the end of every test, by cache.close.

func TestTheFillGoesOnWhenItsFirstClientLeaves(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	for _, size := range []int{4 << 20, 4096} {
		b := content(size)
		half := newGate(b)
		key := "a/blobs/" + standin.Digest(b)
		g.Handle(key, half.serve)
		request, leave := context.WithCancel(t.Context())
		first := make(chan reply, 1)
		go func() { first <- c.do(request, "GET", "/v2/r/"+key, nil) }()
		within(t, half.reached, "the fill")
		others := []<-chan reply{c.start("/v2/r/" + key), c.start("/v2/r/" + key)}
		waiting(t, 2)
		leave()
		if r := within(t, first, "the first client"); r.err == nil {
			t.Fatal("it did not leave")
		}
		close(half.open)
		for _, other := range others {
			c.want(within(t, other, "another client"), 200, b)
		}
		if g.Count("GET", key) != 1 {
			t.Fatal(g.Requests())
		}
	}
}

func TestATagsManifestIsStoredWhenItsClientLeaves(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(5000)
	half := newGate(b)
	g.Handle("a/manifests/latest", half.serve)
	request, leave := context.WithCancel(t.Context())
	first := make(chan reply, 1)
	go func() { first <- c.do(request, "GET", "/v2/r/a/manifests/latest", nil) }()
	within(t, half.reached, "the upstream")
	leave()
	within(t, first, "the client")
	close(half.open)
	eventually(t, "the manifest is held", func() bool { return c.holds(standin.Digest(b)) })
}

func TestAWaiterThatLeavesOrIsLateLeavesTheFillAlone(t *testing.T) {
	g := newStandIn(t)
	b := content(2 << 20)
	path := "/v2/r/a/blobs/" + standin.Digest(b)

	c := startCache(t, g.URL(), options{})
	half := newGate(b)
	g.Handle(path[len("/v2/r/"):], half.serve)
	first := c.start(path)
	within(t, half.reached, "the fill")
	request, leave := context.WithCancel(t.Context())
	go c.do(request, "GET", path, nil)
	waiting(t, 1)
	leave()
	waiting(t, 0)
	close(half.open)
	c.want(within(t, first, "the first client"), 200, b)

	c = startCache(t, g.URL(), options{wait: 50 * time.Millisecond})
	half = newGate(b)
	g.Handle(path[len("/v2/r/"):], half.serve)
	first = c.start(path)
	within(t, half.reached, "the fill")
	c.wantRefusal(c.get(path), 502, "UNKNOWN", "another request's fill did not end")
	close(half.open)
	c.want(within(t, first, "the first client"), 200, b)
}

// Every way a fill can end without its bytes. The client that led it and one that
// waited hear of it, and the next request fills the digest again.
func TestEveryEndOfAFillEndsIt(t *testing.T) {
	manifests, blobs := "a/manifests/", "a/blobs/"
	small, large := content(4096), content(2<<20)
	announce := func(w http.ResponseWriter, size int) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
	}
	type answer = func(w http.ResponseWriter, r *http.Request, c *cache)
	const reset = 0
	for _, x := range []struct {
		name   string
		kind   string
		b      []byte
		answer answer
		leader int
		code   string
		waiter int
		reason string // of the waiter's
	}{
		{"small, breaks off", blobs, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			announce(w, len(small))
			_, _ = w.Write(small[1:])
		}, 502, "UNKNOWN", 502, "the fill from 127.0.0.1 failed: unexpected EOF"},
		{"large, breaks off", blobs, large, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			announce(w, len(large))
			_, _ = w.Write(large[1:])
		}, reset, "", 502, "the fill from 127.0.0.1 failed: unexpected EOF"},
		{"large without a length, breaks off", blobs, large, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			_, _ = w.Write(large[1:])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, reset, "", 502, "the fill from 127.0.0.1 failed: unexpected EOF"},
		{"small, silent", blobs, small, func(w http.ResponseWriter, r *http.Request, _ *cache) {
			announce(w, len(small))
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}, 502, "UNKNOWN", 502, "the fill from 127.0.0.1 failed: the upstream sent nothing for 0.4 s"},
		{"large, silent", blobs, large, func(w http.ResponseWriter, r *http.Request, _ *cache) {
			_, _ = w.Write(large[:1<<20])
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}, reset, "", 502, "the fill from 127.0.0.1 failed: the upstream sent nothing for 0.4 s"},
		{"small, wrong", blobs, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			announce(w, len(small)-1)
			_, _ = w.Write(small[1:])
		}, 502, "DIGEST_INVALID", 502, "upstream 127.0.0.1 answered bytes that are not " + standin.Digest(small)},
		{"large, wrong", blobs, large, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			_, _ = w.Write(large[1:])
		}, reset, "", 502, "upstream 127.0.0.1 answered bytes that are not " + standin.Digest(large)},
		{"a manifest, wrong", manifests, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			_, _ = w.Write(small[1:])
		}, 502, "DIGEST_INVALID", 502, "upstream 127.0.0.1 answered bytes that are not " + standin.Digest(small)},
		{"a manifest that says it is too large", manifests, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			announce(w, MaxManifest+1)
			_, _ = w.Write(make([]byte, 100))
		}, 502, "MANIFEST_INVALID", 502, "a manifest over 8388608 bytes"},
		{"a manifest that is too large", manifests, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			_, _ = w.Write(make([]byte, MaxManifest+1))
		}, 502, "UNKNOWN", 502, "the fill from 127.0.0.1 failed: the answer is over 8388608 bytes"},
		{"refused", blobs, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			w.WriteHeader(403)
		}, 403, "DENIED", 403, "upstream 127.0.0.1 answered 403"},
		{"not modified", manifests, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			w.WriteHeader(304)
		}, 304, "", 304, ""},
		{"a redirect to nowhere", blobs, small, func(w http.ResponseWriter, _ *http.Request, _ *cache) {
			w.Header().Set("Location", "ftp://x/?signature=1")
			w.WriteHeader(307)
		}, 502, "UNKNOWN", 502, "upstream 127.0.0.1 failed: a redirect to a non-http location from 127.0.0.1"},
		{"the daemon stops, small", blobs, small, func(w http.ResponseWriter, r *http.Request, c *cache) {
			announce(w, len(small))
			_, _ = w.Write(small[1:])
			_ = http.NewResponseController(w).Flush()
			c.Stop()
			<-r.Context().Done()
		}, 503, "UNKNOWN", 503, "the cache is stopping"},
		{"the daemon stops, large", blobs, large, func(w http.ResponseWriter, r *http.Request, c *cache) {
			announce(w, len(large))
			_, _ = w.Write(large[1:])
			_ = http.NewResponseController(w).Flush()
			eventually(t, "the fill has bytes", func() bool {
				files, _ := filepath.Glob(filepath.Join(c.dir, "tmp", "*.fill"))
				info, err := os.Stat(files[0])
				return err == nil && info.Size() > 0
			})
			c.Stop()
			<-r.Context().Done()
		}, reset, "", 503, "the cache is stopping"},
	} {
		t.Run(x.name, func(t *testing.T) {
			g := newStandIn(t)
			dir := t.TempDir()
			limits := stream.Limits{Head: patience, Idle: patience}
			if strings.HasSuffix(x.name, "silent") {
				limits.Idle = 400 * time.Millisecond
			}
			c := startCache(t, g.URL(), options{dir: dir, limits: limits})
			key := x.kind + standin.Digest(x.b)
			begun, goOn := make(chan struct{}), make(chan struct{})
			g.Handle(key, func(w http.ResponseWriter, r *http.Request) {
				close(begun)
				<-goOn
				x.answer(w, r, c)
			})
			leader := c.start("/v2/r/" + key)
			within(t, begun, "the fill")
			waiter := c.start("/v2/r/" + key)
			waiting(t, 1)
			close(goOn)
			led, waited := within(t, leader, "the leader"), within(t, waiter, "the waiter")
			switch {
			case x.leader == reset:
				if led.err == nil {
					t.Error("the leader's answer looks whole:", led.status, len(led.body))
				}
			case x.code == "":
				c.want(led, x.leader, []byte{})
			default:
				if c.want(led, x.leader, nil); led.code() != x.code {
					t.Error(string(led.body))
				}
			}
			if x.reason == "" {
				c.want(waited, x.waiter, []byte{})
			} else {
				c.wantRefusal(waited, x.waiter, codeFor(x.waiter, x.kind == manifests), x.reason)
			}
			if c.holds(standin.Digest(x.b)) {
				t.Error("held")
			}
			if c.ctx.Err() != nil {
				c.wantRefusal(c.get("/v2/r/"+key), 503, "UNKNOWN", "the cache is stopping")
				if c.WhyNotReady() == "" {
					t.Error("ready")
				}
				c.close()
				c = startCache(t, g.URL(), options{dir: dir})
			}
			g.Put(key, blobType, x.b)
			c.want(c.get("/v2/r/"+key), 200, x.b)
		})
	}
}

// panicking is an answer whose first Write panics.
type panicking struct{ http.ResponseWriter }

func (p panicking) Write([]byte) (int, error)   { panic(http.ErrAbortHandler) }
func (p panicking) Unwrap() http.ResponseWriter { return p.ResponseWriter }

func TestAHandlerThatPanicsEndsItsFill(t *testing.T) {
	g := newStandIn(t)
	first := make(chan struct{}, 1)
	first <- struct{}{}
	c := startCache(t, g.URL(), options{around: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-first:
				w = panicking{w}
			default:
			}
			next.ServeHTTP(w, r)
		})
	}})
	b := content(2 << 20)
	path := "/v2/r/a/blobs/" + g.Blob("a", b)
	if r := c.get(path); r.err == nil {
		t.Fatal(r.status)
	}
	c.running.Wait()
	if c.holds(standin.Digest(b)) {
		t.Fatal("held")
	}
	c.want(c.get(path), 200, b)
}

func TestADiskThatIsFullEndsTheFillAndServesNothingWrong(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	small, large, manifest := content(300_000), content(2<<20), content(400_000)
	g.Put("a/manifests/latest", manifestType, manifest)
	paths := []string{"/v2/r/a/blobs/" + g.Blob("a", small), "/v2/r/a/blobs/" + g.Blob("a", large), "/v2/r/a/manifests/latest"}

	// The nearest to a full disk without one: no file of this process can grow
	// beyond 200 000 bytes.
	var before syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &before); err != nil {
		t.Fatal(err)
	}
	full := before
	full.Cur = 200_000
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &full); err != nil {
		t.Fatal(err)
	}
	replies := []reply{c.get(paths[0]), c.get(paths[1]), c.get(paths[2])}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &before); err != nil {
		t.Fatal(err)
	}
	c.wantRefusal(replies[0], 502, "UNKNOWN", "the fill from 127.0.0.1 failed")
	if replies[1].err == nil {
		t.Error("the large one looks whole")
	}
	if c.want(replies[2], 502, nil); !strings.Contains(string(replies[2].body), "the cache failed: ") {
		t.Error(string(replies[2].body))
	}
	if held := c.store.HeldDigests(); len(held) != 0 {
		t.Fatal(held)
	}
	for i, b := range [][]byte{small, large, manifest} {
		c.want(c.get(paths[i]), 200, b)
	}
}

func TestACacheThatCannotWriteAnswers502UntilItCan(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(100)
	held := "/v2/r/a/blobs/" + g.Blob("a", content(200))
	c.want(c.get(held), 200, nil)
	g.Put("a/manifests/latest", manifestType, b)
	paths := []string{"/v2/r/a/blobs/" + g.Blob("a", b), "/v2/r/a/manifests/latest"}
	tmp := filepath.Join(c.dir, "tmp")
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if r := c.get(path); r.status != 502 || !strings.Contains(string(r.body), "the cache failed: ") {
			t.Error(r.status, string(r.body))
		}
	}
	c.want(c.get(held), 200, nil)
	c.want(c.get("/ready/images"), 503, []byte("not ready: "+c.dir+" is not writable\n"))
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		c.want(c.get(path), 200, b)
	}
}

// slowClient asks for path, reads the first byte of the body, and no more.
func slowClient(t *testing.T, c *cache, path string) *bufio.Reader {
	t.Helper()
	conn, err := net.Dial("tcp", c.listener.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(patience))
	_ = conn.(*net.TCPConn).SetReadBuffer(32 * 1024)
	_, _ = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: a\r\n\r\n", path)
	r := bufio.NewReaderSize(conn, 16)
	for line := ""; line != "\r\n"; {
		if line, err = r.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.ReadByte(); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAFirstClientThatStopsReadingIsCutAtTheLimitAndTheFillGoesOn(t *testing.T) {
	const limit = time.Second
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{writeLimit: limit})
	b := content(12 << 20)
	path := "/v2/r/a/blobs/" + g.Blob("a", b)
	began := time.Now()
	first := slowClient(t, c, path)
	c.want(c.get(path), 200, b)
	if took := time.Since(began); took < limit/2 {
		t.Error("the fill did not wait for its first client:", took)
	}
	if n, err := io.Copy(io.Discard, first); err == nil || n >= int64(len(b))-1 {
		t.Error("the first client was not cut", n, err)
	}
	// One that reads a held file goes the same way, and gives its pin back.
	slowClient(t, c, path)
	c.running.Wait()
	if g.Count("GET", path[len("/v2/r/"):]) != 1 {
		t.Error(g.Requests())
	}
}

func TestAStopEndsAFillWhoseClientDoesNotRead(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(12 << 20)
	path := "/v2/r/a/blobs/" + g.Blob("a", b)
	slowClient(t, c, path)
	c.start(path)
	waiting(t, 1)
	c.close() // long before the 10 minutes
	if c.holds(standin.Digest(b)) {
		t.Error("held")
	}
}

func TestAStopEndsTheWayToTheRegistry(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	asked := make(chan struct{}, 9)
	silent := func(_ http.ResponseWriter, r *http.Request) { asked <- struct{}{}; <-r.Context().Done() }
	digest := standin.Digest(content(9))
	g.Handle("a/blobs/"+digest, silent)
	g.Handle("a/manifests/latest", silent)
	var got []<-chan reply
	for _, method := range []string{"GET", "HEAD"} {
		for _, path := range []string{"/v2/r/a/blobs/" + digest, "/v2/r/a/manifests/latest"} {
			r := make(chan reply, 1)
			go func() { r <- c.do(t.Context(), method, path, nil) }()
			within(t, asked, "the request")
			got = append(got, r)
		}
	}
	c.Stop()
	for _, r := range got {
		c.want(within(t, r, "an answer"), 503, nil)
	}
}

// An entry over the whole limit is evicted by its own commit, unless somebody uses
// it. Java: a blob that was teed was gone before those who waited for it had it.
func TestWhatWasWaitedForIsNotEvictedBeforeItIsSent(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{maxBytes: 1000})
	b := content(2 << 20)
	half := newGate(b)
	key := "a/blobs/" + standin.Digest(b)
	g.Handle(key, half.serve)
	pulls := []<-chan reply{c.start("/v2/r/" + key), c.start("/v2/r/" + key), c.start("/v2/r/" + key)}
	waiting(t, 2)
	close(half.open)
	for _, pull := range pulls {
		c.want(within(t, pull, "a pull"), 200, b)
	}
	c.running.Wait()
	c.want(c.get("/v2/r/a/blobs/"+g.Blob("a", content(10))), 200, nil)
	if c.holds(standin.Digest(b)) {
		t.Error("the next fill did not evict it")
	}
}

// Java's answer too: the one that waits does not begin a fill of its own.
func TestAManifestThatWaitedForTheFillOfABlobGetsNothing(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(500)
	digest := standin.Digest(b)
	half := newGate(b)
	g.Handle("a/blobs/"+digest, half.serve)
	g.Put("a/manifests/"+digest, indexType+" ; charset=utf-8", b)
	g.Put("a/manifests/latest", indexType, b)
	blob := c.start("/v2/r/a/blobs/" + digest)
	within(t, half.reached, "the fill")
	manifest, tag := c.start("/v2/r/a/manifests/"+digest), c.start("/v2/r/a/manifests/latest")
	waiting(t, 2)
	close(half.open)
	c.want(within(t, blob, "the blob"), 200, b)
	c.wantRefusal(within(t, manifest, "the manifest"), 502, "UNKNOWN", "the fill of "+digest+" left nothing held")
	// A tag has its bytes already.
	r := within(t, tag, "the tag")
	if c.want(r, 200, b); r.header.Get("Content-Type") != indexType {
		t.Error(r.header)
	}

	// The next one fills it again, for its type. The blob stays one.
	for range 2 {
		r := c.get("/v2/r/a/manifests/" + digest)
		if c.want(r, 200, b); r.header.Get("Content-Type") != indexType {
			t.Error(r.header)
		}
	}
	c.want(c.get("/v2/r/a/blobs/"+digest), 200, b)
	if g.Count("GET", "a/manifests/"+digest) != 1 || g.Count("GET", "a/blobs/"+digest) != 1 {
		t.Error(g.Requests())
	}
}

func TestADigestBelongsToEveryRepository(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(3000)
	digest := standin.Digest(b)
	refusing, goOn := make(chan struct{}), make(chan struct{})
	g.Handle("a/blobs/"+digest, func(w http.ResponseWriter, _ *http.Request) {
		close(refusing)
		<-goOn
		w.WriteHeader(404)
	})
	g.Blob("b", b)
	first := c.start("/v2/r/a/blobs/" + digest)
	within(t, refusing, "the fill")
	second := c.start("/v2/r/b/blobs/" + digest)
	waiting(t, 1)
	close(goOn)
	// The second gets the first's refusal, though its own repository has the blob.
	for _, r := range []<-chan reply{first, second} {
		c.wantRefusal(within(t, r, "a refusal"), 404, "BLOB_UNKNOWN", "upstream 127.0.0.1 answered 404")
	}
	c.want(c.get("/v2/r/b/blobs/"+digest), 200, b)
	c.want(c.get("/v2/r/a/blobs/"+digest), 200, b)
	if g.Count("GET", "a/blobs/"+digest) != 1 {
		t.Error(g.Requests())
	}
}

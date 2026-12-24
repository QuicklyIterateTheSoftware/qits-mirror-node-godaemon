package images

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// Odd answers of the upstream. What is expected was read off the Java daemon, by
// sending both the same requests.

func TestOddAnswersToATag(t *testing.T) {
	b := []byte(`{"schemaVersion":2}`)
	digest := standin.Digest(b)
	other := "sha256:" + strings.Repeat("a", 64)
	for name, x := range map[string]struct {
		header   http.Header
		status   int
		body     []byte
		want     int
		code     string
		wantType string
		headSays string // the digest that HEAD names
	}{
		"no digest, no type": {nil, 200, b, 200, "", manifestType, ""},
		"a type with parameters": {http.Header{"Content-Type": {indexType + "; charset=utf-8"}, "Docker-Content-Digest": {digest}},
			200, b, 200, "", indexType, digest},
		"another digest":            {http.Header{"Docker-Content-Digest": {other}}, 200, b, 502, "DIGEST_INVALID", "", other},
		"another kind of digest":    {http.Header{"Docker-Content-Digest": {"sha512:abc"}}, 200, b, 200, "", manifestType, "sha512:abc"},
		"an encoding":               {http.Header{"Content-Encoding": {"gzip"}}, 200, b, 200, "", manifestType, ""},
		"206":                       {nil, 206, b, 200, "", manifestType, ""},
		"304":                       {nil, 304, nil, 304, "", "", ""},
		"more than a manifest":      {nil, 200, make([]byte, MaxManifest+1), 502, "MANIFEST_INVALID", "", ""},
		"as much as a manifest may": {nil, 200, make([]byte, MaxManifest), 200, "", manifestType, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandIn(t)
			c := startCache(t, g.URL(), options{})
			g.Handle("a/manifests/latest", func(w http.ResponseWriter, r *http.Request) {
				w.Header()["Content-Type"] = nil
				for name, values := range x.header {
					w.Header()[name] = values
				}
				w.WriteHeader(x.status)
				if x.status != 304 {
					_, _ = w.Write(x.body)
				}
			})
			head, got := c.head("/v2/r/a/manifests/latest"), c.get("/v2/r/a/manifests/latest")
			if c.want(got, x.want, nil); x.code != "" && got.code() != x.code {
				t.Fatal(string(got.body))
			}
			if x.want != 200 {
				if held := c.store.HeldDigests(); len(held) != 0 {
					t.Error(held)
				}
				return
			}
			c.want(got, 200, x.body)
			c.want(head, 200, nil)
			if named := head.header.Get("Docker-Content-Digest"); named != x.headSays || head.header.Get("Content-Type") != x.wantType {
				t.Error(head.header)
			}
			if got.header.Get("Content-Type") != x.wantType || got.header.Get("Docker-Content-Digest") != standin.Digest(x.body) ||
				got.header.Get("Content-Encoding") != "" || !c.holds(standin.Digest(x.body)) {
				t.Error(got.header)
			}
		})
	}
}

func TestATagThatBreaksOffIs502AndNotHeld(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	g.Handle("a/manifests/latest", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{}`))
	})
	c.wantRefusal(c.get("/v2/r/a/manifests/latest"), 502, "UNKNOWN", "the cache failed: unexpected EOF")
	if !strings.Contains(c.log.String(), "GET /v2/r/a/manifests/latest failed: unexpected EOF") || len(c.store.HeldDigests()) != 0 {
		t.Error(c.log.String())
	}
}

func TestOddAnswersToABlob(t *testing.T) {
	b := content(5000)
	digest := standin.Digest(b)
	for name, x := range map[string]struct {
		answer func(w http.ResponseWriter)
		want   int
	}{
		"more than its length": {func(w http.ResponseWriter) {
			conn, _, _ := http.NewResponseController(w).Hijack()
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 5000\r\n\r\n"+string(b)+"more")
			_ = conn.Close()
		}, 200},
		"ended by the connection alone": {func(w http.ResponseWriter) {
			conn, _, _ := http.NewResponseController(w).Hijack()
			_, _ = io.WriteString(conn, "HTTP/1.0 200 OK\r\n\r\n"+string(b))
			_ = conn.Close()
		}, 200},
		"no length": {func(w http.ResponseWriter) {
			_ = http.NewResponseController(w).Flush()
			_, _ = w.Write(b)
		}, 200},
		"an encoding": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", "5000")
			_, _ = w.Write(b)
		}, 200},
		"206 with all of it": {func(w http.ResponseWriter) { w.WriteHeader(206); _, _ = w.Write(b) }, 200},
		"206 with a part": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "4999")
			w.WriteHeader(206)
			_, _ = w.Write(b[1:])
		}, 502},
		"204": {func(w http.ResponseWriter) { w.WriteHeader(204) }, 0},
		"304": {func(w http.ResponseWriter) { w.WriteHeader(304) }, 304},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandIn(t)
			c := startCache(t, g.URL(), options{})
			var ranges []string
			g.Handle("a/blobs/"+digest, func(w http.ResponseWriter, r *http.Request) {
				ranges = append(ranges, r.Header.Get("Range"), r.Header.Get("Accept"), r.Header.Get("Accept-Encoding"))
				x.answer(w)
			})
			got := c.do(t.Context(), "GET", "/v2/r/a/blobs/"+digest, http.Header{"Range": {"bytes=0-9"}, "Accept": {"a/b"}, "Accept-Encoding": {"gzip"}})
			if x.want == 0 {
				if got.err == nil {
					t.Error("an empty answer looks whole", got.status)
				}
			} else if c.want(got, x.want, nil); x.want == 200 {
				c.want(got, 200, b)
				if got.header.Get("Content-Encoding") != "" || got.header.Get("Content-Type") != blobType {
					t.Error(got.header)
				}
			}
			c.running.Wait()
			if c.holds(digest) != (x.want == 200) {
				t.Error("held:", c.holds(digest))
			}
			if !slices.Equal(ranges, []string{"", "", ""}) {
				t.Error("the client's headers were passed on:", ranges)
			}
		})
	}
}

func TestAHeadOfADigestThatIsNotHeldFillsNothing(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(77)
	digest := g.Blob("a", b)
	head := c.head("/v2/r/a/blobs/" + digest)
	c.want(head, 200, nil)
	if head.header.Get("Content-Length") != "77" || head.header.Get("Content-Type") != blobType || head.header.Get("Docker-Content-Digest") != digest {
		t.Error(head.header)
	}
	if g.Count("HEAD", "a/blobs/"+digest) != 1 || g.Count("GET", "a/blobs/"+digest) != 0 || c.holds(digest) {
		t.Error(g.Requests())
	}
	// Held as a blob, it is still asked about as a manifest.
	c.want(c.get("/v2/r/a/blobs/"+digest), 200, b)
	g.Put("a/manifests/"+digest, indexType+"; a=b", b)
	if head = c.head("/v2/r/a/manifests/" + digest); head.header.Get("Content-Type") != indexType+"; a=b" {
		t.Error(head.header)
	}
	if got := g.Accepts(); len(got) != 1 || !slices.Equal(got[0], []string{defaultAccept}) {
		t.Error(got)
	}
}

func TestAHeldTagIsAnsweredOnHeadWithWhatIsHeld(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	digest := g.Manifest("a", "latest", indexType, `{"schemaVersion":2}`)
	c.want(c.get("/v2/r/a/manifests/latest"), 200, nil)
	g.Handle("a/manifests/latest", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Type", "text/plain")
	})
	head := c.head("/v2/r/a/manifests/latest")
	if head.header.Get("Content-Type") != indexType || head.header.Get("Content-Length") != "19" {
		t.Error(head.header)
	}
}

func TestWhatIsHeldIsServedWithoutTheRegistryAndAfterARestart(t *testing.T) {
	g := newStandIn(t)
	o := options{dir: t.TempDir()}
	c := startCache(t, g.URL(), o)
	b, manifest := content(2<<20), `{"schemaVersion":2}`
	blob, digest := g.Blob("a", b), g.Manifest("a", "latest", manifestType, manifest)
	c.want(c.get("/v2/r/a/blobs/"+blob), 200, b)
	c.want(c.get("/v2/r/a/manifests/latest"), 200, []byte(manifest))
	g.Close()
	c.close()
	c = startCache(t, g.URL(), o)
	c.want(c.get("/v2/r/a/blobs/"+blob), 200, b)
	c.want(c.get("/v2/r/a/manifests/"+digest), 200, []byte(manifest))
	c.want(c.get("/v2/r/a/manifests/latest"), 502, nil)
}

func TestAFileThatWasRemovedByHandIsFilledAgain(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(100)
	digest := g.Blob("a", b)
	c.want(c.get("/v2/r/a/blobs/"+digest), 200, b)
	if err := os.Remove(filepath.Join(c.dir, "blobs", "sha256", digest[7:])); err != nil {
		t.Fatal(err)
	}
	c.want(c.get("/v2/r/a/blobs/"+digest), 200, b)
	if g.Count("GET", "a/blobs/"+digest) != 2 {
		t.Error(g.Requests())
	}
}

// In Java this request had no answer at all.
func TestAHeldFileThatCannotBeOpenedIs502(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	digest := g.Blob("a", content(100))
	c.want(c.get("/v2/r/a/blobs/"+digest), 200, nil)
	file := filepath.Join(c.dir, "blobs", "sha256", digest[7:])
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(file); err == nil {
		_ = f.Close()
		t.Skip("this user may open everything")
	}
	if r := c.get("/v2/r/a/blobs/" + digest); r.status != 502 || !strings.Contains(string(r.body), "the cache failed: ") {
		t.Error(r.status, string(r.body), r.err)
	}
}

func TestARefusalDoesNotWaitForTheRequestsBody(t *testing.T) {
	c := startCache(t, "http://"+closedPort(t), options{})
	for _, header := range []string{"Content-Length: 100", "Transfer-Encoding: chunked", "Content-Length: 5\r\nExpect: 100-continue"} {
		conn, err := net.Dial("tcp", c.listener.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(patience))
		_, _ = io.WriteString(conn, "PUT /v2/r/a/manifests/x HTTP/1.1\r\nHost: a\r\n"+header+"\r\n\r\n")
		status := make([]byte, len("HTTP/1.1 405"))
		if _, err := io.ReadFull(conn, status); err != nil || string(status) != "HTTP/1.1 405" {
			t.Error(header, string(status), err)
		}
		_ = conn.Close()
	}
}

func TestTheHeadersOfALargeBlobAreSentWithItsFirstBytes(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := content(2 << 20)
	half := newGate(b)
	key := "a/blobs/" + standin.Digest(b)
	g.Handle(key, half.serve)
	resp, err := http.Get(c.url + "/v2/r/" + key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	first := make([]byte, len(b)/2) // while the fill is still running
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != string(b[:len(first)]) {
		t.Fatal(err)
	}
	if resp.Header.Get("Content-Length") != strconv.Itoa(len(b)) || resp.Header.Get("Docker-Content-Digest") != key[len("a/blobs/"):] {
		t.Error(resp.Header)
	}
	close(half.open)
	if rest, err := io.ReadAll(resp.Body); err != nil || string(rest) != string(b[len(first):]) {
		t.Error(err)
	}
}

package images

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/probe"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// The tests of ImageCacheEndToEndTest, under its names.

func TestAHeldBlobIsServedFromDiskAndTheSecondGetAsksNothingUpstream(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	// One that is teed to its first client, one that is filled first, and none at all.
	for _, size := range []int{3<<20 + 17, 2048, 0} {
		b := content(size)
		digest := g.Blob("qits/app", b)
		path, key := "/v2/r/qits/app/blobs/"+digest, "qits/app/blobs/"+digest
		for i, header := range []http.Header{nil, nil, {"Range": {"bytes=10-19"}}, {"If-None-Match": {`"` + digest + `"`}}} {
			got := c.do(t.Context(), "GET", path, header)
			c.want(got, 200, b)
			for name, want := range map[string]string{"Content-Length": strconv.Itoa(size), "Content-Type": blobType,
				"Docker-Content-Digest": digest, "Docker-Distribution-Api-Version": "registry/2.0",
				"Accept-Ranges": "", "Etag": "", "Last-Modified": ""} {
				if got.header.Get(name) != want {
					t.Errorf("request %d: %s: %q", i, name, got.header.Get(name))
				}
			}
		}
		if !c.holds(digest) {
			t.Error("not held under its digest")
		}
		head := c.head(path)
		c.want(head, 200, nil)
		if head.header.Get("Content-Length") != strconv.Itoa(size) || head.header.Get("Docker-Content-Digest") != digest {
			t.Error(head.header)
		}
		if g.Count("GET", key) != 1 || g.Count("HEAD", key) != 0 {
			t.Fatal(g.Requests())
		}
		if line := "filled sha256:" + digest[7:] + " from 127.0.0.1 (" + strconv.Itoa(size) + " bytes in "; !strings.Contains(c.log.String(), line) {
			t.Error("no", line)
		}
	}
	tokens := g.TokenRequests()
	if len(tokens) != 1 || !strings.Contains(tokens[0], "service=registry.test") ||
		!strings.Contains(tokens[0], "scope=repository%3Aqits%2Fapp%3Apull") {
		t.Fatal(tokens)
	}
}

func TestConcurrentRequestsForOneDigestFillItOnce(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	for _, size := range []int{2 << 20, 4096} {
		b := content(size)
		half := newGate(b)
		key := "qits/app/blobs/" + standin.Digest(b)
		g.Handle(key, half.serve)
		var pulls []<-chan reply
		for range 6 {
			pulls = append(pulls, c.start("/v2/r/"+key))
		}
		waiting(t, 5)
		close(half.open)
		for _, pull := range pulls {
			c.want(within(t, pull, "a pull"), 200, b)
		}
		if g.Count("GET", key) != 1 {
			t.Fatal(g.Requests())
		}
	}
}

func TestATagIsRevalidatedUpstreamEveryTimeAndNeverAnsweredStale(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	v1 := `{"schemaVersion":2,"mediaType":"` + manifestType + `","layers":[]}`
	d1 := g.Manifest("qits/app", "1.0", manifestType, v1)
	const path, key = "/v2/r/qits/app/manifests/1.0", "qits/app/manifests/1.0"
	accept := http.Header{"Accept": {manifestType, indexType + ", */*"}}
	check := func(got reply, body, digest, mediaType string) {
		t.Helper()
		c.want(got, 200, []byte(body))
		if got.header.Get("Docker-Content-Digest") != digest || got.header.Get("Content-Type") != mediaType {
			t.Fatal(got.header)
		}
	}
	for i := 1; i <= 2; i++ {
		check(c.do(t.Context(), "GET", path, accept), v1, d1, manifestType)
		if g.Count("GET", key) != i {
			t.Fatal("not asked upstream each time", g.Requests())
		}
	}
	if got := g.Accepts(); !slices.Equal(got[len(got)-1], accept["Accept"]) {
		t.Fatal("the client's Accept lines were not passed on as they are:", got)
	}
	// It is held under the digest that the tag answered.
	check(c.get("/v2/r/qits/app/manifests/"+d1), v1, d1, manifestType)
	if g.Count("GET", "qits/app/manifests/"+d1) != 0 {
		t.Fatal(g.Requests())
	}
	head := c.do(t.Context(), "HEAD", path, accept)
	check(head, "", d1, manifestType)
	if head.header.Get("Content-Length") != strconv.Itoa(len(v1)) || g.Count("HEAD", key) != 1 {
		t.Fatal(head.header, g.Requests())
	}

	// The tag moves, to a manifest list.
	v2 := `{"schemaVersion":2,"mediaType":"` + indexType + `","manifests":[]}`
	d2 := g.Manifest("qits/app", "1.0", indexType, v2)
	check(c.do(t.Context(), "GET", path, accept), v2, d2, indexType)
	check(c.get("/v2/r/qits/app/manifests/"+d2), v2, d2, indexType)

	// The upstream fails for longer than the budget: so does the tag.
	asked := g.Count("GET", key)
	g.FailWith(503)
	c.wantRefusal(c.get(path), 503, "UNKNOWN", "upstream 127.0.0.1 answered 503")
	if g.Count("GET", key) <= asked+1 {
		t.Fatal("not asked again meanwhile")
	}
	g.FailWith(0)
	g.Remove(key)
	c.wantRefusal(c.get(path), 404, "MANIFEST_UNKNOWN", "upstream 127.0.0.1 answered 404")
}

func TestBytesThatAreNotTheirDigestAreNeverStored(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	small := standin.Digest(content(4096))
	g.Put("qits/app/blobs/"+small, blobType, content(4096))
	for range 2 {
		c.wantRefusal(c.get("/v2/r/qits/app/blobs/"+small), 502, "DIGEST_INVALID", "upstream answered bytes that are not "+small)
	}
	if g.Count("GET", "qits/app/blobs/"+small) != 2 {
		t.Fatal(g.Requests())
	}

	// A large one has its head and most of its bytes before the lie is found.
	large := standin.Digest(content(2 << 20))
	g.Put("qits/app/blobs/"+large, blobType, content(2<<20))
	g.Handle("qits/app/blobs/sha256:"+strings.Repeat("c", 64), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(content(2 << 20)) // without a length
	})
	for _, digest := range []string{large, "sha256:" + strings.Repeat("c", 64)} {
		conn, err := net.Dial("tcp", c.listener.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(patience))
		_, _ = io.WriteString(conn, "GET /v2/r/qits/app/blobs/"+digest+" HTTP/1.1\r\nHost: a\r\n\r\n")
		if _, err := io.Copy(io.Discard, conn); !errors.Is(err, syscall.ECONNRESET) {
			t.Error("not a reset:", err)
		}
		_ = conn.Close()
	}

	manifest := standin.Digest([]byte(`{"schemaVersion":2}`))
	g.Put("qits/app/manifests/"+manifest, manifestType, []byte(`{"schemaVersion":3}`))
	c.wantRefusal(c.get("/v2/r/qits/app/manifests/"+manifest), 502, "DIGEST_INVALID", "upstream answered bytes that are not "+manifest)
	if held := c.store.HeldDigests(); len(held) != 0 {
		t.Fatal(held)
	}
}

func TestEveryWriteIsRefusedWith405AndNothingReachesUpstream(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	digest := g.Blob("qits/app", content(64))
	for _, method := range []string{"PUT", "POST", "PATCH", "DELETE", "OPTIONS", "TRACE", "BREW"} {
		for _, path := range []string{"/v2/r/qits/app/blobs/" + digest, "/v2/r/qits/app/manifests/latest",
			"/v2/r/qits/app/blobs/uploads/", "/v2/", "/v2/r/Bad/x"} {
			c.wantRefusal(c.do(t.Context(), method, path, nil), 405, "UNSUPPORTED",
				"this cache is read-only: only GET and HEAD are served")
		}
	}
	long := strings.Repeat("x", 128)
	for path, want := range map[string][3]string{
		"/v2/r/qits/app/blobs/uploads":           {"405", "UNSUPPORTED", "this cache serves manifests and blobs, nothing else"},
		"/v2/r/qits/app/blobs/uploads/":          {"405", "UNSUPPORTED", "this cache serves manifests and blobs, nothing else"},
		"/v2/r/qits/app/blobs/uploads/0b6c":      {"405", "UNSUPPORTED", "this cache serves manifests and blobs, nothing else"},
		"/v2/r/qits/app/tags/list?n=100":         {"405", "UNSUPPORTED", "this cache serves manifests and blobs, nothing else"},
		"/v2/x/tags/list":                        {"405", "UNSUPPORTED", "this cache serves manifests and blobs, nothing else"},
		"/v2/_catalog":                           {"405", "UNSUPPORTED", "this cache serves manifests and blobs, nothing else"},
		"/v2/x/qits/app/manifests/latest":        {"404", "NAME_UNKNOWN", "this cache serves /v2/r/ only"},
		"/v2/m/hub/library/alpine/manifests/3":   {"404", "NAME_UNKNOWN", "this cache serves /v2/r/ only"},
		"/v2//":                                  {"404", "NAME_UNKNOWN", "this cache serves /v2/r/ only"},
		"/v2/r/":                                 {"404", "NAME_UNKNOWN", "not a manifest or blob path"},
		"/v2/r/qits/app":                         {"404", "NAME_UNKNOWN", "not a manifest or blob path"},
		"/v2/r/qits/app/manifests/":              {"404", "NAME_UNKNOWN", "not a manifest or blob path"},
		"/elsewhere":                             {"404", "NAME_UNKNOWN", "this cache serves the registry API under /v2/ only"},
		"/v2x":                                   {"404", "NAME_UNKNOWN", "this cache serves the registry API under /v2/ only"},
		"/v2/r/Qits/App/manifests/latest":        {"400", "NAME_INVALID", "not a repository name: Qits/App"},
		"/v2/r/a/../b/manifests/latest":          {"400", "NAME_INVALID", "not a repository name: a/../b"},
		"/v2/r/a%2Fb/manifests/latest":           {"400", "NAME_INVALID", "not a repository name: a%2Fb"},
		"/v2/r/a//b/manifests/latest":            {"400", "NAME_INVALID", "not a repository name: a//b"},
		"/v2/r/qits/app/blobs/latest":            {"400", "DIGEST_INVALID", "not a sha256 digest: latest"},
		"/v2/r/a/blobs/sha256:" + digest[8:]:     {"400", "DIGEST_INVALID", "not a sha256 digest: sha256:" + digest[8:]},
		"/v2/r/a/manifests/SHA256:" + digest[7:]: {"400", "MANIFEST_INVALID", "not a sha256 digest or a tag: SHA256:" + digest[7:]},
		"/v2/r/a/manifests/a&b":                  {"400", "MANIFEST_INVALID", "not a sha256 digest or a tag: a&b"},
		"/v2/r/a/manifests/" + long + "x":        {"400", "MANIFEST_INVALID", "not a sha256 digest or a tag: " + long + "x"},
		"/v2/r/a/manifests/-x":                   {"400", "MANIFEST_INVALID", "not a sha256 digest or a tag: -x"},
	} {
		status, _ := strconv.Atoi(want[0])
		c.wantRefusal(c.get(path), status, want[1], want[2])
		if head := c.head(path); head.err != nil || head.status != status || len(head.body) != 0 {
			t.Error("HEAD", path, head)
		}
	}
	for _, base := range []string{"/v2/", "/v2", "/v2/?a=b"} {
		got := c.get(base)
		c.want(got, 200, []byte("{}"))
		if got.header.Get("Docker-Distribution-Api-Version") != "registry/2.0" || got.header.Get("Content-Type") != "application/json" {
			t.Error(got.header)
		}
	}
	if len(g.Requests())+len(g.TokenRequests()) != 0 {
		t.Fatal(g.Requests())
	}
	// Names and tags at their limits are asked for.
	for _, path := range []string{"a__b.c/d--e/f_g/manifests/" + long, "0/manifests/_"} {
		c.wantRefusal(c.get("/v2/r/"+path), 404, "MANIFEST_UNKNOWN", "upstream 127.0.0.1 answered 404")
		if g.Count("GET", path) != 1 {
			t.Error(g.Requests())
		}
	}
}

func TestUpstreamRefusalsPassThroughAndAConnectionFailureIs502(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	blob := "/v2/r/qits/app/blobs/sha256:" + strings.Repeat("a", 64)
	const tag = "/v2/r/hub/library/nothing/manifests/1"
	c.wantRefusal(c.get(blob), 404, "BLOB_UNKNOWN", "upstream 127.0.0.1 answered 404")
	c.wantRefusal(c.get(tag), 404, "MANIFEST_UNKNOWN", "upstream 127.0.0.1 answered 404")
	// Java: refusalsOtherThanAGatewayErrorPassThroughAfterOneRequest, its answers.
	for status, code := range map[int]string{401: "UNAUTHORIZED", 403: "DENIED", 429: "TOOMANYREQUESTS", 500: "UNKNOWN", 302: "UNKNOWN"} {
		g.FailWith(status)
		for _, path := range []string{blob, tag, "/v2/r/a/manifests/sha256:" + strings.Repeat("b", 64)} {
			text := "upstream 127.0.0.1 answered " + strconv.Itoa(status)
			got := c.get(path)
			c.wantRefusal(got, status, code, text)
			head := c.head(path)
			c.want(head, status, nil)
			if head.header.Get("Content-Length") != strconv.Itoa(len(got.body)) {
				t.Error(head.header)
			}
			for _, r := range []reply{got, head} {
				if len(r.header.Values("WWW-Authenticate")) != 0 {
					t.Error("the upstream's challenge was passed on")
				}
			}
		}
	}

	c = startCache(t, "http://"+closedPort(t), options{})
	for _, path := range []string{blob, tag} {
		got := c.get(path)
		if c.want(got, 502, nil); got.code() != "UNKNOWN" || !strings.Contains(string(got.body), "upstream 127.0.0.1 failed: ") {
			t.Fatal(string(got.body))
		}
		c.want(c.head(path), 502, nil)
	}
	if !strings.Contains(c.log.String(), "giving up after 2") {
		t.Error("the budget was not waited out")
	}
}

func TestAnUpstreamThatRefusesConnectionsAtFirstIsWaitedForAndTheClientSeesNothing(t *testing.T) {
	address := closedPort(t)
	c := startCache(t, "http://"+address, options{})
	b := content(2048)
	got := c.start("/v2/r/qits/app/blobs/" + standin.Digest(b))
	eventually(t, "the first attempt failed", func() bool { return strings.Contains(c.log.String(), "attempt 1") })
	g, err := standin.StartRegistry(address)
	if err != nil {
		t.Skip("somebody took the port: ", err)
	}
	defer g.Close()
	g.Blob("qits/app", b)
	// It may have been asked just before the blob was there.
	if r := within(t, got, "the pull"); r.status != 404 {
		c.want(r, 200, b)
	}
}

func TestAGatewayErrorUpstreamIsRetriedUntilTheRegistryAnswersTheClient(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	b := []byte(`{"schemaVersion":2}`)
	digest := g.Manifest("qits/app", "1.0", manifestType, string(b))
	for _, status := range []int{502, 503, 504} {
		asked := g.Count("GET", "qits/app/manifests/1.0")
		g.FailNext(2, status)
		c.want(c.get("/v2/r/qits/app/manifests/1.0"), 200, b)
		if g.Count("GET", "qits/app/manifests/1.0") != asked+3 {
			t.Fatal(g.Requests())
		}
	}
	g.FailNext(2, 503)
	c.want(c.head("/v2/r/qits/app/blobs/"+g.Blob("qits/app", content(9))), 200, nil)
	if !c.holds(digest) || len(c.store.HeldDigests()) != 1 {
		t.Fatal(c.store.HeldDigests())
	}
}

func TestTheImageMirrorIsReachedUnderItsSlugAndARedirectedBlobLosesTheBearer(t *testing.T) {
	g := newStandIn(t)
	c := startCache(t, g.URL(), options{})
	manifest := `{"schemaVersion":2}`
	digest := g.Manifest("hub/library/alpine", "3.22", manifestType, manifest)
	got := c.get("/v2/r/hub/library/alpine/manifests/3.22")
	c.want(got, 200, []byte(manifest))
	if got.header.Get("Docker-Content-Digest") != digest || g.Count("GET", "hub/library/alpine/manifests/3.22") != 1 {
		t.Fatal(got.header, g.Requests())
	}
	layer := content(1500 * 1024)
	c.want(c.get("/v2/r/hub/library/alpine/blobs/"+g.BlobInStorage("hub/library/alpine", layer)), 200, layer)
	if !slices.Equal(g.StorageAuthorizations(), []string{""}) {
		t.Fatal(g.StorageAuthorizations())
	}
}

func TestAboveItsCapTheCacheEvictsTheLeastRecentlyRead(t *testing.T) {
	g := newStandIn(t)
	const size = 100 * 1024
	o := options{dir: t.TempDir(), maxBytes: size * 5 / 2}
	c := startCache(t, g.URL(), o)
	var digests []string
	get := func(i int) {
		t.Helper()
		c.want(c.get("/v2/r/qits/app/blobs/"+digests[i]), 200, nil)
		c.running.Wait() // the handler, and its pin with it, may outlast the answer
	}
	holds := func(a, b, last bool) {
		t.Helper()
		if got := []bool{c.holds(digests[0]), c.holds(digests[1]), c.holds(digests[2])}; !slices.Equal(got, []bool{a, b, last}) {
			t.Fatal(got)
		}
	}
	for range 3 {
		digests = append(digests, g.Blob("qits/app", content(size)))
	}
	get(0)
	get(1)
	get(0)
	get(2)
	holds(true, false, true)
	get(1)
	holds(false, true, true)
	if g.Count("GET", "qits/app/blobs/"+digests[1]) != 2 || c.store.TotalBytes() > o.maxBytes {
		t.Fatal(g.Requests(), c.store.TotalBytes())
	}
	c.close()
	c = startCache(t, g.URL(), o)
	get(2)
	if g.Count("GET", "qits/app/blobs/"+digests[2]) != 1 {
		t.Fatal("not held after a restart")
	}
}

func TestAnImagesOnlyMirrorServesLiveAndItsReadinessAndTheProbeFindsIt(t *testing.T) {
	c := startCache(t, "http://"+closedPort(t), options{})
	for path, status := range map[string]int{"/live": 200, "/ready": 200, "/ready/images": 200, "/ready/git": 503, "/ready/artifacts": 503} {
		c.want(c.get(path), status, nil)
	}
	_, port, _ := net.SplitHostPort(c.listener.Listener.Addr().String())
	env := map[string]string{settings.Git: "false", settings.Images: "true",
		settings.ImagesBindAddress: "127.0.0.1", settings.ImagesPort: port}
	var out bytes.Buffer
	if probe.Run(func(name string) string { return env[name] }, &out) != probe.Live {
		t.Error(out.String())
	}
}

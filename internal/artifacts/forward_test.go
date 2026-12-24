package artifacts

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ArtifactsProxyTest.aModelFileKeepsItsHeadersLengthAndBytesOnGetAndHead
func TestAModelFileKeepsItsHeadersLengthAndBytes(t *testing.T) {
	m := newMirror(t)
	body := `{"tarball":"` + m.URL + `/x.tgz"}`
	sent := map[string]string{
		"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body)), "ETag": `"abc"`,
		"Accept-Ranges": "bytes", "X-Repo-Commit": "0123abc", "X-Linked-Etag": `"def"`, "X-Linked-Size": "652000000",
		"X-Error-Code": "EntryNotFound", "X-Error-Message": "Entry not found", "Cache-Control": "no-store",
		"Last-Modified": "Mon, 01 Jan 2024 00:00:00 GMT",
	}
	m.handle(model, func(w http.ResponseWriter, _ *http.Request) {
		for name, value := range sent {
			w.Header().Set(name, value)
		}
		w.Header().Set("Set-Cookie", "a=b")
		_, _ = io.WriteString(w, body)
	})
	for method, want := range map[string]string{"GET": body, "HEAD": ""} {
		got := m.send(method, model)
		got.is(t, 200, want)
		for name, value := range sent {
			if got.header.Get(name) != value {
				t.Error(method, name, got.header)
			}
		}
		if len(got.header) != len(sent)+1 { // Date
			t.Error(got.header)
		}
	}
}

// ArtifactsProxyTest.aPartOfAModelFileIsRelayedAndNeverStoredAsTheWhole
func TestAPartOfAModelFileIsRelayedAndNeverStored(t *testing.T) {
	m := newMirror(t)
	m.handle(model, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Range") == "":
			_, _ = io.WriteString(w, "whole file")
		case r.Header.Get("Range") == "bytes=4-" && r.Header.Get("If-Range") == `"abc"`:
			w.Header().Set("Content-Range", "bytes 4-9/10")
			w.WriteHeader(206)
			_, _ = io.WriteString(w, "e file")
		default:
			w.Header().Set("Content-Range", "bytes */10")
			w.WriteHeader(416)
			_, _ = io.WriteString(w, "no")
		}
	})
	part := m.get(model, "Range", "bytes=4-", "If-Range", `"abc"`)
	part.is(t, 206, "e file")
	if part.header.Get("Content-Range") != "bytes 4-9/10" || part.header.Get("Content-Length") != "6" {
		t.Error(part.header)
	}
	beyond := m.get(model, "Range", "bytes=10-")
	beyond.is(t, 416, "no")
	if beyond.header.Get("Content-Range") != "bytes */10" {
		t.Error(beyond.header)
	}
	for range 2 {
		m.get(model).is(t, 200, "whole file")
	}
	if m.hits(model) != 4 {
		t.Error(m.hits(model))
	}
}

// ArtifactsProxyTest.aRangeOfACacheableOrRewrittenPathIsStillAnsweredWithTheWholeFile
func TestARangeOfACacheableOrRewrittenPathIsAnsweredWithTheWhole(t *testing.T) {
	m := newMirror(t)
	for path, hits := range map[string]int{jar: 1, lodash: 2} {
		m.answer(path, 200, "a/b", "whole")
		for range 2 {
			m.get(path, "Range", "bytes=2-", "If-Range", `"e"`).is(t, 200, "whole")
		}
		asked := m.asked(path)
		if len(asked) != hits {
			t.Error(path, asked)
		}
		for _, r := range asked {
			if r.header["Range"] != nil || r.header["If-Range"] != nil {
				t.Error(path, r)
			}
		}
	}
}

// ArtifactsProxyTest.aPypiIndexIsAnsweredByTheAcceptOfEachRequest
func TestAPyPIIndexIsAnsweredByTheAcceptOfEachRequest(t *testing.T) {
	m := newMirror(t)
	const index = "/artifacts/pypi/pypi/simple/pypi-simple-index/"
	m.handle(index, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", r.Header.Get("Accept"))
		_, _ = io.WriteString(w, r.Header.Get("Accept"))
	})
	for _, accept := range []string{"application/vnd.pypi.simple.v1+json", "text/html"} {
		got := m.get(index, "Accept", accept, "Authorization", "Bearer lease-secret")
		got.is(t, 200, accept)
		if got.header.Get("Content-Type") != accept {
			t.Error(got.header)
		}
	}
	for _, r := range m.asked(index) {
		if r.header.Get("Authorization") != "Bearer mirror-token-1" {
			t.Error(r)
		}
	}
}

// ArtifactsProxyTest.theNextPageOfAListingIsReadThroughTheMirror
func TestTheNextPageOfAListingIsReadThroughTheMirror(t *testing.T) {
	m := newMirror(t)
	const tree = "/artifacts/huggingface/hf/api/models/ns/model/tree/main"
	const next = tree + "?cursor=a%3D"
	local := "http://" + m.address + here + next
	for link, want := range map[string]string{
		"<" + m.URL + next + `>; rel="next"`:      "<" + local + `>; rel="next"`,
		"<" + next + `>; rel="next"`:              "<" + local + `>; rel="next"`,
		`<?cursor=a%3D>; rel="next"`:              `<?cursor=a%3D>; rel="next"`,
		"<https://elsewhere.example" + next + ">": "<https://elsewhere.example" + next + ">",
		"<//elsewhere.example" + next + ">":       "<//elsewhere.example" + next + ">",
		"</>, <" + next + ">, <" + next + ">":     "</>, <" + local + ">, <" + local + ">",
	} {
		m.handle(tree, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Link", link) })
		if got := m.get(tree).header.Get("Link"); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// ArtifactsProxyTest.aModelFileIsStreamedAsItArrivesForLongerThanTheTimeout
func TestAModelFileIsStreamedAsItArrivesForLongerThanTheLimit(t *testing.T) {
	const limit = time.Second
	m := newMirror(t, func(l *limits) { l.upstream = limit })
	read := make(chan struct{})
	m.handle(model, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "7")
		_, _ = io.WriteString(w, "0")
		flush(w)
		<-read // the first byte reached the client before there was a second
		for i := range 6 {
			time.Sleep(limit / 4)
			_, _ = io.WriteString(w, strconv.Itoa(i+1))
			flush(w)
		}
	})
	resp, err := m.open(t.Context(), "GET", model)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	first := make([]byte, 1)
	if _, err := io.ReadFull(resp.Body, first); err != nil || first[0] != '0' {
		t.Fatal(first, err)
	}
	close(read)
	if rest, err := io.ReadAll(resp.Body); string(rest) != "123456" || err != nil {
		t.Fatal(string(rest), err)
	}
}

// ArtifactsProxyTest.aTransferThatBreaksUpstreamIsCutForTheClient
func TestATransferThatBreaksUpstreamIsCutForTheClient(t *testing.T) {
	m := newMirror(t)
	const head = "HTTP/1.1 200 OK\r\nETag: \"abc\"\r\n"
	for _, text := range []string{
		head + "Content-Length: 1000\r\n\r\n0123456789",
		head + "Transfer-Encoding: chunked\r\n\r\na\r\n0123456789\r\n",
	} {
		m.sends(model, text)
		if got := m.get(model); got.status != 200 || got.body != "0123456789" || got.err == nil {
			t.Error(got)
		}
		// A client of HTTP/1.0 has only the connection's end to go by.
		_, r := m.raw("GET " + here + model + " HTTP/1.0\r\n\r\n")
		if all, err := io.ReadAll(r); !errors.Is(err, net.ErrClosed) && err == nil {
			t.Errorf("a clean end after %q", all)
		}
	}
	// Before the first byte the client can still be told, whatever the kind.
	m.sends(model, head+"Content-Length: 1000\r\n\r\n")
	m.sends(lodash, head+"Content-Type: application/json\r\nContent-Length: 1000\r\n\r\n0123456789")
	for _, path := range []string{model, lodash} {
		got := m.get(path)
		got.is(t, 502, "the upstream failed: unexpected EOF\n")
		if got.header.Get("ETag") != "" || got.header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Error(got.header)
		}
	}
	if !strings.Contains(m.log.String(), "artifacts: "+model+" ended early: unexpected EOF") {
		t.Error(m.log)
	}
}

func TestAnUpstreamThatDoesNotAnswerIsA502(t *testing.T) {
	m := newMirror(t, func(l *limits) { l.upstream = 200 * time.Millisecond })
	m.handle(metadata, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	m.get(metadata).is(t, 502, "the upstream could not be reached: the upstream did not answer within 0.2 s\n")
	if m.hits(metadata) != 1 {
		t.Error("asked again after a whole limit: ", m.hits(metadata))
	}
	begun, _ := m.slowly(model)
	got := m.get(model)
	within(t, begun, "the answer")
	if got.body != "whole" || got.err == nil {
		t.Error(got)
	}
}

// As java.net.http does: on a kept connection net/http does it by itself, on a
// new one it does not.
func TestAConnectionThatBringsNothingIsTriedOnceMore(t *testing.T) {
	m := newMirror(t)
	for _, path := range []string{jar, metadata} {
		m.handle(path, func(w http.ResponseWriter, _ *http.Request) {
			if m.hits(path) == 1 {
				panic(http.ErrAbortHandler)
			}
			_, _ = io.WriteString(w, "x")
		})
		m.get(path).is(t, 200, "x")
	}
	m.handle(lodash, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	if got := m.get(lodash); got.status != 502 {
		t.Error(got)
	}
	if n := m.hits(lodash); n < 2 || n > 3 { // 3 when the first went over a kept connection
		t.Error(n)
	}
}

func TestAClientThatLeavesEndsItsForwardedRequest(t *testing.T) {
	m := newMirror(t)
	begun, _ := m.slowly(model)
	ctx, leave := context.WithCancel(t.Context())
	resp, err := m.open(ctx, "GET", model)
	if err != nil {
		t.Fatal(err)
	}
	within(t, begun, "the answer")
	leave()
	_ = resp.Body.Close()
	within(t, begun, "the upstream request's end")
	eventually(t, "the handler's end", func() bool { return m.running.Load() == 0 })
	if strings.Contains(m.log.String(), "ended early") {
		t.Error(m.log)
	}
}

func TestWhatAForwardedRequestTells(t *testing.T) {
	m := newMirror(t)
	m.handle(metadata, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"e"` {
			w.Header().Set("ETag", `"e"`)
			w.WriteHeader(http.StatusNotModified)
		}
	})
	got := m.get(metadata, "If-None-Match", `"e"`, "If-Modified-Since", "then", "Accept", "x/y",
		"Accept-Encoding", "gzip", "Range", "bytes=1-", "If-Range", "x", "Authorization", "Bearer lease-secret",
		"Cookie", "a=b", "User-Agent", "npm", "If-Match", "z")
	got.is(t, 304, "")
	if got.header.Get("ETag") != `"e"` {
		t.Error(got.header)
	}
	m.get(metadata, "Accept", " ").is(t, 200, "")
	asked := m.asked(metadata)
	want := map[string]string{
		"If-None-Match": `"e"`, "If-Modified-Since": "then", "Accept": "x/y",
		"Authorization": "Bearer mirror-token-1", "User-Agent": "qits-mirror-node/dev",
	}
	for name, value := range want {
		if asked[0].header.Get(name) != value {
			t.Error(name, asked[0].header)
		}
	}
	if len(asked[0].header) != len(want) || len(asked[1].header) != 2 {
		t.Error(asked)
	}
}

func TestARedirectIsPassedOn(t *testing.T) {
	m := newMirror(t)
	for _, location := range []string{"https://e.example/x?sig=1&b=%2F", "/a", "https://e.example/%zz?sig=1"} {
		for _, path := range []string{model, metadata, jar} {
			m.handle(path, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusFound)
				_, _ = io.WriteString(w, "moved")
			})
			got := m.get(path)
			got.is(t, 302, "moved")
			if got.header.Get("Location") != location {
				t.Error(got.header)
			}
		}
	}
	m.nothingLeft(jar)
}

func TestWhatOfAPackumentIsRewritten(t *testing.T) {
	m := newMirror(t, func(l *limits) { l.rewrite = 1000 })
	local := "http://" + m.address + here
	respond := func(contentType, encoding string, status int, body string, length bool) {
		m.handle(lodash, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			if encoding != "" {
				w.Header().Set("Content-Encoding", encoding)
			}
			if length {
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			}
			w.WriteHeader(status)
			flush(w)
			_, _ = io.WriteString(w, body)
		})
	}
	body := packument(m.URL)
	pad := func(n int) string { return body + strings.Repeat(" ", n-len(body)) }
	for _, length := range []bool{true, false} {
		respond("Application/Vnd.x+JSON; charset=utf-8", "identity", 200, pad(1000), length)
		m.get(lodash).is(t, 200, packument(local)+strings.Repeat(" ", 1000-len(body)))
		// One byte more, and it goes out as it came.
		for _, size := range []int{1001, 200_000} {
			respond("application/json", "", 200, pad(size), length)
			m.get(lodash).is(t, 200, pad(size))
		}
		respond("application/json", "", 404, body, length)
		m.get(lodash).is(t, 404, body)
		respond("text/plain", "", 200, body, length)
		m.get(lodash).is(t, 200, body)
		respond("application/json", "gzip", 200, body, length)
		got := m.get(lodash)
		got.is(t, 200, body)
		if got.header.Get("Content-Encoding") != "gzip" {
			t.Error(got.header)
		}
	}
	if !strings.Contains(m.log.String(), "artifacts: "+lodash+" is over 1000 bytes; forwarded without rewriting") {
		t.Error(m.log)
	}
	// The length of a rewritten answer is not known to a HEAD.
	respond("application/json", "", 200, body, true)
	if got := m.send(http.MethodHead, lodash); got.status != 200 || got.header["Content-Length"] != nil {
		t.Error(got)
	}
	respond("text/plain", "", 200, body, true)
	if got := m.send(http.MethodHead, lodash); got.header.Get("Content-Length") != strconv.Itoa(len(body)) {
		t.Error(got)
	}
	// Without a usable name of the mirror there is nothing to point at.
	respond("application/json", "", 200, body, true)
	for _, request := range []string{"HTTP/1.0\r\n\r\n", "HTTP/1.1\r\nHost: a_b\r\nConnection: close\r\n\r\n"} {
		_, r := m.raw("GET " + here + lodash + " " + request)
		if all, err := io.ReadAll(r); err != nil || !strings.HasSuffix(string(all), "\r\n\r\n"+body) {
			t.Errorf("%q %v", all, err)
		}
	}
}

func TestOnlySoManyBodiesAreRewrittenAtOnce(t *testing.T) {
	m := newMirror(t, func(l *limits) { l.rewriteWait = 200 * time.Millisecond })
	begun, next := make(chan struct{}, 10), make(chan struct{})
	const slow = "/artifacts/npm/npmjs/slow"
	m.handle(slow, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		flush(w)
		begun <- struct{}{}
		<-next
		_, _ = io.WriteString(w, packument(m.URL))
	})
	m.answer(lodash, 200, "application/json", packument(m.URL))
	held := m.gets(rewritesAtOnce, slow)
	for range rewritesAtOnce {
		within(t, begun, "a slow packument")
	}
	eventually(t, "the slots", func() bool { return len(m.proxy.rewrites) == rewritesAtOnce })
	// As Java: after the wait it goes out as it came, with its length.
	got := m.get(lodash)
	got.is(t, 200, packument(m.URL))
	if got.header.Get("Content-Length") != strconv.Itoa(len(got.body)) {
		t.Error(got.header)
	}
	close(next)
	for range rewritesAtOnce {
		within(t, held, "an answer").is(t, 200, packument("http://"+m.address+here))
	}
	m.get(lodash).is(t, 200, packument("http://"+m.address+here))
}

func TestASlowReaderKeepsNoOneFromARewrite(t *testing.T) {
	m := newMirror(t, func(l *limits) { l.rewriteWait = patience })
	const big = "/artifacts/npm/npmjs/big"
	m.answer(big, 200, "application/json", packument(m.URL)+strings.Repeat(" ", 16<<20))
	for range rewritesAtOnce + 1 {
		_, r := m.raw("GET " + here + big + " HTTP/1.1\r\nHost: node\r\n\r\n")
		if _, err := r.ReadByte(); err != nil { // and never another
			t.Fatal(err)
		}
	}
	m.answer(lodash, 200, "application/json", packument(m.URL))
	m.get(lodash).is(t, 200, packument("http://"+m.address+here))
}

// Compared with Vert.x's HostAndPort on 300,000 generated headers.
func TestTheMirrorsOwnNameIsTheHostHeader(t *testing.T) {
	for header, want := range map[string]string{
		"a": "a", "a:1": "a:1", "a:0": "a", "a:": "a", "a:080": "a:80", "a:65535": "a:65535", "X.y-z:5": "X.y-z:5",
		"[::1]": "[::1]", "[::1]:80": "[::1]:80", "[::1]:": "[::1]", "192.168.0.1:47380": "192.168.0.1:47380",
		"": "", "a:65536": "", "a_b": "", ":80": "", "a:+5": "", "a:b": "", "::1": "", "[zz]": "", "u@a": "", "a$1": "",
	} {
		if got, ok := ownHost(header); got != want || ok != (want != "") {
			t.Error(header, got, ok)
		}
	}
}

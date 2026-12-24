package inventory

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
)

func quoted(s string) string { return `"` + s + `"` }

// Each odd list must delete nothing, and say why.
func TestAnOddListDeletesNothing(t *testing.T) {
	j, p := quoted(jar), quoted(pom)
	one := func(entries, next string) string { return `{"paths":[` + entries + `],"next":` + next + `}` }
	for name, c := range map[string]struct {
		why   string
		pages []string
	}{
		"an empty body":               {"not a JSON object", []string{""}},
		"an empty body in the middle": {"not a JSON object", []string{one(j, j), ""}},
		"null":                        {"not a JSON object", []string{"null"}},
		"an array":                    {"not a JSON object", []string{"[" + j + "]"}},
		"a page cut short":            {"not a JSON object", []string{`{"paths":[` + j}},
		"something after the page":    {"not a JSON object", []string{one(j, "null") + one(p, "null")}},
		"next twice":                  {"not a JSON object", []string{`{"paths":[` + j + `],"next":` + j + `,"next":null}`}},
		"paths twice":                 {"not a JSON object", []string{`{"paths":[` + j + `],"paths":[` + p + `],"next":null}`}},
		"bytes that are not UTF-8":    {"not a JSON object", []string{one(quoted("/artifacts/\xff"), "null")}},
		"half a surrogate pair":       {"not a JSON object", []string{one(quoted(`/artifacts/\ud800`), "null")}},
		"no entry at all":             {"names nothing at all", []string{one("", "null")}},
		"paths is null":               {"no paths array", []string{`{"paths":null,"next":null}`}},
		"paths is an object":          {"no paths array", []string{`{"paths":{},"next":null}`}},
		"paths is a string":           {"no paths array", []string{`{"paths":` + j + `,"next":null}`}},
		"another case":                {"no paths array", []string{`{"Paths":[` + j + `],"next":null}`}},
		"the other list":              {"no paths array", []string{`{"digests":["` + otherDigest + `"],"next":null}`}},
		"no next":                     {"no next cursor", []string{one(j, j), `{"paths":[` + p + `],"NEXT":null}`}},
		"an entry that is null":       {"an odd entry", []string{one(j+",null", "null")}},
		"an empty entry":              {"an odd entry", []string{one(j+`,""`, "null")}},
		"an entry that is an array":   {"not a string", []string{one("["+j+"]", "null")}},
		"no leading slash":            {"an odd entry", []string{one(quoted(jar[1:]), "null")}},
		"a volume path":               {"an odd entry", []string{one(quoted(strings.TrimPrefix(jar, "/artifacts")), "null")}},
		"a whole url":                 {"an odd entry", []string{one(quoted("http://h"+jar), "null")}},
		"a path that leaves":          {"an odd entry", []string{one(quoted("/artifacts/../../etc/passwd"), "null")}},
		"a path with two slashes":     {"an odd entry", []string{one(quoted("/artifacts//maven/x"), "null")}},
		"a directory":                 {"an odd entry", []string{one(quoted("/artifacts/maven/"), "null")}},
		"an escaped path":             {"an odd entry", []string{one(quoted("/artifacts/npm/npm/%40qits/x/-/x-1.0.0.tgz"), "null")}},
		"a NUL":                       {"an odd entry", []string{one(quoted(`/artifacts/x\u0000`), "null")}},
		"next is false":               {"does not move on", []string{one(j, "false")}},
		"next is a number":            {"does not move on", []string{one(j, "2")}},
		"next is empty":               {"does not move on", []string{one(j, `""`)}},
		"next skips ahead":            {"does not move on", []string{one(j, p), one(p, "null")}},
		"next goes back":              {"does not move on", []string{one(j, j), one(p, j)}},
		"an empty page in the middle": {"does not move on", []string{one(j, j), one("", p), one(p, "null")}},
		"a page again":                {"a second time", []string{one(j, j), one(j, "null")}},
		"pages that overlap":          {"a second time", []string{one(j, j), one(p, p), one(j, "null")}},
		"an entry twice on a page":    {"a second time", []string{one(j+","+j, "null")}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			held := []string{w.cached(goneJar, old), w.cached(jar, old), w.cached(pom, old)}
			w.answers(files, 200, c.pages...)
			w.refuses(w.syncRegistry(), w.server.URL+files.path, c.why)
			w.stays(held...)
			if n := len(w.requests(files)); n > len(c.pages) {
				t.Error("asked on after the odd page:", n)
			}
		})
	}
}

// qits-artifacts decodes the path of a Maven PUT and lists the file as it is stored.
func TestAPercentSignInANameIsNotOdd(t *testing.T) {
	for _, name := range []string{"100%.jar", "a%b.jar", "%zz.jar", "%4", "50%-off%.jar"} {
		w := newWorld(t)
		gone, kept := w.cached(goneJar, old), w.cached(jar, old)
		w.answers(files, 200, `{"paths":["`+jar+`","/artifacts/maven/maven/x/`+name+`"],"next":null}`)
		w.syncRegistry()
		w.stays(kept)
		if _, err := os.Stat(gone); err == nil {
			t.Errorf("%s stopped the clean-up: %s", name, w.log)
		}
	}
}

func TestAnOddDigestDeletesNothing(t *testing.T) {
	for _, odd := range []string{
		"", hexOf("a"), "sha256:", "sha256:" + hexOf("A"), "sha256:" + hexOf("a")[1:], "sha256:" + hexOf("a") + "0",
		"sha256:" + hexOf("a") + `\n`, " sha256:" + hexOf("a"), "qits/x@sha256:" + hexOf("a"), "sha512:" + hexOf("a"), "md5:" + hexOf("a"),
	} {
		w := newWorld(t)
		w.held(hexOf("a"), old, false)
		w.answers(digests, 200, `{"digests":["`+otherDigest+`","`+odd+`"],"next":null}`)
		w.refuses(w.syncImages(w.openImages()), "an odd entry")
		w.stays(w.blob(hexOf("a")))
	}
}

func TestAnImageMayNameLongerDigests(t *testing.T) {
	w := newWorld(t)
	w.held(hexOf("a"), old, false)
	w.digests("sha256:"+hexOf("a"), "sha384:"+strings.Repeat("b", 96), "sha512:"+hexOf("b")+hexOf("b"))
	w.want(w.syncImages(w.openImages()), 1, 0, 0, 0)
}

// Answers that are odd below the JSON.
func TestABrokenAnswerDeletesNothing(t *testing.T) {
	whole := page("paths", nil, jar)
	raw := func(text string) http.HandlerFunc {
		return func(rw http.ResponseWriter, _ *http.Request) {
			c, _, err := http.NewResponseController(rw).Hijack()
			if err != nil {
				panic(err)
			}
			_, _ = io.WriteString(c, text)
			_ = c.Close()
		}
	}
	typed := func(status int, contentType string) http.HandlerFunc {
		return func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header()["Content-Type"] = []string{contentType}
			rw.WriteHeader(status)
			_, _ = io.WriteString(rw, whole)
		}
	}
	const head = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"
	for name, c := range map[string]struct {
		why    string
		answer http.HandlerFunc
	}{
		"shorter than its length": {"broke off", raw(fmt.Sprintf("%sContent-Length: %d\r\n\r\n%s", head, len(whole)+1, whole))},
		"chunks without an end":   {"broke off", raw(fmt.Sprintf("%sTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", head, len(whole), whole))},
		"cut by the end":          {"not a JSON object", raw(head + "\r\n" + whole[:len(whole)-1])},
		"no answer":               {"could not be read", raw("")},
		"a page of html":          {`its type is "text/html"`, typed(200, "text/html")},
		"no type":                 {`its type is ""`, typed(200, "")},
		"a part":                  {"answered 206", typed(206, "application/json")},
		"no content":              {"answered 204", func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(204) }},
		"a redirect to a good one": {"answered 302", func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Location", "/good")
			rw.WriteHeader(302)
		}},
		"compressed": {"not a JSON object", func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Encoding", "gzip")
			_, _ = rw.Write([]byte{0x1f, 0x8b, 8, 0})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.handle(files, c.answer)
			w.lists["/good"] = typed(200, "application/json")
			file := w.cached(goneJar, old)
			w.refuses(w.syncRegistry(), c.why)
			w.stays(file)
		})
	}
	w := newWorld(t)
	w.handle(files, typed(200, "application/json;charset=UTF-8"))
	w.cached(jar, old)
	w.want(w.syncRegistry(), 1, 0, 0, 0)
}

func TestAListThatStallsOrIsTooLargeDeletesNothing(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	s := w.sync(true, nil, time.Hour)
	s.reader.limits.Head, s.reader.limits.Idle = 300*time.Millisecond, 300*time.Millisecond
	w.handle(files, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	w.refuses(s.registry(), "did not answer within 0.3 s")
	w.handle(files, func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, `{"paths":[`)
		_ = http.NewResponseController(rw).Flush()
		<-r.Context().Done()
	})
	w.refuses(s.registry(), "sent nothing for 0.3 s")

	s = w.sync(true, nil, time.Hour)
	w.serve(files, 2, jar, pom, tgz)
	s.reader.maxEntries = 2
	w.refuses(s.registry(), "past 2 entries")
	s.reader.maxEntries = 3
	s.reader.maxPage = 40
	w.refuses(s.registry(), "over 40 bytes")
	w.stays(file)
	s.reader.maxPage = maxPage
	w.want(s.registry(), 0, 1, 0, 0)
}

func TestARefusedTokenIsReplacedOnce(t *testing.T) {
	w := newWorld(t)
	w.cached(jar, old)
	w.serve(files, 1, jar, pom)
	list := w.lists[files.path]
	refused := func(tokens ...string) {
		w.handle(files, func(rw http.ResponseWriter, r *http.Request) {
			for _, bad := range tokens {
				if r.Header.Get("Authorization") == "Bearer "+bad && r.URL.RawQuery != "" {
					rw.WriteHeader(401)
					return
				}
			}
			list(rw, r)
		})
	}
	refused("token-1")
	s := w.sync(true, nil, time.Hour)
	w.want(s.registry(), 1, 0, 0, 0)
	if got := w.requests(files); len(got) != 3 || !strings.HasSuffix(got[2], " Bearer token-2") {
		t.Error(got)
	}
	refused("token-2", "token-3", "token-4")
	w.refuses(s.registry(), "answered 401")
	if w.minted != 3 {
		t.Error(w.minted)
	}
}

func TestNoTokenDeletesNothing(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	w.files(jar)
	s := w.sync(true, nil, time.Hour)
	w.server.Close()
	w.refuses(s.registry(), "the token endpoint did not answer")
	w.stays(file)
}

// What a client downloads while the pages are read is on none of them.
func TestAFileStoredWhileTheListIsReadIsKept(t *testing.T) {
	w := newWorld(t)
	w.cached(jar, old)
	w.serve(files, 1, jar, pom)
	list := w.lists[files.path]
	w.handle(files, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" && !there(w.typeOf(goneJar)) {
			d, err := w.artifacts.Create(artifactstore.Registry, goneJar)
			if err == nil {
				err = d.Commit("")
			}
			if err != nil {
				t.Error(err)
			}
		}
		list(rw, r)
	})
	w.want(w.syncRegistry(), 1, 0, 1, 0)
}

func TestACacheThatCannotBeListedOrChanged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes everywhere")
	}
	w := newWorld(t)
	file := w.cached(goneJar, old)
	w.files(jar)
	directory := filepath.Dir(file)
	chmod := func(mode os.FileMode) {
		if err := os.Chmod(directory, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(file), 0o755) })
	chmod(0)
	w.refuses(w.syncRegistry(), "the cache could not be listed")
	chmod(0o555)
	w.want(w.syncRegistry(), 0, 0, 0, 1)
	if !strings.Contains(w.log.String(), "inventory sync: registry"+goneJar+" could not be deleted") {
		t.Error(w.log)
	}
	w.stays(file)

	w.held(hexOf("a"), old, false)
	images := w.openImages()
	w.digests(otherDigest)
	directory = w.blob("")
	t.Cleanup(func() { _ = os.Chmod(directory, 0o755) })
	chmod(0o555)
	w.want(w.syncImages(images), 0, 0, 0, 1)
	w.stays(w.blob(hexOf("a")))
}

func TestAPartThatIsOffIsNotSynced(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	w.held(hexOf("a"), old, false)
	w.files(jar)
	w.digests(otherDigest)
	images := w.openImages()

	w.sync(false, images, time.Hour).run()
	if w.stays(file); len(w.requests(files)) != 0 || there(w.blob(hexOf("a"))) {
		t.Error(w.asked)
	}
	w.held(hexOf("b"), old, false)
	images = w.openImages()
	w.asked = nil
	w.sync(true, nil, time.Hour).run()
	if w.stays(w.blob(hexOf("b"))); len(w.requests(digests)) != 0 || there(file) {
		t.Error(w.asked)
	}
	w.asked = nil
	off := w.sync(false, nil, time.Millisecond)
	off.Start()
	off.Stop()
	if len(w.asked) != 0 || strings.Contains(w.log.String(), "runs now") {
		t.Error(w.asked, w.log)
	}
}

func TestAStopEndsARunAndDeletesNothing(t *testing.T) {
	w := newWorld(t)
	file := w.cached(goneJar, old)
	reading := make(chan struct{})
	w.handle(files, func(_ http.ResponseWriter, r *http.Request) {
		close(reading)
		<-r.Context().Done()
	})
	s := w.sync(true, nil, time.Hour)
	s.Start()
	<-reading
	began := time.Now()
	s.Stop()
	if took := time.Since(began); took > stopLimit {
		t.Error(took)
	}
	s.Start()
	s.Stop()
	w.stays(file)
	if strings.Contains(w.log.String(), "inventory sync, ") {
		t.Error(w.log)
	}
}

// stopper stops a Sync as soon as it logs a line with text.
type stopper struct {
	sync *Sync
	text string
}

func (s *stopper) Write(p []byte) (int, error) {
	if strings.Contains(string(p), s.text) {
		s.sync.cancel()
	}
	return len(p), nil
}

func TestNoFileIsDeletedOnceStopped(t *testing.T) {
	for _, c := range []struct {
		text                       string
		filesDeleted, blobsDeleted int
	}{{"lists 1 paths", 0, 0}, {"deleted registry", 1, 0}, {"lists 1 digests", 2, 0}, {"deleted sha256", 2, 1}} {
		w := newWorld(t)
		cached := []string{w.cached(goneJar, old), w.cached(goneTgz, old)}
		blobs := []string{w.blob(hexOf("a")), w.blob(hexOf("b"))}
		w.held(hexOf("a"), old, false)
		w.held(hexOf("b"), old, false)
		w.files(jar)
		w.digests(otherDigest)
		s := w.sync(true, w.openImages(), time.Hour)
		s.c.Log = logging.New(&stopper{s, c.text}, slog.LevelDebug)
		s.run()
		if f, b := gone(cached), gone(blobs); f != c.filesDeleted || b != c.blobsDeleted {
			t.Errorf("stopped at %q: %d files and %d blobs deleted", c.text, f, b)
		}
	}
}

func gone(names []string) (n int) {
	for _, name := range names {
		if !there(name) {
			n++
		}
	}
	return n
}

func TestAPanicEndsOneRunAlone(t *testing.T) {
	w := newWorld(t)
	w.files(jar)
	w.cached(jar, old)
	s := w.sync(true, nil, time.Millisecond)
	tokens := s.reader.tokens
	s.reader.tokens = nil
	s.runLogged()
	s.reader.tokens = tokens
	s.runLogged()
	for _, line := range []string{`level=ERROR msg="inventory sync: the run failed"`, "registry files: 1 kept"} {
		if !strings.Contains(w.log.String(), line) {
			t.Error(w.log)
		}
	}
}

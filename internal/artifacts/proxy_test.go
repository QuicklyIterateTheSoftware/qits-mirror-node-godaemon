package artifacts

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
)

// The tests that name an ArtifactsProxyTest method are ports of it.

// ArtifactsProxyTest.aJarIsFetchedOnceAndThenServedWithItsTypeWhileTheUpstreamIsDown
func TestAJarIsFetchedOnceAndThenServedWhileTheUpstreamIsDown(t *testing.T) {
	m := newMirror(t)
	random := make([]byte, 300_000)
	_, _ = rand.New(rand.NewSource(7)).Read(random)
	body := string(random)
	m.answer(jar, 200, "application/java-archive", body)

	m.get(jar, "Authorization", "Bearer lease-secret").is(t, 200, body)
	asked := m.asked(jar)
	if len(asked) != 1 || !slices.Equal(asked[0].header["Authorization"], []string{"Bearer mirror-token-1"}) {
		t.Fatal(asked)
	}
	if want := "artifacts: cached registry" + jar + " (300000 bytes) in "; !strings.Contains(m.log.String(), want) {
		t.Error(m.log)
	}

	m.shut()
	second := m.get(jar)
	second.is(t, 200, body)
	if second.header.Get("Content-Type") != "application/java-archive" {
		t.Error(second.header)
	}
	head := m.send(http.MethodHead, jar)
	head.is(t, 200, "")
	if head.header.Get("Content-Length") != "300000" || head.header.Get("Content-Type") != "application/java-archive" {
		t.Error(head.header)
	}
	for _, path := range []string{strings.ReplaceAll(jar, "1.2.3", "1.2.4"), metadata} {
		if got := m.get(path); got.status != 502 {
			t.Error(path, got)
		}
	}
}

// ArtifactsProxyTest.concurrentMissesOfOnePathShareOneDownload
func TestConcurrentMissesOfOnePathShareOneDownload(t *testing.T) {
	m := newMirror(t)
	m.handle(jar, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, "slow jar")
	})
	answers := m.gets(5, jar)
	for range 5 {
		within(t, answers, "an answer").is(t, 200, "slow jar")
	}
	if m.hits(jar) != 1 {
		t.Fatal(m.hits(jar))
	}
}

// ArtifactsProxyTest.metadataAndPackumentsAreForwardedEveryTimeWithTheirTarballsPointedAtTheMirror
// and sameOriginUpstreamsRewritePackumentsToTheRequestedPart
func TestMetadataAndPackumentsAreForwardedEveryTimeWithTarballsPointedAtTheMirror(t *testing.T) {
	m := newMirror(t)
	const scoped = "/artifacts/npm/npm/@qits%2fangular"
	const angular = "/artifacts/npm/npm/@qits/angular/-/angular-1.0.0.tgz"
	m.answer(metadata, 200, "application/xml", "<metadata/>")
	m.answer(lodash, 200, "application/json", packument(m.URL))
	m.answer(tarball, 200, "application/octet-stream", "\x01\x02\x03")
	m.answer(scoped, 200, "application/vnd.npm.install-v1+json", `{"tarball": "`+m.URL+angular+`"}`)
	local := "http://" + m.address + here
	for range 2 {
		m.get(metadata).is(t, 200, "<metadata/>")
		got := m.get(lodash)
		got.is(t, 200, packument(local))
		if got.header.Get("Content-Length") != strconv.Itoa(len(got.body)) {
			t.Error(got.header)
		}
	}
	if m.hits(metadata) != 2 || m.hits(lodash) != 2 {
		t.Error(m.asked(""))
	}
	m.get(scoped).is(t, 200, `{"tarball": "`+local+angular+`"}`)
	for range 2 {
		m.get(tarball).is(t, 200, "\x01\x02\x03")
	}
	if m.hits(tarball) != 1 {
		t.Error(m.hits(tarball))
	}
}

func baselineOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return baselines + "/" + hex.EncodeToString(sum[:])
}

// ArtifactsProxyTest.aBaselineBlobIsFetchedOnceAndItsJsonIsNeverRewritten
func TestABaselineBlobIsFetchedOnceAndItsJSONIsNeverRewritten(t *testing.T) {
	m := newMirror(t)
	body := packument(m.URL) // as a forwarded answer its tarball url would change
	blob := baselineOf(body)
	m.answer(blob, 200, "application/json", body)
	for range 2 {
		got := m.get(blob)
		got.is(t, 200, body)
		if got.header.Get("Content-Type") != "application/json" {
			t.Error(got.header)
		}
	}
	if m.hits(blob) != 1 {
		t.Error(m.hits(blob))
	}
	if _, err := os.Stat(filepath.Join(m.proxy.Store.Root(), "mirror", blob)); err != nil {
		t.Error("not in the capped part: ", err)
	}

	m.answer(baselines, 200, "application/json", "[]")
	for range 2 {
		m.get(baselines).is(t, 200, "[]")
	}
	if m.hits(baselines) != 2 {
		t.Error("the list was cached")
	}
}

// ArtifactsProxyTest.aBaselineBlobWithOtherBytesThanItsNameSaysIsNotKept
func TestABaselineBlobWithOtherBytesThanItsNameSaysIsNotKept(t *testing.T) {
	m := newMirror(t)
	blob := baselineOf("a picture")
	m.answer(blob, 200, "image/png", "a pixture")
	if got := m.get(blob); got.status != 502 || !strings.Contains(got.body, "sha256") {
		t.Error(got)
	}
	m.nothingLeft(blob)
	m.answer(blob, 200, "image/png", "a picture")
	m.get(blob).is(t, 200, "a picture")
}

const (
	npmjsTarball  = "/artifacts/npm/npmjs/is-number/-/is-number-7.0.0.tgz"
	hostedTarball = "/artifacts/npm/npm/@qits/angular/-/angular-1.0.0.tgz"
)

// ArtifactsProxyTest.lockfileTarballPathsAreServedInBothShapesNpmSendsFromOneCache
func TestLockfileTarballPathsAreServedInBothShapesNpmSendsFromOneCache(t *testing.T) {
	m := newMirror(t)
	m.answer(npmjsTarball, 200, "application/octet-stream", "one")
	m.answer(hostedTarball, 200, "application/octet-stream", "two")
	for path, body := range map[string]string{npmjsTarball: "one", hostedTarball: "two"} {
		for _, shape := range []string{npmDefault + path, path, here + path} {
			_, r := m.raw("GET " + shape + " HTTP/1.1\r\nHost: node\r\n\r\n")
			resp, err := http.ReadResponse(r, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 || string(got) != body || err != nil {
				t.Error(shape, resp.StatusCode, string(got), err)
			}
		}
		if m.hits(path) != 1 {
			t.Error(path, m.hits(path))
		}
	}
	for _, method := range []string{"PUT", "POST", "DELETE"} {
		for _, path := range []string{npmjsTarball, hostedTarball, npmDefault + hostedTarball} {
			if status := m.status(method, path); status != 405 {
				t.Error(method, path, status)
			}
		}
	}
	for _, path := range []string{"/artifacts/npm/npmjs/a/../../../etc/passwd", "/artifacts/npm/npm/%2e%2e/x.tgz"} {
		if status := m.status("GET", path); status != 400 {
			t.Error(path, status)
		}
	}
}

// ArtifactsProxyTest.aLockfilePathShadowsNoPackageOfTheSameName; the last ones are
// what the Java daemon was seen to do.
func TestALockfilePathShadowsNoPackageOfTheSameName(t *testing.T) {
	for target, want := range map[string]string{
		npmDefault + "/npm":                                 "/artifacts/npm/npmjs/npm",
		npmDefault + "/npm/-/npm-11.0.0.tgz":                "/artifacts/npm/npmjs/npm/-/npm-11.0.0.tgz",
		npmDefault + "/artifacts/-/artifacts-1.0.0.tgz":     "/artifacts/npm/npmjs/artifacts/-/artifacts-1.0.0.tgz",
		"/artifacts/registry/artifacts/maven/maven/x.jar?a": "/artifacts/maven/maven/x.jar?a",
		"/artifacts/npm/npmjs/lodash?write=true":            "/artifacts/npm/npmjs/lodash?write=true",
		npmDefault + hostedTarball:                          hostedTarball,
		npmDefault + npmjsTarball:                           npmjsTarball,
		"/artifacts/registry":                               "",
		"/artifacts/registry?a/b":                           "/b",
	} {
		if got, ok := route(target); got != want || !ok {
			t.Error(target, got, ok)
		}
	}
	for _, target := range []string{
		"/artifacts/mirror/npm/npmjs/lodash", "/npm/npmjs/lodash", "/artifacts/elsewhere/x",
		"/artifacts/maven/maven/x.jar", "/npm/other/x", "/artifacts", "/artifacts/", "/artifacts/npm",
		"/artifacts/registryx/a", "http://node/artifacts/registry/a", "*", "",
	} {
		if got, ok := route(target); ok {
			t.Error(target, got)
		}
	}
}

// ArtifactsProxyTest.anUpstream404IsAnsweredButNotCached
func TestAnUpstreams404IsAnsweredButNotCached(t *testing.T) {
	m := newMirror(t)
	m.answer(jar, 404, "text/plain", "not here")
	for range 2 {
		got := m.get(jar)
		got.is(t, 404, "not here")
		if got.header.Get("Content-Type") != "text/plain" || got.header.Get("Content-Length") != "8" {
			t.Error(got.header)
		}
	}
	if m.hits(jar) != 2 {
		t.Error(m.hits(jar))
	}
	m.nothingLeft(jar)
	m.answer(jar, 200, "application/java-archive", "\x09")
	m.get(jar).is(t, 200, "\x09")
}

// ArtifactsProxyTest.thereIsNoWritePathAndNoWayOutOfTheStore
func TestThereIsNoWritePathAndNoWayOutOfTheStore(t *testing.T) {
	m := newMirror(t)
	for _, method := range []string{"PUT", "POST", "DELETE", "PATCH", "OPTIONS", "get"} {
		for _, path := range []string{here + jar, here + lodash, "/artifacts/elsewhere/x"} {
			if status := m.status(method, path); status != 405 {
				t.Error(method, path, status)
			}
		}
	}
	if allow := m.send("PUT", jar).header.Get("Allow"); allow != "GET, HEAD" {
		t.Error(allow)
	}
	for _, path := range []string{
		"/../../etc/passwd", "/a/../b.jar", "/a/%2e%2e/%2e%2e/b.jar", "//etc/passwd", "/a%2Fb/c.jar",
		"/a%2fb/c.jar", `/a\b/c.jar`, "/a%5c..%5cb",
	} {
		if status := m.status("GET", here+path); status != 400 {
			t.Error(path, status)
		}
	}
	for _, target := range []string{"/artifacts/elsewhere/x", "http://node" + here + jar} {
		if status := m.status("GET", target); status != 404 {
			t.Error(target, status)
		}
	}
	if m.hits("") != 0 {
		t.Error("the upstream was asked: ", m.asked(""))
	}
}

// Compared with java.net.URI on 700,000 generated targets.
func TestWhatJavaTakesForAURLIsForwardedAndNothingElse(t *testing.T) {
	for target, want := range map[string]bool{
		"/a;b=1,c@d:e&f$g+h!i*j'k(l)m~n_o-p.q": true, "/%41%c3%A4": true, "/a?b?c/[d]": true, "/a#b?[c]": true,
		"/a?": true, "/a#": true, "/\xe9": true, "/a?\xa1": true,
		`/a"b`: false, "/a<b": false, "/a>b": false, "/a|b": false, "/a^b": false, "/a`b": false, "/a{b": false,
		"/a}b": false, "/a[b": false, "/a]b": false, "/a b": false, `/a\b`: false, "/a?b=%zz": false, "/a?%2": false,
		"/a%": false, "/a#%g0": false, "/a#b#c": false, "/a?<": false, "/\x80": false, "/\x9f": false,
		"/\xa0": false, "/\x7f": false, "/\x01": false,
	} {
		if javaURI(target) != want {
			t.Errorf("%q is not %v", target, want)
		}
	}
	m := newMirror(t)
	for _, path := range []string{`/a"b`, "/a|b", "/a?b=%zz", "/artifacts/maven/m/g/a/1/a-1.{jar}"} {
		if status := m.status("GET", here+path); status != 400 {
			t.Error(path, status)
		}
	}
	if m.hits("") != 0 {
		t.Error(m.asked(""))
	}
	// What is taken goes out byte for byte, less the fragment and an empty query.
	for path, want := range map[string]string{
		"/a;b=1,c@d%41%c3%A4?x=%2f&y=[z]?": "/a;b=1,c@d%41%c3%A4?x=%2f&y=[z]?",
		"/b?":                              "/b", "/c#d?e": "/c", "/f?g#h": "/f?g", "/i??": "/i??",
	} {
		before := m.hits("")
		m.status("GET", here+path)
		if got := m.asked("")[before:]; len(got) != 1 || got[0].target != want {
			t.Error(path, got)
		}
	}
}

// ArtifactsProxyTest.readinessWithGitOffIsTheArtifactsPartAlone, the proxy's half
func TestThePartIsReadyOnceATokenWasObtainedAndWhileItCanWrite(t *testing.T) {
	m := newMirror(t)
	m.withoutTokens(true)
	if got := m.get("/ready"); got.status != 503 || got.body != "not ready: no token has been obtained yet\n" {
		t.Error(got)
	}
	m.proxy.Start()
	const why = "not ready: no token yet: the token endpoint answered 503 for node\n"
	eventually(t, "the reason", func() bool { return m.get("/ready/artifacts").body == why })
	eventually(t, "more tries", func() bool { return m.mints() > 2 })
	m.withoutTokens(false)
	eventually(t, "ready", func() bool { return m.get("/ready").status == 200 })
	m.get("/ready/artifacts").is(t, 200, "ready\n")

	m.withoutTokens(true) // one was obtained; that is enough
	m.get("/ready").is(t, 200, "ready\n")
	readOnly(t, m.proxy.Store.Root())
	m.get("/ready").is(t, 503, "not ready: the artifacts directory "+m.proxy.Store.Root()+" is not writable\n")
}

func readOnly(t *testing.T, name string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	if err := os.Chmod(name, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(name, 0o755) })
}

const (
	goCache    = "/artifacts/go/golang"
	goHosted   = "/artifacts/go/go"
	qitsModule = prefix + "/demo"
	qitsV      = "v0.20261204.81632"
	libModule  = "example.com/lib"
	libV       = "v1.0.0"
)

func (p *platform) goModule(t *testing.T, root, module, version string) {
	t.Helper()
	mod := "module " + module + "\n\ngo 1.24\n"
	var packed bytes.Buffer
	w := zip.NewWriter(&packed)
	for name, text := range map[string]string{"go.mod": mod, "lib.go": "package lib\n"} {
		f, err := w.Create(module + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(f, text)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	base := root + "/" + module + "/@v/" + version
	p.answer(base+".info", 200, "application/json", `{"Version":"`+version+`","Time":"2026-12-04T08:16:32Z"}`)
	p.answer(base+".mod", 200, "text/plain", mod)
	p.answer(base+".zip", 200, "application/zip", packed.String())
}

// ArtifactsProxyTest.goVersionFilesAreCachedWhileListLatestAndTheChecksumDatabaseAreForwarded
func TestGoVersionFilesAreCachedListLatestAndTheChecksumDatabaseAreForwarded(t *testing.T) {
	m := newMirror(t)
	m.goModule(t, goCache, libModule, libV)
	const lib = goCache + "/" + libModule
	moving := []string{lib + "/@v/list", lib + "/@latest", goCache + "/sumdb/sum.golang.org/supported", lib + "/@v/main.info"}
	for _, path := range moving {
		m.answer(path, 200, "text/plain", path)
	}
	fixed := []string{lib + "/@v/v1.0.0.info", lib + "/@v/v1.0.0.mod", lib + "/@v/v1.0.0.zip"}
	for range 2 {
		for _, path := range slices.Concat(moving, fixed) {
			if got := m.get(path, "Authorization", "Bearer lease-secret"); got.status != 200 {
				t.Error(path, got)
			}
		}
	}
	for _, path := range moving {
		if m.hits(path) != 2 {
			t.Error(path, m.hits(path))
		}
	}
	for _, path := range fixed {
		if asked := m.asked(path); len(asked) != 1 || asked[0].header.Get("Authorization") != "Bearer mirror-token-1" {
			t.Error(path, asked)
		}
	}
}

// ArtifactsProxyTest.theGoCommandReadsThroughTheNodeMirrorAndASecondBuildNeedsNoUpstream
func TestTheGoCommandReadsThroughTheMirrorAndASecondBuildNeedsNoUpstream(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command on this host")
	}
	m := newMirror(t)
	m.goModule(t, goHosted, qitsModule, qitsV)
	m.goModule(t, goCache, libModule, libV)
	m.goDownload()
	for _, file := range []string{".info", ".mod", ".zip"} {
		if path := goHosted + "/" + qitsModule + "/@v/" + qitsV + file; m.hits(path) != 1 {
			t.Error(path, m.hits(path))
		}
	}
	if path := goCache + "/" + libModule + "/@v/" + libV + ".zip"; m.hits(path) != 1 {
		t.Error(path, m.hits(path))
	}
	for _, r := range m.asked("") {
		if strings.HasPrefix(r.target, goHosted+"/"+libModule) || strings.HasPrefix(r.target, goCache+"/"+qitsModule) {
			t.Error("asked in the wrong place: " + r.target)
		}
	}
	before := m.hits("")
	m.goDownload()
	if m.hits("") != before {
		t.Error("the second download asked for ", m.asked("")[before:])
	}
}

func (m *mirror) goDownload() {
	m.t.Helper()
	home := m.t.TempDir()
	telemetry := filepath.Join(home, "config", "go", "telemetry")
	if err := errors.Join(os.MkdirAll(telemetry, 0o755),
		os.WriteFile(filepath.Join(telemetry, "mode"), []byte("off"), 0o644)); err != nil {
		m.t.Fatal(err)
	}
	node := "http://" + m.address + here
	cmd := exec.Command("go", "mod", "download", "-json", qitsModule+"@"+qitsV, libModule+"@"+libV)
	cmd.Dir = home
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"GOPATH=" + home, "GOCACHE=" + filepath.Join(home, "cache"), "GOFLAGS=-modcacherw",
		"GOPROXY=" + node + goHosted + "," + node + goCache + ",off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOENV=off",
	}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), `"Error"`) {
		m.t.Fatal(err, string(out))
	}
}

// ArtifactsProxyTest.hostedGoLookupsOutsideThePlatformPrefixAreAnswered404ByTheNode
func TestHostedGoLookupsOutsideThePlatformsPrefixAreAnsweredByTheMirror(t *testing.T) {
	m := newMirror(t)
	const foreign = goHosted + "/github.com/!burnt!sushi/toml"
	for _, form := range []string{"/@v/list", "/@latest", "/@v/v1.4.0.info", "/@v/v1.4.0.mod", "/@v/v1.4.0.zip", "/@v/master.info"} {
		got := m.get(foreign + form)
		got.is(t, 404, "not found: github.com/BurntSushi/toml is not under the platform's module prefix "+prefix+"\n")
		if got.header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Error(got.header)
		}
		m.send(http.MethodHead, foreign+form).is(t, 404, "")
	}
	if m.hits("") != 0 {
		t.Fatal(m.asked(""))
	}
	const platform = goHosted + "/" + prefix + "/!demo"
	for _, path := range []string{
		platform + "/@v/list", platform + "/@latest", platform + "/@v/v1.0.0.info", platform + "/@v/v1.0.0.zip",
		goHosted + "/sumdb/sum.golang.org/supported", jar, goCache + "/github.com/!burnt!sushi/toml/@v/list",
	} {
		m.get(path)
		if m.hits(path) != 1 {
			t.Error(path, m.hits(path))
		}
	}
}

func TestTheVolumeIsSweptAndTrimmedInTheBackground(t *testing.T) {
	m := newMirror(t, func(l *limits) { l.trimEvery = 20 * time.Millisecond })
	root := m.proxy.Store.Root()
	leftOver := filepath.Join(root, "registry", ".x.jar.qits-tmp-0a1b2c3d-1111-4222-8333-444455556666")
	old := filepath.Join(root, "mirror", "old")
	write := func(name string) {
		if err := os.WriteFile(name, make([]byte, 600), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(name string) func() bool {
		return func() bool { _, err := os.Stat(name); return errors.Is(err, os.ErrNotExist) }
	}
	write(leftOver)
	write(old)
	m.proxy.Start()
	eventually(t, "the sweep", gone(leftOver))
	eventually(t, "the first trim", func() bool {
		return strings.Contains(m.log.String(), "artifacts: the mirror part holds 600 bytes of its 1000 cap")
	})
	if err := os.Chtimes(old, time.Time{}, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "mirror", "new"))
	eventually(t, "a later trim", gone(old))
	m.proxy.Stop()
	text := m.log.String()
	if !strings.Contains(text, "evicted 1 least-recently-read files (600 bytes)") ||
		strings.Count(text, "bytes of its 1000 cap") != 1 ||
		!strings.Contains(text, "deleted 1 unfinished files of an earlier process (600 bytes)") {
		t.Error(text)
	}
}

func TestACommitPastTheCapAsksForATrim(t *testing.T) {
	m := newMirror(t)
	if _, err := m.proxy.Store.TrimMirror(t.Context()); err != nil {
		t.Fatal(err)
	}
	d, err := m.proxy.Store.Create(artifactstore.Mirror, "/big")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Write(make([]byte, 2000)); err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(""); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{jar, tarball} { // the second finds one queued
		m.answer(path, 200, "a/b", "x")
		m.get(path).is(t, 200, "x")
	}
	if len(m.proxy.trimDue) != 1 {
		t.Fatal(len(m.proxy.trimDue))
	}
}

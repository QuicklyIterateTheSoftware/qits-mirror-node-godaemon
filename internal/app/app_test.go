package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/doors"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/probe"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// some are settings with the named parts on, ports that the kernel picks and
// directories of the test's own.
func some(t *testing.T, parts ...string) settings.Settings {
	t.Helper()
	dir := t.TempDir()
	s := settings.Settings{BindAddress: "127.0.0.1", ImagesBindAddress: "127.0.0.1", RegistryURL: "http://registry.invalid",
		DataDir: dir + "/a/data", ArtifactsDir: dir + "/b/artifacts", ImagesDir: dir + "/c/images"}
	for _, part := range parts {
		switch part {
		case "git":
			s.Git = true
		case "artifacts":
			s.Artifacts = true
		case "images":
			s.Images = true
		}
	}
	return s
}

func start(t *testing.T, s settings.Settings) (addresses []string, stop func() error) {
	t.Helper()
	a, err := New(s, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- a.Run(ctx) }()
	var result error
	stopped := false
	stop = func() error {
		if !stopped {
			stopped = true
			cancel()
			select {
			case result = <-ended:
			case <-time.After(20 * time.Second):
				t.Fatal("the mirror did not stop")
			}
		}
		return result
	}
	t.Cleanup(func() { _ = stop() })
	return a.Addresses(), stop
}

func ask(t *testing.T, method, address, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+address+path, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func expect(t *testing.T, address, path string, status int, body string) {
	t.Helper()
	if s, b := ask(t, "GET", address, path); s != status || b != body {
		t.Errorf("%s: %d %q, expected %d %q", path, s, b, status, body)
	}
}

func probing(address string, images bool) int {
	_, port, _ := net.SplitHostPort(address)
	env := map[string]string{settings.BindAddress: "127.0.0.1", settings.Port: port}
	if images {
		env = map[string]string{settings.Git: "false", settings.Images: "true",
			settings.ImagesBindAddress: "127.0.0.1", settings.ImagesPort: port}
	}
	return probe.Run(func(name string) string { return env[name] }, io.Discard)
}

const (
	noGit       = "the git part is not built into this version of the mirror"
	noArtifacts = "the artifacts part is not built into this version of the mirror"
	noImages    = "the images part is not built into this version of the mirror"
	nothingElse = "this mirror serves /git/, /artifacts/, /npm/npmjs/, /ready and /live, and nothing else\n"
)

// Java: MirrorNodeEndToEndTest.theMirrorServesUploadPackFollowsPushesAndRefusesEverythingElse,
// its first lines: live, and so healthy, while nothing is ready.
func TestAGitMirrorIsLiveWhileItIsNotReadyAndTheProbeFindsIt(t *testing.T) {
	addresses, _ := start(t, some(t, "git"))
	main := addresses[0]
	expect(t, main, "/live", 200, "live\n")
	expect(t, main, "/ready", 503, "not ready: "+noGit+"\n")
	expect(t, main, "/ready/git", 503, "not ready: "+noGit+"\n")
	expect(t, main, "/ready/artifacts", 503, "the artifacts part of this mirror is off\n")
	expect(t, main, "/ready/images", 503, "the images part of this mirror is off\n")
	expect(t, main, "/git/p/r/info/refs?service=git-upload-pack", 503, noGit+"\n")
	expect(t, main, "/artifacts/registry/artifacts/maven/x.jar", 404, "the artifacts part of this mirror is off\n")
	expect(t, main, "/v2/", 403, nothingElse)
	if code := probing(main, false); code != probe.Live {
		t.Error(code)
	}
}

// Java: ArtifactsProxyTest.readinessWithGitOffIsTheArtifactsPartAlone.
func TestReadinessWithGitOffIsTheArtifactsPartAlone(t *testing.T) {
	addresses, _ := start(t, some(t, "artifacts"))
	main := addresses[0]
	expect(t, main, "/ready", 503, "not ready: "+noArtifacts+"\n")
	expect(t, main, "/ready/artifacts", 503, "not ready: "+noArtifacts+"\n")
	expect(t, main, "/live", 200, "live\n")
	if code := probing(main, false); code != probe.Live {
		t.Error(code)
	}
	if status, _ := ask(t, "POST", main, "/live"); status != 405 {
		t.Error(status)
	}
	expect(t, main, "/ready/git", 503, "the git part of this mirror is off\n")
	expect(t, main, "/git/p/r/info/refs?service=git-upload-pack", 404, "the git part of this mirror is off\n")
	for _, path := range []string{"/artifacts", "/artifacts/", "/artifacts/npm/npm/x"} {
		expect(t, main, path, 503, noArtifacts+"\n")
	}
}

// Java: ArtifactsProxyTest.withTheArtifactsPartOffArtifactsAre404AndReadyIsGitAlone.
func TestWithTheArtifactsPartOffArtifactsAre404AndReadyIsGitAlone(t *testing.T) {
	served := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { stream.Plain(w, r, 200, "git\n") })
	ready := func() string { return "" }
	a := &App{log: logging.Discard()}
	if err := a.bind("127.0.0.1", 0, mainHandler(doors.Parts{Git: ready}, &part{served, ready}, nil)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- a.Run(ctx) }()
	defer func() { cancel(); <-ended }()
	main := a.Addresses()[0]
	for _, path := range []string{"/artifacts/registry/artifacts/maven/x.jar", "/artifacts/mirror/npm/npmjs/x.tgz", "/artifacts/npm/npm/x.tgz"} {
		expect(t, main, path, 404, "the artifacts part of this mirror is off\n")
	}
	expect(t, main, "/ready", 200, "ready\n")
	expect(t, main, "/ready/git", 200, "ready\n")
	expect(t, main, "/ready/artifacts", 503, "the artifacts part of this mirror is off\n")
	expect(t, main, "/live", 200, "live\n")
	expect(t, main, "/git/p/r%2F../x", 200, "git\n")
}

// Java: ImageCacheEndToEndTest.anImagesOnlyMirrorServesLiveAndItsReadinessAndTheProbeFindsIt.
func TestAnImagesOnlyMirrorServesLiveAndItsReadinessAndTheProbeFindsIt(t *testing.T) {
	addresses, _ := start(t, some(t, "images"))
	if len(addresses) != 1 {
		t.Fatal(addresses)
	}
	images := addresses[0]
	expect(t, images, "/ready", 503, "not ready: "+noImages+"\n")
	expect(t, images, "/ready/images", 503, "not ready: "+noImages+"\n")
	expect(t, images, "/ready/git", 503, "the git part of this mirror is off\n")
	expect(t, images, "/ready/artifacts", 503, "the artifacts part of this mirror is off\n")
	expect(t, images, "/live", 200, "live\n")
	expect(t, images, "/v2/", 503, noImages+"\n")
	if code := probing(images, true); code != probe.Live {
		t.Error(code)
	}
}

func TestWithAnotherPartOnTheImageListenerHasNoDoors(t *testing.T) {
	addresses, _ := start(t, some(t, "git", "artifacts", "images"))
	expect(t, addresses[0], "/ready", 503, fmt.Sprintf("not ready: git: %s; artifacts: %s; images: %s\n", noGit, noArtifacts, noImages))
	expect(t, addresses[1], "/live", 503, noImages+"\n")
}

func TestTheDirectoriesOfThePartsThatAreOnAreMade(t *testing.T) {
	s := some(t, "git", "images")
	if _, err := New(s, logging.Discard()); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{s.DataDir: true, s.ImagesDir: true, s.ArtifactsDir: false} {
		if _, err := os.Stat(dir); (err == nil) != want {
			t.Errorf("%s: %v", dir, err)
		}
	}
}

func TestADirectoryThatCannotBeMadeRefusesTheStart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for part, want := range map[string]string{
		"git":       "the data directory " + file + "/x cannot be created (",
		"artifacts": "the artifacts directory " + file + "/x cannot be created (",
		"images":    "the images directory " + file + "/x cannot be opened (",
	} {
		s := some(t, part)
		s.DataDir, s.ArtifactsDir, s.ImagesDir = file+"/x", file+"/x", file+"/x"
		if _, err := New(s, logging.Discard()); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v", part, err)
		}
	}
}

func TestAPortThatIsTakenIsAnErrorAndLeavesNothingBound(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	s := some(t, "git", "images")
	s.ImagesPort = taken.Addr().(*net.TCPAddr).Port
	a, err := New(s, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Listen(); err == nil || !strings.HasPrefix(err.Error(), "cannot listen on 127.0.0.1:"+strconv.Itoa(s.ImagesPort)+" (") {
		t.Fatal(err)
	}
	if c, err := net.Dial("tcp", a.Addresses()[0]); err == nil {
		_ = c.Close()
		t.Fatal("the main listener is still bound")
	}
}

func TestAStopEndsRunAndFreesThePort(t *testing.T) {
	addresses, stop := start(t, some(t, "git", "images"))
	expect(t, addresses[0], "/live", 200, "live\n")
	idle, err := net.Dial("tcp", addresses[1]) // an open connection does not hold the stop up
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idle.Close() }()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, address := range addresses {
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		_ = l.Close()
	}
}

func TestAListenerThatFailsEndsRunWithAnError(t *testing.T) {
	a, err := New(some(t, "git", "images"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Listen(); err != nil {
		t.Fatal(err)
	}
	_ = a.listeners[1].socket.Close()
	if err := a.Run(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "a listener failed (") {
		t.Fatal(err)
	}
}

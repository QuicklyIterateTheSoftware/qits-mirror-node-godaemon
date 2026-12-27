package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/names"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

const (
	jar     = "/artifacts/maven/maven/org/example/demo/1.0/demo-1.0.jar"
	pom     = "/artifacts/maven/maven/org/example/demo/1.0/demo-1.0.pom"
	image   = "qits/demo"
	aConfig = "application/vnd.oci.image.manifest.v1+json"
)

// world is a platform, its registry, and the settings of a mirror in front of both.
type world struct {
	*testing.T
	platform      *standin.Platform
	registry      *standin.Registry
	toPlatform    *front
	toRegistry    *front
	log           *standin.Log
	s             settings.Settings
	watch         names.Watch
	manifest      string // digests of an image that the registry has
	blob          string
	mu            sync.Mutex
	files         map[string][]byte // qits-artifacts' files by path
	asked         map[string]int
	paths, images []string // the inventories
}

func newWorld(t *testing.T, parts ...string) *world {
	t.Helper()
	w := &world{T: t, platform: standin.NewPlatform(t), log: &standin.Log{}, s: some(t, parts...), watch: noServers,
		files: map[string][]byte{jar: []byte("a jar"), pom: []byte("a pom")}, asked: map[string]int{}}
	var err error
	if w.registry, err = standin.StartRegistry("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.registry.Close)
	w.registry.Others(http.HandlerFunc(w.artifacts))
	w.blob = w.registry.Blob(image, []byte("a layer"))
	w.manifest = w.registry.Manifest(image, "1.0", aConfig, `{"layers":["`+w.blob+`"]}`)
	for _, name := range []string{"alpha", "beta"} {
		w.platform.Seed(name)
		w.platform.List("repo-"+name, name)
	}
	w.toPlatform, w.toRegistry = newFront(t, w.platform.Origin), newFront(t, w.registry.URL())
	origin := w.toPlatform.URL
	w.s.TokenURL, w.s.GithostURL, w.s.ProjectsURL, w.s.EventsURL = origin+"/idp/token", origin+"/git", origin, origin
	w.s.RegistryURL = w.toRegistry.URL
	// The mirror's gits take their environment from this process.
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"} {
		t.Setenv(name, "")
	}
	return w
}

// artifacts is qits-artifacts: its files and the two inventories.
func (w *world) artifacts(rw http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+w.platform.Token() {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked[r.URL.Path]++
	list := func(field string, entries []string) {
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{field: append([]string{}, entries...), "next": nil})
	}
	switch file, there := w.files[r.URL.Path]; {
	case r.URL.Path == "/artifacts/api/inventory/files":
		list("paths", w.paths)
	case r.URL.Path == "/artifacts/api/inventory/digests":
		list("digests", w.images)
	case !there:
		rw.WriteHeader(http.StatusNotFound)
	default:
		rw.Header().Set("Content-Type", "application/java-archive")
		rw.Header().Set("Content-Length", strconv.Itoa(len(file)))
		_, _ = rw.Write(file)
	}
}

func (w *world) times(path string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.asked[path]
}

// mirror is a running one. Its addresses are "" where nothing listens.
type mirror struct {
	*world
	main, images string
	stop         func() error
}

func (w *world) start() *mirror {
	w.Helper()
	a, err := New(w.s, w.watch, w.log.Logger())
	if err != nil {
		w.Fatal(err)
	}
	m := &mirror{world: w, stop: running(w.T, a)}
	if a.main != nil {
		m.main = a.main.socket.Addr().String()
	}
	if a.image != nil {
		m.images = a.image.socket.Addr().String()
	}
	return m
}

// doors is the listener that answers /ready.
func (m *mirror) doors() string {
	if m.main != "" {
		return m.main
	}
	return m.images
}

func (m *mirror) awaitDoor(path, body string) {
	m.Helper()
	last := ""
	defer func() {
		if m.Failed() {
			m.Logf("%s: %q", path, last)
		}
	}()
	standin.Await(m, path+" to say "+strings.TrimSpace(body), func() bool {
		_, last = ask(m.T, "GET", m.doors(), path)
		return last == body
	})
}

func (m *mirror) awaitReady() {
	m.Helper()
	m.awaitDoor("/ready", "ready\n")
}

func (m *mirror) gitURL(name string) string {
	return "http://" + m.main + "/git/" + m.platform.Slug + "/" + name + ".git"
}

func (m *mirror) wantArtifact(path string) {
	m.Helper()
	expect(m.T, m.main, "/artifacts/registry"+path, 200, string(m.files[path]))
}

func (m *mirror) wantImage() {
	m.Helper()
	expect(m.T, m.images, "/v2/r/"+image+"/blobs/"+m.blob, 200, "a layer")
	expect(m.T, m.images, "/v2/r/"+image+"/manifests/"+m.manifest, 200, `{"layers":["`+m.blob+`"]}`)
}

// front passes everything to an origin, apart from the paths that are held: those
// requests get no answer until release.
type front struct {
	*httptest.Server
	mu   sync.Mutex
	held map[string]chan struct{}
	// waiting counts the requests that got no answer, by the prefix that holds them.
	waiting map[string]int
}

func newFront(t *testing.T, origin string) *front {
	target, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	f := &front{held: map[string]chan struct{}{}, waiting: map[string]int{}}
	proxy := httputil.NewSingleHostReverseProxy(target)
	transport := &http.Transport{}
	proxy.Transport = transport
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate := f.gate(r.URL.Path); gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	f.Server.Config.ErrorLog = nil
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }
	t.Cleanup(func() {
		f.release("")
		f.CloseClientConnections()
		f.Close()
		transport.CloseIdleConnections()
	})
	return f
}

func (f *front) gate(path string) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	for prefix, gate := range f.held {
		if strings.HasPrefix(path, prefix) {
			f.waiting[prefix]++
			return gate
		}
	}
	return nil
}

func (f *front) hold(prefix string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held[prefix], f.waiting[prefix] = make(chan struct{}), 0
}

// release lets go what begins with prefix.
func (f *front) release(prefix string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for held, gate := range f.held {
		if strings.HasPrefix(held, prefix) {
			close(gate)
			delete(f.held, held)
		}
	}
}

func (f *front) awaitHeld(t *testing.T, prefix string, count int) {
	t.Helper()
	standin.Await(t, fmt.Sprintf("%d requests that wait at %s", count, prefix), func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.waiting[prefix] >= count
	})
}

// nothingLeft waits until no goroutine of the mirror runs any more, apart from a
// token request: that one has a limit of its own, writes nothing and ends with the
// process.
func nothingLeft(t *testing.T) {
	t.Helper()
	left := ""
	defer func() {
		if t.Failed() && left != "" {
			t.Log("still running:\n" + left)
		}
	}()
	standin.Await(t, "the end of every goroutine of the mirror", func() bool {
		left = ""
		all := make([]byte, 4<<20)
		all = all[:runtime.Stack(all, true)]
		for stack := range bytes.SplitSeq(all, []byte("\n\n")) {
			s := string(stack)
			if strings.Contains(s, "/internal/") && strings.Contains(s, "qits-mirror-node-godaemon") &&
				!strings.Contains(s, "_test.go") && !strings.Contains(s, "/internal/standin") && !strings.Contains(s, "token.(*Source).run(") {
				left += s + "\n\n"
			}
		}
		return left == ""
	})
}

// The parts' own tests hold what each of them does. This one holds that all three
// work in one daemon, and that each is ready for its own reasons only.
func TestAWholeMirrorBecomesReadyPartByPartAndServesAll(t *testing.T) {
	w := newWorld(t, "git", "artifacts", "images")
	w.toPlatform.hold("/idp/token")
	w.toPlatform.hold("/git/")
	m := w.start()
	const nothingListed = "not ready: the repository listing has not been read yet\n"
	expect(t, m.main, "/live", 200, "live\n")
	expect(t, m.main, "/ready/images", 200, "ready\n")
	expect(t, m.main, "/ready/artifacts", 503, "not ready: no token has been obtained yet\n")
	expect(t, m.main, "/ready/git", 503, nothingListed)
	w.registry.FailNext(1, 503)
	m.wantImage() // it has a login of its own

	w.toPlatform.release("/idp/token")
	m.awaitDoor("/ready/artifacts", "ready\n")
	m.awaitDoor("/ready/git", "not ready: initial sync: 0 of 2 repositories held\n")
	expect(t, m.main, "/ready", 503, "not ready: git: initial sync: 0 of 2 repositories held\n")
	expect(t, m.main, "/git/demo/alpha/info/refs?service=git-upload-pack", 404, "this mirror does not hold demo/alpha\n")

	w.toPlatform.release("/git/")
	m.awaitDoor("/ready/git", "not ready: the event stream is not connected\n")
	w.platform.OpenStream()
	m.awaitReady()

	clone := t.TempDir()
	standin.Git(t, clone, "clone", "--quiet", m.gitURL("alpha"), "alpha")
	if standin.Git(t, clone+"/alpha", "log", "-1", "--format=%s") != "first commit of alpha" {
		t.Error("the clone has another commit")
	}
	if out, err := standin.TryGit(t, clone+"/alpha", "push", "origin", "HEAD:refs/heads/x"); err == nil || !strings.Contains(out, "403") {
		t.Errorf("a push: %v %s", err, out)
	}
	commit := standin.Commit(t, w.platform.Bare("alpha"), "refs/heads/main", "second")
	w.platform.Send(standin.Frame("SCMPublishCommit", map[string]string{"repoId": "repo-alpha"}))
	standin.Await(t, "the pushed commit", func() bool {
		return strings.HasPrefix(standin.Git(t, clone, "ls-remote", m.gitURL("alpha"), "refs/heads/main"), commit)
	})

	for range 2 {
		m.wantArtifact(jar)
		m.wantImage()
	}
	if n := w.times(jar); n != 1 {
		t.Errorf("the jar was fetched %d times", n)
	}
	if n := w.registry.Count("GET", image+"/blobs/"+w.blob); n != 2 { // the first was answered 503
		t.Errorf("the blob was fetched %d times", n)
	}

	if err := m.stop(); err != nil {
		t.Fatal(err)
	}
	nothingLeft(t)
	for _, secret := range []string{standin.RegistryClientSecret, "minted-token", "registry-token"} {
		if strings.Contains(w.log.String(), secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
	// The change-over from the Java daemon reads these as proof.
	for _, line := range []string{"the listing names 2 repositories; 2 not held yet, to clone", "initial sync complete: 2 repositories held after ",
		"the image cache holds 0 entries, 0 bytes, in ", "artifacts: cached ", "; retrying in 500 ms", "filled " + w.blob + " from ", "inventory sync, registry files: "} {
		if !strings.Contains(w.log.String(), line) {
			t.Errorf("%q is not in the log", line)
		}
	}
}

func TestARestartOnTheSameVolumesClonesAndFillsNothingAndForgetsWhatIsGone(t *testing.T) {
	w := newWorld(t, "git", "artifacts", "images")
	w.platform.OpenStream()
	first := w.start()
	first.awaitReady()
	first.wantArtifact(jar)
	first.wantArtifact(pom)
	first.wantImage()
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	nothingLeft(t)

	// While it was down the platform deleted the pom and the blob.
	w.mu.Lock()
	w.paths, w.images = []string{jar}, []string{w.manifest}
	w.mu.Unlock()
	alpha, err := os.Stat(filepath.Join(w.s.DataDir, w.platform.ProjectID, "alpha.git"))
	if err != nil {
		t.Fatal(err)
	}
	before := len(w.registry.Requests())
	second := w.start()
	second.awaitReady()
	standin.Await(t, "the inventory sync", func() bool {
		return w.log.Count("inventory sync, registry files: 1 kept, 1 deleted, 0 skipped") == 1 &&
			strings.Count(w.log.String(), ": 1 kept, 1 deleted, 0 skipped") == 2
	})
	for _, line := range []string{"the listing names 2 repositories; 0 not held yet, to clone", "the image cache holds 2 entries, "} {
		if w.log.Count(line) != 1 {
			t.Errorf("%q is not in the log", line)
		}
	}
	if now, err := os.Stat(filepath.Join(w.s.DataDir, w.platform.ProjectID, "alpha.git")); err != nil || !os.SameFile(alpha, now) {
		t.Errorf("the mirror was cloned again (%v)", err)
	}
	expect(t, second.images, "/v2/r/"+image+"/manifests/"+w.manifest, 200, `{"layers":["`+w.blob+`"]}`)
	if n := len(w.registry.Requests()); n != before {
		t.Errorf("the registry was asked %d times for a manifest that is held", n-before)
	}
	second.wantArtifact(jar)
	// What the sync deleted is gone for the servers too: they work with its stores.
	second.wantArtifact(pom)
	second.wantImage()
	if n := w.times(jar); n != 1 {
		t.Errorf("the jar was fetched %d times", n)
	}
	if n := w.times(pom); n != 2 {
		t.Errorf("the deleted pom was fetched %d times", n)
	}
	if n := w.registry.Count("GET", image+"/blobs/"+w.blob); n != 2 {
		t.Errorf("the deleted blob was fetched %d times", n)
	}
}

func TestEveryChoiceOfPartsStartsAnswersAndStops(t *testing.T) {
	w := newWorld(t)
	w.platform.OpenStream()
	base := w.s
	for choice := 1; choice < 8; choice++ {
		git, artifacts, images := choice&1 != 0, choice&2 != 0, choice&4 != 0
		t.Run(fmt.Sprintf("git=%t,artifacts=%t,images=%t", git, artifacts, images), func(t *testing.T) {
			dir := t.TempDir()
			s := base
			s.Git, s.Artifacts, s.Images = git, artifacts, images
			s.DataDir, s.ArtifactsDir, s.ImagesDir = dir+"/git", dir+"/artifacts", dir+"/images"
			if !git { // as settings.Parse leaves them
				s.GithostURL, s.EventsURL, s.ProjectsURL = "", "", ""
			}
			if !artifacts && !images {
				s.RegistryURL = ""
			}
			log := &standin.Log{}
			w := &world{T: t, platform: w.platform, registry: w.registry, log: log, s: s, watch: noServers, manifest: w.manifest, blob: w.blob,
				files: w.files}
			m := w.start()
			m.awaitReady()
			expect(t, m.doors(), "/live", 200, "live\n")
			for part, on := range map[string]bool{"git": git, "artifacts": artifacts, "images": images} {
				if on {
					expect(t, m.doors(), "/ready/"+part, 200, "ready\n")
				} else {
					expect(t, m.doors(), "/ready/"+part, 503, "the "+part+" part of this mirror is off\n")
				}
			}
			switch {
			case git:
				standin.Git(t, dir, "ls-remote", m.gitURL("alpha"))
			case artifacts:
				expect(t, m.main, "/git/demo/alpha/info/refs?service=git-upload-pack", 404, "the git part of this mirror is off\n")
			}
			switch {
			case artifacts:
				m.wantArtifact(jar)
			case git:
				expect(t, m.main, "/artifacts/registry"+jar, 404, "the artifacts part of this mirror is off\n")
			}
			if images {
				m.wantImage()
			}
			if (m.main != "") != (git || artifacts) || (m.images != "") != images {
				t.Errorf("the listeners are %q and %q", m.main, m.images)
			}
			for name, on := range map[string]bool{"git": git, "artifacts": artifacts, "images": images} {
				if _, err := os.Stat(dir + "/" + name); (err == nil) != on {
					t.Errorf("the directory %s: %v", name, err)
				}
			}
			for what, on := range map[string]bool{"inventory sync, registry files": artifacts, "inventory sync, ": artifacts || images,
				"the inventory sync runs now": artifacts || images} {
				if on {
					standin.Await(t, "a log line with "+what, func() bool { return log.Count(what) > 0 })
				} else if log.Count(what) > 0 {
					t.Errorf("%q is in the log of a mirror without that part", what)
				}
			}
			if err := m.stop(); err != nil {
				t.Error(err)
			}
			nothingLeft(t)
		})
	}
}

// hanging is a git that never ends by itself and ignores a SIGTERM.
const hanging = `trap "" TERM
echo $$ >> "$HOME/pids"
%s
while :; do sleep 1; done
`

// Everything that a stop could wait for hangs: git under a sync and under a
// client, the githost's listing, the token endpoint, the registry under a
// download, a fill and the inventory, a name server under its check, and a client that reads
// nothing. Docker kills the container after 10 s.
func TestAStopIsQuickWhateverHangs(t *testing.T) {
	for name, more := range map[string]string{
		"git has to be killed": "",
		// A child that has left git's process group keeps git's output open.
		"and a child of git lives on": `setsid sh -c 'echo $$ >> "$HOME/escaped"; exec sleep 60' &`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "git", "artifacts", "images")
			w.platform.OpenStream()
			large := "/artifacts/maven/maven/org/example/demo/1.0/demo-1.0-large.jar"
			w.files[large] = make([]byte, 64<<20)
			dns := standin.StartNames(t, "127.0.0.1", 0)
			dns.Silent(true)
			w.watch = watching(t, dns)
			first := w.start()
			first.awaitReady()
			if status, _ := ask(t, "GET", first.main, "/artifacts/registry"+large); status != 200 {
				t.Fatal(status)
			}
			if err := first.stop(); err != nil {
				t.Fatal(err)
			}

			home := os.Getenv("HOME")
			t.Setenv("PATH", filepath.Dir(standin.Script(t, fmt.Sprintf(hanging, more)))+":"+os.Getenv("PATH"))
			gits := func(file string) []int {
				raw, _ := os.ReadFile(home + "/" + file)
				var pids []int
				for _, line := range strings.Fields(string(raw)) {
					pid, _ := strconv.Atoi(line)
					pids = append(pids, pid)
				}
				return pids
			}
			t.Cleanup(func() {
				for _, pid := range gits("escaped") {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			for _, prefix := range []string{"/artifacts/", "/v2/"} {
				w.toRegistry.hold(prefix)
			}
			m := w.start()
			w.toRegistry.awaitHeld(t, "/artifacts/", 1) // the inventory sync
			standin.Await(t, "the two syncs", func() bool { return len(gits("pids")) == 2 })

			// Two clients of the git that hangs, one of a download, one of a fill.
			clients := map[string]*client{
				"git":      connect(t, m.main, "/git/demo/alpha/info/refs?service=git-upload-pack"),
				"download": connect(t, m.main, "/artifacts/registry"+jar),
				"fill":     connect(t, m.images, "/v2/r/"+image+"/blobs/"+w.blob),
				"slow":     connect(t, m.main, "/artifacts/registry"+large),
			}
			clients["slow"].want(t, "HTTP/1.1 200 OK")
			w.toRegistry.awaitHeld(t, "/artifacts/", 2)
			w.toRegistry.awaitHeld(t, "/v2/", 1)
			standin.Await(t, "the git of a client", func() bool { return len(gits("pids")) == 3 })

			w.toPlatform.hold("/githost/")
			w.platform.Send(standin.Frame("RepositoryDeleted", nil))
			w.toPlatform.awaitHeld(t, "/githost/", 1)
			w.toPlatform.hold("/idp/token")
			w.platform.RevokeTokens()
			clients["token"] = connect(t, m.main, "/artifacts/registry/artifacts/maven/maven/maven-metadata.xml")
			w.toRegistry.release("/artifacts/")
			w.toPlatform.awaitHeld(t, "/idp/token", 1)

			// Each check hangs for its whole limit, and the next one follows at once.
			asked := dns.Asked()
			standin.Await(t, "the next check", func() bool { return dns.Asked() > asked })
			began := time.Now()
			if err := m.stop(); err != nil {
				t.Fatal(err)
			}
			took := time.Since(began)
			t.Logf("the stop took %d ms", took.Milliseconds())
			if w.log.Count("the watch over the name servers did not end in time") > 0 {
				t.Error("the check held the stop up")
			}
			if limit := streamLimit + gitLimit + 2*time.Second; took > limit {
				t.Errorf("the stop took %s, more than %s", took, limit)
			}
			// Whoever waits is told so, because the listener outlives the parts.
			clients["download"].wantStopping(t, 502)
			if more == "" {
				clients["git"].wantStopping(t, 503)
				for _, pid := range gits("pids") {
					if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
						t.Errorf("the git %d is still there (%v)", pid, err)
					}
				}
				nothingLeft(t)
			}
			if whole := clients["slow"].rest(); whole >= 64<<20 {
				t.Error("the client that read nothing got everything")
			}
		})
	}
}

// client is a connection with one request sent, of which nothing is read yet.
type client struct{ net.Conn }

func connect(t *testing.T, address, path string) *client {
	t.Helper()
	c, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: mirror\r\n\r\n", path); err != nil {
		t.Fatal(err)
	}
	return &client{c}
}

func (c *client) want(t *testing.T, line string) {
	t.Helper()
	got := make([]byte, len(line))
	if _, err := io.ReadFull(c, got); err != nil || string(got) != line {
		t.Errorf("the client read %q (%v), not %q", got, err, line)
	}
}

// wantStopping is a whole answer that says why there is no other.
func (c *client) wantStopping(t *testing.T, status int) {
	t.Helper()
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Errorf("the client was not answered: %v", err)
		return
	}
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode != status || err != nil || !strings.HasSuffix(string(body), "the mirror is stopping\n") {
		t.Errorf("the client was answered %d %q (%v)", resp.StatusCode, body, err)
	}
}

func (c *client) rest() int64 {
	n, _ := io.Copy(io.Discard, c)
	return n
}

// The parts have stopped before net/http has sent what their handlers wrote. Here it
// gets to that only once the listener takes no connection any more, which is the
// latest that a stop can close it.
func TestAStopSendsTheAnswersOfThoseWhoWaitedBeforeItClosesTheListener(t *testing.T) {
	w := newWorld(t, "artifacts")
	w.toRegistry.hold("/artifacts/maven/")
	a, err := New(w.s, w.watch, w.log.Logger())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Listen(); err != nil {
		t.Fatal(err)
	}
	address, answer := a.main.socket.Addr().String(), a.main.server.Handler
	a.main.server.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		answer.ServeHTTP(rw, r)
		for {
			c, err := net.Dial("tcp", address)
			if err != nil {
				return
			}
			_ = c.Close()
			time.Sleep(time.Millisecond)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- a.Run(ctx) }()
	download := connect(t, address, "/artifacts/registry"+jar)
	forwarded := connect(t, address, "/artifacts/registry/artifacts/maven/maven/maven-metadata.xml")
	w.toRegistry.awaitHeld(t, "/artifacts/maven/", 2)
	cancel()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	download.wantStopping(t, 502)
	forwarded.wantStopping(t, 503)
	nothingLeft(t)
}

func TestAStopDuringTransfersCutsThemAndTheNextStartIsClean(t *testing.T) {
	w := newWorld(t, "git", "artifacts", "images")
	w.platform.OpenStream()
	// Both answers begin and never end.
	begun := make(chan struct{}, 2)
	never := func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Length", strconv.Itoa(8<<20))
		_, _ = rw.Write(make([]byte, 4<<20))
		_ = http.NewResponseController(rw).Flush()
		begun <- struct{}{}
		<-r.Context().Done()
	}
	half := standin.Digest([]byte("half a layer"))
	w.registry.Handle(image+"/blobs/"+half, never)
	w.registry.Others(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == jar {
			never(rw, r)
			return
		}
		w.artifacts(rw, r)
	}))
	m := w.start()
	m.awaitReady()
	fill := connect(t, m.images, "/v2/r/"+image+"/blobs/"+half)
	download := connect(t, m.main, "/artifacts/registry"+jar)
	<-begun
	<-begun
	fill.want(t, "HTTP/1.1 200 OK")
	began := time.Now()
	if err := m.stop(); err != nil {
		t.Fatal(err)
	}
	took := time.Since(began)
	t.Logf("the stop took %d ms", took.Milliseconds())
	if took > gitLimit {
		t.Errorf("the stop took %s", took)
	}
	download.wantStopping(t, 502)
	if _, err := io.Copy(io.Discard, fill); err == nil {
		t.Error("the cut blob ended cleanly")
	}
	nothingLeft(t)
	for _, dir := range []string{w.s.ArtifactsDir, w.s.ImagesDir} {
		_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && !strings.HasSuffix(path, ".type") && !strings.Contains(path, "/tmp/") {
				t.Errorf("%s is left", path)
			}
			return nil
		})
	}

	w.registry.Others(http.HandlerFunc(w.artifacts))
	again := w.start()
	again.awaitReady()
	again.wantArtifact(jar)
	if left, err := os.ReadDir(w.s.ImagesDir + "/tmp"); err != nil || len(left) != 0 {
		t.Errorf("tmp holds %v (%v)", left, err)
	}
}

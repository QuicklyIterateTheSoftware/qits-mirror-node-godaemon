package githttp

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/doors"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/events"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/gitsync"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/probe"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// node is the whole git part against the stand-in platform, as Java's
// MirrorNodeEndToEndTest wires it.
type node struct {
	*testing.T
	p     *standin.Platform
	node  *gitsync.Node
	data  string
	addr  string
	start func()
}

func newNode(t *testing.T) *node {
	p, log := standin.NewPlatform(t), &standin.Log{}
	n := &node{T: t, p: p, data: filepath.Join(t.TempDir(), "data")}
	for _, name := range []string{"alpha", "beta"} {
		p.Seed(name)
		p.List("repo-"+name, name)
	}
	tokens := p.Tokens()
	runner := gitstore.NewRunner("git", standin.GitEnv(t.TempDir()), 2*time.Minute)
	store := gitstore.New(gitstore.Config{DataDir: n.data, GithostURL: p.GithostURL(), Git: runner, Tokens: tokens, Log: log.Logger()})
	directory := platform.NewDirectory(platform.Config{Client: p.Client, ProjectsURL: p.Origin, GithostURL: p.Origin, Tokens: tokens, Log: log.Logger()})
	n.node = gitsync.NewNode(gitsync.Config{List: directory.List, Store: store, Parallelism: 2, Log: log.Logger(),
		FirstRetry: 200 * time.Millisecond, MaxRetry: time.Second, ListingRetry: 200 * time.Millisecond})
	server, err := New(Config{DataDir: n.data, Servable: n.node.Servable, Git: runner, Log: log.Logger()})
	if err != nil {
		t.Fatal(err)
	}
	parts := doors.Parts{Git: n.node.NotReadyBecause}
	n.addr = serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !parts.Serve(w, r) {
			server.ServeHTTP(w, r)
		}
	}), 0, log.Logger())
	follower := events.NewFollower(events.Config{Client: p.Client, EventsURL: p.Origin, Tokens: tokens, Listener: n.node,
		Log: log.Logger(), IdleLimit: 5 * time.Second, FirstBackoff: 100 * time.Millisecond, MaxBackoff: 300 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	followed := make(chan struct{})
	n.start = func() {
		n.node.Start()
		go func() { follower.Run(ctx); close(followed) }()
	}
	t.Cleanup(func() {
		cancel()
		<-followed
		if !n.node.Stop(wait) || !server.Stop(wait) {
			t.Error("the git part does not stop")
		}
		if t.Failed() {
			t.Log(log.String())
		}
	})
	return n
}

func (n *node) url(project, name string) string {
	return "http://" + n.addr + "/git/" + project + "/" + name
}

func (n *node) status(path string) (int, string) {
	n.Helper()
	resp, err := http.Get("http://" + n.addr + path)
	if err != nil {
		n.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		n.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func (n *node) want(status int, path string) {
	n.Helper()
	if got, body := n.status(path); got != status {
		n.Errorf("%s: %d %s", path, got, body)
	}
}

func (n *node) wantLive() {
	n.Helper()
	host, port, _ := strings.Cut(n.addr, ":")
	env := map[string]string{"QITS_MIRROR_NODE_BIND_ADDRESS": host, "QITS_MIRROR_NODE_PORT": port}
	if code := probe.Run(func(name string) string { return env[name] }, io.Discard); code != probe.Live {
		n.Error("the probe says", code)
	}
}

func (n *node) ready() bool {
	status, _ := n.status("/ready")
	return status == 200
}

// main is what a client sees on main, "" when it sees nothing.
func (n *node) main(project, name string) string {
	out, err := standin.TryGit(n, "", "ls-remote", n.url(project, name), "refs/heads/main")
	if err != nil {
		return ""
	}
	commit, _, _ := strings.Cut(out, "\t")
	return commit
}

func (n *node) githostMain(name string) string {
	return standin.Git(n, n.p.Bare(name), "rev-parse", "refs/heads/main")
}

// Java: MirrorNodeEndToEndTest.theMirrorServesUploadPackFollowsPushesAndRefusesEverythingElse
func TestTheMirrorServesUploadPackFollowsPushesAndRefusesEverythingElse(t *testing.T) {
	n := newNode(t)
	id := n.p.ProjectID
	n.want(503, "/ready")
	n.want(503, "/ready/git")
	n.want(200, "/live")
	n.wantLive()

	n.start()
	standin.Await(t, "the clones", func() bool { return strings.Contains(n.node.NotReadyBecause(), "stream") })
	if status, body := n.status("/ready"); status != 503 || !strings.Contains(body, "event stream") {
		t.Error(status, body)
	}
	n.p.OpenStream()
	standin.Await(t, "readiness", n.ready)
	n.want(200, "/ready/git")
	n.want(503, "/ready/artifacts")
	n.want(503, "/ready/images")
	n.wantLive()

	work := filepath.Join(t.TempDir(), "work")
	out, err := standin.TryGitWith(t, "", []string{"GIT_TRACE_PACKET=1"}, "-c", "protocol.version=2", "clone", n.url(id, "alpha.git"), work)
	if err != nil || !strings.Contains(out, "version 2") {
		t.Fatal(err, out)
	}
	before := n.githostMain("alpha")
	if got := standin.Git(t, work, "rev-parse", "HEAD"); got != before {
		t.Error(got, before)
	}
	standin.Git(t, "", "ls-remote", n.url(n.p.Slug, "beta"))

	after := standin.Commit(t, n.p.Bare("alpha"), "refs/heads/main", "second commit")
	n.p.Send(standin.Frame("SCMPublishCommit", map[string]string{"repoId": "repo-alpha"}))
	standin.Await(t, "the push", func() bool { return n.main(id, "alpha") == after })
	standin.Git(t, work, "fetch", "origin")
	standin.Git(t, work, "cat-file", "-e", after+"^{commit}")

	base := "/git/" + id
	n.want(403, base+"/alpha.git/info/refs?service=git-receive-pack")
	n.want(403, base+"/unknown/info/refs?service=git-receive-pack")
	resp, err := http.Post(n.url(id, "alpha.git/git-receive-pack"), "", strings.NewReader("0000"))
	if err != nil || resp.StatusCode != 403 {
		t.Error(resp, err)
	}
	if out, err := standin.TryGit(t, work, "push", "origin", "HEAD:refs/heads/from-mirror"); err == nil {
		t.Error("a push through the mirror must fail", out)
	}
	if got := standin.Git(t, n.p.Bare("alpha"), "branch", "--list", "from-mirror"); got != "" {
		t.Error(got)
	}
	n.want(403, base+"/alpha.git/HEAD")
	n.want(403, base+"/alpha.git/info/refs")
	n.want(403, "/elsewhere")
	n.want(404, base+"/unknown/info/refs?service=git-upload-pack")

	req, _ := http.NewRequest(http.MethodPost, n.url(id, "alpha/git-upload-pack"), strings.NewReader(zipped(lsRefs)))
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Git-Protocol", "version=2")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || !strings.Contains(string(refs), after+" refs/heads/main") {
		t.Error(resp.StatusCode, string(refs), err)
	}

	gamma := n.p.Seed("gamma")
	n.p.List("repo-gamma", "gamma")
	n.p.Send(standin.Frame("SCMPublishCommit", map[string]string{"repoId": "repo-gamma", "projectId": id, "repoName": "gamma"}))
	standin.Await(t, "the new repository", func() bool { return n.main(id, "gamma") == gamma })

	form := n.p.TokenRequests()[0]
	for _, part := range []string{"grant_type=client_credentials", "client_secret=s3cret", "audience=qits-platform"} {
		if !strings.Contains(form, part) {
			t.Error("the token request lacks", part)
		}
	}
	for _, line := range n.p.Requests() {
		if !strings.HasSuffix(line, "Bearer "+n.p.Token()) {
			t.Error(line)
		}
	}
	config, err := os.ReadFile(filepath.Join(n.data, id, "alpha.git", "config"))
	if err != nil || strings.Contains(string(config), n.p.Token()) || strings.Contains(string(config), "extraHeader") {
		t.Error(string(config), err)
	}
}

// Java: MirrorNodeEndToEndTest.aStreamReconnectFetchesEveryRepositoryAgain
func TestAStreamReconnectFetchesEveryRepositoryAgain(t *testing.T) {
	n := newNode(t)
	n.p.OpenStream()
	n.start()
	standin.Await(t, "readiness", n.ready)
	after := standin.Commit(t, n.p.Bare("beta"), "refs/heads/main", "pushed during an outage")
	n.p.DropStreams()
	standin.Await(t, "the push nobody announced", func() bool { return n.main(n.p.ProjectID, "beta") == after })
	standin.Await(t, "readiness", n.ready)
}

// Java: MirrorNodeEndToEndTest.anArchiveIsServedUnderItsNewNameWithoutAReconnect
func TestAnArchiveIsServedUnderItsNewNameWithoutAReconnect(t *testing.T) {
	n := newNode(t)
	id := n.p.ProjectID
	n.p.OpenStream()
	n.start()
	standin.Await(t, "readiness", n.ready)
	standin.Git(t, "", "ls-remote", n.url(id, "alpha"))
	connects := n.p.Connects()

	if err := os.Rename(n.p.Bare("alpha"), n.p.Bare("archived_alpha")); err != nil {
		t.Fatal(err)
	}
	n.p.List("repo-alpha", "archived_alpha")
	n.p.Send(standin.Frame("RepositoryArchived", map[string]string{"repositoryId": "repo-alpha", "projectSlug": n.p.Slug, "newName": "archived_alpha"}))

	standin.Await(t, "the new name", func() bool { return n.main(id, "archived_alpha") == n.githostMain("archived_alpha") })
	standin.Await(t, "the end of the old name", func() bool {
		status, _ := n.status("/git/" + id + "/alpha/info/refs?service=git-upload-pack")
		return status == 404
	})
	standin.Git(t, "", "ls-remote", n.url(id, "beta"))
	if got := n.p.Connects(); got != connects {
		t.Error("the stream was opened again:", strconv.Itoa(got))
	}
}

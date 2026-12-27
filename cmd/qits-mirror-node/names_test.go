package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/names"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

func TestAStartWithoutANameServerThatAnswersExitsOne(t *testing.T) {
	silent := standin.StartNames(t, "127.0.0.1", 0)
	silent.Silent(true)
	defer func(before names.Watch) { nameWatch = before }(nameWatch)
	for says, servers := range map[string][]string{
		" names no server and " + standin.NotFound:           {"none"},
		" answers (127.0.0.1) and " + standin.NotFound + " ": {"127.0.0.1"},
	} {
		nameWatch.Check = names.Check{File: standin.ResolvConf(t, servers...), Port: silent.Port, Limit: 2 * time.Second}
		env := imagesOnly(t, freePort(t))
		env[settings.TokenURL] = "http://" + standin.NotFound + "/idp/token"
		// Without the check the mirror would run until this ends, and exit with 0.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		code, out := execute(ctx, env)
		cancel()
		if code != 1 || strings.Count(out, "\n") != 1 || !strings.Contains(out, "qits-mirror-node cannot start: ") ||
			!strings.Contains(out, says) || !strings.Contains(out, ". Exiting.") {
			t.Errorf("%d %s", code, out)
		}
	}
}

// withResolvConf makes this process, which is the daemon under test, take file for its
// /etc/resolv.conf. Two things are stood in, because a test cannot replace that file
// or listen on port 53: the path, port and times of the name server check, and the way
// of Go's resolver to its server. The resolver's questions, what it makes of the
// answers, and all else are the daemon's own.
func withResolvConf(file string) {
	port, err := strconv.ParseUint(os.Getenv("MIRROR_TEST_DNS_PORT"), 10, 16)
	if err != nil {
		panic(err)
	}
	duration := func(name string) time.Duration { // 0 is the usual one
		d, _ := time.ParseDuration(os.Getenv(name))
		return d
	}
	nameWatch = names.Watch{Every: duration("MIRROR_TEST_EVERY"), Patience: duration("MIRROR_TEST_PATIENCE"),
		Check: names.Check{File: file, Port: uint16(port), Limit: duration("MIRROR_TEST_LIMIT")}}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		text, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		_, server, _ := strings.Cut(string(text), "nameserver ")
		// A *net.UDPConn as it is: the resolver frames for TCP what is no net.PacketConn.
		return (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort(strings.TrimSpace(server), strconv.Itoa(int(port))))
	}}
}

// process is the daemon as docker starts it: this binary again.
type process struct {
	*exec.Cmd
	out   *standin.Log
	ended chan error
	began time.Time
}

func startProcess(t *testing.T, env map[string]string, more ...string) *process {
	t.Helper()
	p := &process{Cmd: exec.Command(os.Args[0]), out: &standin.Log{}, ended: make(chan error, 1), began: time.Now()}
	p.Env = append([]string{"MIRROR_UNDER_TEST=yes", "PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, more...)
	for name, value := range env {
		p.Env = append(p.Env, name+"="+value)
	}
	p.Stdout, p.Stderr = p.out, p.out
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { p.ended <- p.Wait(); close(gone) }()
	t.Cleanup(func() {
		_ = p.Process.Kill()
		<-gone
		if t.Failed() {
			t.Log(p.out)
		}
	})
	return p
}

// exit waits for the process and is its exit code, -1 for one that a signal killed.
func (p *process) exit(t *testing.T) int {
	t.Helper()
	select {
	case <-p.ended:
		return p.ProcessState.ExitCode()
	case <-time.After(time.Minute):
		t.Fatal("the process did not end")
		return 0
	}
}

func (p *process) awaitLive(t *testing.T, env map[string]string) {
	t.Helper()
	standin.Await(t, "/live", func() bool {
		resp, err := http.Get("http://127.0.0.1:" + env[settings.Port] + "/live")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode == 200 && bytes.Equal(body, []byte("live\n"))
	})
}

// platformByName is a stand-in platform that only the name server can lead to, and
// how often it was asked for a token.
func platformByName(t *testing.T) (env map[string]string, asked *atomic.Int32) {
	asked = &atomic.Int32{}
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/idp/token" && strings.HasPrefix(r.Host, standin.NotFound+":") {
			asked.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(platform.Close)
	env = everything(t)
	env[settings.TokenURL] = fmt.Sprintf("http://%s:%d/idp/token", standin.NotFound, platform.Listener.Addr().(*net.TCPAddr).Port)
	return env, asked
}

// The way out of an outdated resolv.conf, but for docker, which copies the machine's
// file anew when it starts the container again; here the test writes it.
func TestAStartWithAnOutdatedFileEndsAndTheNextOneWithTheNewFileReachesThePlatform(t *testing.T) {
	answering := standin.StartNames(t, "127.0.0.1", 0)
	answering.Finds(standin.NotFound)
	silent := standin.StartNames(t, "127.0.0.2", answering.Port)
	silent.Silent(true)
	env, asked := platformByName(t)
	file := standin.ResolvConf(t, silent.Address)
	test := []string{"MIRROR_TEST_RESOLV_CONF=" + file, "MIRROR_TEST_DNS_PORT=" + strconv.Itoa(int(answering.Port))}

	outdated := startProcess(t, env, test...)
	code, took := outdated.exit(t), time.Since(outdated.began)
	if out := outdated.out.String(); code != 1 || !strings.Contains(out, "qits-mirror-node cannot start: no server of "+file+
		" answers (127.0.0.2) and "+standin.NotFound+" is not found; ") {
		t.Fatal(code, out)
	}
	t.Logf("the start took %d ms", took.Milliseconds())
	if took >= 10*time.Second { // docker would not lengthen its pauses
		t.Errorf("the start took %s", took)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the platform was asked %d times", n)
	}

	standin.NameServers(t, file, answering.Address)
	next := startProcess(t, env, test...)
	next.awaitLive(t, env)
	standin.Await(t, "the token request", func() bool { return asked.Load() > 0 })
	if err := next.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := next.exit(t); code != 0 {
		t.Fatal(code)
	}
}

func TestANameServerThatFallsSilentEndsTheProcessWithOne(t *testing.T) {
	server := standin.StartNames(t, "127.0.0.1", 0)
	server.Finds(standin.NotFound)
	env, _ := platformByName(t)
	file := standin.ResolvConf(t, server.Address)
	p := startProcess(t, env, "MIRROR_TEST_RESOLV_CONF="+file, "MIRROR_TEST_DNS_PORT="+strconv.Itoa(int(server.Port)),
		"MIRROR_TEST_EVERY=20ms", "MIRROR_TEST_PATIENCE=1s", "MIRROR_TEST_LIMIT=2s")
	p.awaitLive(t, env)
	until := server.Asked() + 3
	standin.Await(t, "more checks", func() bool { return server.Asked() >= until })
	server.Silent(true)
	// It still serves when the silence begins.
	standin.Await(t, "the warning", func() bool { return p.out.Count("The mirror ends if this lasts 1s") == 1 })
	p.awaitLive(t, env)
	if code := p.exit(t); code != 1 {
		t.Fatal(code)
	}
	out := p.out.String()
	last := out[strings.LastIndex(out, "\ntime=")+1:] // a build with coverage adds a line of its own
	if !strings.Contains(last, "qits-mirror-node: the name server check has failed for ") || !strings.Contains(last, ". Exiting.") {
		t.Errorf("the last line is %s", last)
	}
}

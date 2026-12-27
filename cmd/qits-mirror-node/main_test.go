package main

import (
	"bufio"
	"context"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
)

// TestMain is the daemon itself when a test starts this binary again.
func TestMain(m *testing.M) {
	if os.Getenv("MIRROR_UNDER_TEST") != "" {
		if file := os.Getenv("MIRROR_TEST_RESOLV_CONF"); file != "" {
			withResolvConf(file)
		}
		main()
	}
	os.Exit(m.Run())
}

func execute(ctx context.Context, env map[string]string, args ...string) (int, string) {
	var out strings.Builder
	code := run(ctx, args, func(name string) string { return env[name] }, &out)
	return code, out.String()
}

func imagesOnly(t *testing.T, port int) map[string]string {
	return map[string]string{
		settings.Git: "false", settings.Images: "true",
		settings.ClientID: "node-mirror-abc", settings.ClientSecret: "s3cret",
		settings.TokenURL: "http://127.0.0.1:1/idp/token", settings.RegistryURL: "http://127.0.0.1:1",
		settings.ImagesDir: t.TempDir(), settings.ImagesBindAddress: "127.0.0.1", settings.ImagesPort: strconv.Itoa(port),
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func TestTheVersionIsOneLineAndNeedsNoSettings(t *testing.T) {
	if code, out := execute(t.Context(), nil, "--version"); code != 0 || out != "qits-mirror-node dev\n" {
		t.Fatal(code, out)
	}
	// Java answers it only as the one argument.
	if code, _ := execute(t.Context(), nil, "--version", "x"); code != 2 {
		t.Fatal(code)
	}
}

func TestTheProbeNeedsNoCredentialsAndExitsOneWithoutAServer(t *testing.T) {
	env := map[string]string{settings.BindAddress: "127.0.0.1", settings.Port: strconv.Itoa(freePort(t))}
	if code, out := execute(t.Context(), env, "probe", "ignored"); code != 1 || !strings.HasPrefix(out, "no answer from ") {
		t.Fatal(code, out)
	}
}

// Java: MirrorNodeSettingsTest, the halves of these four that run Main:
// anEmptyEnvironmentRefusesTheStartWithExitTwo,
// aFlagThatIsNotABooleanOrBothPartsOffRefusesTheStart,
// everyPartOffRefusesTheStartWithExitTwo,
// imagesWithoutTheRegistryUrlRefusesTheStartWithExitTwo.
func TestBadSettingsExitTwoWithOneSentence(t *testing.T) {
	allOff, noRegistry := imagesOnly(t, 1), imagesOnly(t, 1)
	allOff[settings.Images] = "false"
	delete(noRegistry, settings.RegistryURL)
	for name, env := range map[string]map[string]string{"empty": nil, "every part off": allOff, "no registry url": noRegistry} {
		code, out := execute(t.Context(), env)
		if code != 2 || strings.Count(out, "\n") != 1 || !strings.Contains(out, "qits-mirror-node cannot start: ") ||
			!strings.Contains(out, ". Exiting.") || strings.Contains(out, "s3cret") {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
}

func TestADirectoryThatCannotBeMadeExitsTwo(t *testing.T) {
	file := t.TempDir() + "/file"
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, says := range map[string]string{
		settings.DataDir:      "the data directory " + file + "/x cannot be created (",
		settings.ArtifactsDir: "the artifacts directory " + file + "/x cannot be created (",
		settings.ImagesDir:    "the images directory " + file + "/x cannot be opened (",
	} {
		env := everything(t)
		env[name] = file + "/x"
		if code, out := execute(t.Context(), env); code != 2 || !strings.Contains(out, "qits-mirror-node cannot start: "+says) {
			t.Error(name, code, out)
		}
	}
}

// everything has all three parts on, and a platform that refuses every connection.
func everything(t *testing.T) map[string]string {
	env := imagesOnly(t, freePort(t))
	for name, value := range map[string]string{settings.Git: "true", settings.Artifacts: "true",
		settings.DataDir: t.TempDir(), settings.ArtifactsDir: t.TempDir(),
		settings.BindAddress: "127.0.0.1", settings.Port: strconv.Itoa(freePort(t)),
		settings.GithostURL: "http://127.0.0.1:1/git", settings.EventsURL: "http://127.0.0.1:1", settings.ProjectsURL: "http://127.0.0.1:1",
	} {
		env[name] = value
	}
	return env
}

// Java has no such test: Quarkus takes the signal there.
func TestASigtermEndsTheProcessWithZero(t *testing.T) {
	daemon := exec.CommandContext(t.Context(), os.Args[0])
	daemon.Env = []string{"MIRROR_UNDER_TEST=yes", "PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	for name, value := range everything(t) {
		daemon.Env = append(daemon.Env, name+"="+value)
	}
	out, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	lines, said := bufio.NewScanner(out), ""
	for lines.Scan() {
		said += lines.Text() + "\n"
		if strings.Contains(lines.Text(), "the repository listing could not be read") { // it runs
			break
		}
	}
	began := time.Now()
	if err := daemon.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(out)
	if err := daemon.Wait(); err != nil || !strings.Contains(string(rest), "qits-mirror-node stopped") {
		t.Fatalf("%v\n%s%s", err, said, rest)
	}
	t.Logf("the stop took %d ms", time.Since(began).Milliseconds())
}

func TestTheMemoryLimitIsSetUnlessTheEnvironmentHasOne(t *testing.T) {
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(math.MaxInt64))
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []struct {
		environment string
		want        int64
	}{{"200MiB", math.MaxInt64}, {"", memoryLimit}} {
		env := imagesOnly(t, freePort(t))
		env["GOMEMLIMIT"] = c.environment
		if code, out := execute(stopped, env); code != 0 {
			t.Fatal(code, out)
		}
		if limit := debug.SetMemoryLimit(-1); limit != c.want {
			t.Errorf("GOMEMLIMIT=%q: the limit is %d, not %d", c.environment, limit, c.want)
		}
	}
}

func TestAPortThatIsTakenExitsOne(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	port := taken.Addr().(*net.TCPAddr).Port
	if code, out := execute(t.Context(), imagesOnly(t, port)); code != 1 ||
		!strings.Contains(out, "qits-mirror-node cannot listen on 127.0.0.1:"+strconv.Itoa(port)+" (") {
		t.Fatal(code, out)
	}
}

func TestAStopExitsZeroAndTheLogHasNoSecret(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	code, out := execute(ctx, imagesOnly(t, freePort(t)))
	if code != 0 || strings.Contains(out, "s3cret") {
		t.Fatal(code, out)
	}
	for _, line := range []string{"qits-mirror-node dev starting: MirrorNodeSettings[clientId=node-mirror-abc, ",
		"serving the image cache on 127.0.0.1:", "qits-mirror-node stopped"} {
		if !strings.Contains(out, line) {
			t.Errorf("%q is not in %s", line, out)
		}
	}
}

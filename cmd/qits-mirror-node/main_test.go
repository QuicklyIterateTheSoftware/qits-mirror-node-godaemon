package main

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
)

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
	env := imagesOnly(t, 1)
	file := env[settings.ImagesDir] + "/file"
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env[settings.ImagesDir] = file + "/images"
	if code, out := execute(t.Context(), env); code != 2 || !strings.Contains(out, "the images directory "+file+"/images cannot be opened (") {
		t.Fatal(code, out)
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

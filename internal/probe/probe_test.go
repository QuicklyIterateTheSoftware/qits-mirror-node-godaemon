package probe

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
)

// The four Java tests that use Probe need a server of the daemon's. The one
// without a server is here, the other three are in internal/app.

func at(t *testing.T, port int) settings.Env {
	t.Helper()
	return func(name string) string {
		return map[string]string{settings.BindAddress: "127.0.0.1", settings.Port: strconv.Itoa(port)}[name]
	}
}

func run(env settings.Env) (int, string) {
	var out strings.Builder
	return Run(env, &out), out.String()
}

// Java: ArtifactsProxyTest.theProbeFailsWhenNothingServes.
func TestTheProbeFailsWhenNothingServes(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	code, out := run(at(t, port))
	if code != NotLive || !strings.HasPrefix(out, "no answer from 127.0.0.1:"+strconv.Itoa(port)+": ") {
		t.Fatal(code, out)
	}
}

func TestTheProbePrintsStatusAndTextAndOnlyA200IsLive(t *testing.T) {
	for status, want := range map[int]int{200: Live, 204: NotLive, 404: NotLive, 503: NotLive} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/live" {
				t.Error(r.Method, r.URL.Path)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, " live\n")
		}))
		code, out := run(at(t, s.Listener.Addr().(*net.TCPAddr).Port))
		s.Close()
		line := strconv.Itoa(status) + " live\n"
		if status == 204 {
			line = "204 \n"
		}
		if code != want || out != line {
			t.Errorf("%d: %d %q", status, code, out)
		}
	}
}

func TestTheProbeSaysWhatIsWrongWithItsEnvironment(t *testing.T) {
	code, out := run(func(name string) string { return map[string]string{settings.Port: "x"}[name] })
	if code != NotLive || out != "QITS_MIRROR_NODE_PORT is not a number: x\n" {
		t.Fatal(code, out)
	}
}

func TestAServerThatAcceptsAndStaysSilentIsNotLive(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if _, _, err := ask("http://"+l.Addr().String()+"/live", 100*time.Millisecond); err == nil {
		t.Fatal("an answer from nobody")
	}
}

package names

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// The servers share a port, as the real ones do. Nothing listens at closed.
const (
	first  = "127.0.0.1"
	second = "127.0.0.2"
	closed = "127.0.0.3"
)

func TestOneAnswerOfAnyKindIsEnoughAndSilenceIsAnError(t *testing.T) {
	good := standin.StartNames(t, first, 0)
	silent := standin.StartNames(t, second, good.Port)
	silent.Silent(true)
	failing := standin.StartNames(t, first, 0)
	failing.Code(2) // SERVFAIL
	refusing := standin.StartNames(t, first, 0)
	refusing.Code(5) // REFUSED
	confused := standin.StartNames(t, first, 0)
	confused.WrongID()
	v6 := standin.StartNames(t, "::1", 0)
	for _, c := range []struct {
		name     string
		port     uint16
		servers  []string
		platform string
		says     string // "" for no error
	}{
		{"one that answers", good.Port, []string{first}, standin.NotFound, ""},
		{"one that answers SERVFAIL", failing.Port, []string{first}, standin.NotFound, ""},
		{"one that answers REFUSED", refusing.Port, []string{first}, standin.NotFound, ""},
		{"one with IPv6", v6.Port, []string{"::1"}, standin.NotFound, ""},
		{"a silent one", good.Port, []string{second}, standin.NotFound, "no server of FILE answers (127.0.0.2) and " + standin.NotFound + " is not found; "},
		{"a closed port", good.Port, []string{closed}, standin.NotFound, "no server of FILE answers (127.0.0.3) and "},
		{"an answer to another question", confused.Port, []string{first}, standin.NotFound, "no server of FILE answers (127.0.0.1) and "},
		{"silent and closed ones beside one that answers", good.Port, []string{second, closed, first}, standin.NotFound, ""},
		{"the fourth is not asked", good.Port, []string{second, closed, second, first}, standin.NotFound,
			"no server of FILE answers (127.0.0.2, 127.0.0.3, 127.0.0.2) and "},
		{"what is no address does not count", good.Port, []string{"none", "localhost", "", first + ":53"}, standin.NotFound,
			"FILE names no server and " + standin.NotFound + " is not found; "},
		{"nor does it take a place", good.Port, []string{"none", "none", "none", first}, standin.NotFound, ""},
		{"none", good.Port, nil, standin.NotFound, "FILE names no server and "},
		{"an address needs none", good.Port, nil, "127.0.0.1", ""},
		{"nor one that answers", good.Port, []string{second}, "127.0.0.1", ""},
		{"a name of the hosts file needs none", good.Port, []string{second}, "localhost", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			check := Check{File: standin.ResolvConf(t, c.servers...), Platform: c.platform, Port: c.port, Limit: 10 * time.Second}
			if c.says != "" {
				check.Limit = time.Second
			}
			err := check.Run(t.Context())
			if c.says == "" {
				if err != nil {
					t.Error(err)
				}
			} else if says := strings.ReplaceAll(c.says, "FILE", check.File); err == nil || !strings.HasPrefix(err.Error(), says) {
				t.Errorf("%v, not %s", err, says)
			}
		})
	}
}

func TestAMissingFileNamesNoServerAndAnUnreadableOneSaysNothing(t *testing.T) {
	missing := Check{File: filepath.Join(t.TempDir(), "none"), Platform: standin.NotFound}
	if err := missing.Run(t.Context()); err == nil || !strings.Contains(err.Error(), " names no server ") {
		t.Error(err)
	}
	directory := Check{File: t.TempDir(), Platform: standin.NotFound}
	if err := directory.Run(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestEveryCheckReadsTheFileAnew(t *testing.T) {
	server := standin.StartNames(t, first, 0)
	check := Check{File: standin.ResolvConf(t, closed), Platform: standin.NotFound, Port: server.Port}
	if err := check.Run(t.Context()); err == nil {
		t.Error("a closed port is good")
	}
	standin.NameServers(t, check.File, first)
	if err := check.Run(t.Context()); err != nil {
		t.Error(err)
	}
	if err := os.Remove(check.File); err != nil {
		t.Fatal(err)
	}
	if err := check.Run(t.Context()); err == nil {
		t.Error("no file is good")
	}
}

func TestACheckThatIsCancelledEndsAtOnceAndIsNoFailure(t *testing.T) {
	silent := standin.StartNames(t, first, 0)
	silent.Silent(true)
	check := Check{File: standin.ResolvConf(t, first), Platform: standin.NotFound, Port: silent.Port, Limit: time.Hour}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- check.Run(ctx) }()
	standin.Await(t, "the question", func() bool { return silent.Asked() == 1 })
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(30 * time.Second):
		t.Error("it did not end")
	}
}

func TestTheUsualLimits(t *testing.T) {
	if Limit != 5*time.Second || Every != 30*time.Second || Patience != 5*time.Minute || dnsPort != 53 {
		t.Error(Limit, Every, Patience, dnsPort)
	}
}

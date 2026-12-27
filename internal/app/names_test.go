package app

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/names"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// watching asks the server often. The platform's host is not found, so that the
// server alone decides.
func watching(t *testing.T, server *standin.Names) names.Watch {
	return names.Watch{Every: 10 * time.Millisecond, Check: names.Check{
		File: standin.ResolvConf(t, server.Address), Platform: standin.NotFound, Port: server.Port}}
}

func checks(t *testing.T, server *standin.Names, count int) {
	t.Helper()
	until := server.Asked() + count
	standin.Await(t, "more checks", func() bool { return server.Asked() >= until })
}

func TestAMirrorWhoseNameServerFallsSilentEndsInOrderWithAnError(t *testing.T) {
	w := newWorld(t, "artifacts")
	server := standin.StartNames(t, "127.0.0.1", 0)
	w.watch = watching(t, server)
	w.watch.Check.Limit, w.watch.Patience = 2*time.Second, time.Second
	w.toRegistry.hold("/artifacts/maven/")
	a, err := New(w.s, w.watch, w.log.Logger())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Listen(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- a.Run(t.Context()) }()
	download := connect(t, a.Addresses()[0], "/artifacts/registry"+jar)
	w.toRegistry.awaitHeld(t, "/artifacts/maven/", 1)
	checks(t, server, 3)
	select {
	case err := <-ended:
		t.Fatal("it ended while the server answered: ", err)
	default:
	}
	server.Silent(true)
	select {
	case err := <-ended:
		if err == nil || !strings.HasPrefix(err.Error(), "the name server check has failed for ") || !strings.Contains(err.Error(), "(127.0.0.1)") {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("it did not end")
	}
	download.wantStopping(t, 502)
	nothingLeft(t)
}

func TestAShortSilenceEndsNothingAndIsLoggedOnce(t *testing.T) {
	w := newWorld(t, "images")
	server := standin.StartNames(t, "127.0.0.1", 0)
	w.watch = watching(t, server)
	w.watch.Check.Limit = 2 * time.Second
	m := w.start()
	// The second round shows that a good check has ended the first silence.
	for round := 1; round <= 2; round++ {
		server.Silent(true)
		standin.Await(t, "the warning", func() bool { return w.log.Count("The mirror ends if this lasts 5m0s") == round })
		checks(t, server, 1)
		server.Silent(false)
		standin.Await(t, "the end of the silence", func() bool { return w.log.Count("the name server check is good again after ") == round })
		if n := w.log.Count("The mirror ends if this lasts"); n != round {
			t.Errorf("%d warnings after %d silences", n, round)
		}
	}
	expect(t, m.doors(), "/live", 200, "live\n")
	if err := m.stop(); err != nil {
		t.Fatal(err)
	}
	nothingLeft(t)
}

func TestAnOutageOfThePlatformBesideAServerThatAnswersChangesNothing(t *testing.T) {
	w := newWorld(t, "artifacts")
	first := w.start()
	first.awaitReady()
	first.wantArtifact(jar)
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}

	w.toPlatform.Close() // from here on every connection is refused
	w.toRegistry.Close()
	if _, err := http.Get(w.s.TokenURL); err == nil {
		t.Fatal("the platform still answers")
	}
	server := standin.StartNames(t, "127.0.0.1", 0)
	w.watch = watching(t, server)
	w.watch.Patience = time.Nanosecond // two checks that fail would end it
	m := w.start()
	checks(t, server, 10)
	expect(t, m.main, "/live", 200, "live\n")
	m.wantArtifact(jar)
	if n := w.log.Count("The mirror ends if"); n != 0 {
		t.Errorf("%d warnings about the name server", n)
	}
	if err := m.stop(); err != nil {
		t.Fatal(err)
	}
}

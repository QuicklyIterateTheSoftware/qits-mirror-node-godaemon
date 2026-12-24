package images

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// Java: RegistryUpstreamRetryTest.aConnectionFailureIsRetriedWithADoublingBackoffUntilTheBudgetAndThenThrown.
func TestAConnectionFailureIsRetriedWithADoublingBackoffUntilTheBudgetAndThenThrown(t *testing.T) {
	clock := newTicking()
	u, log := upstream(t, clock, nil)
	_, err := send(t, u, "http://"+closedPort(t)+"/v2/qits/app/manifests/1")
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatal(err)
	}
	// Capped at 5 s, the last wait cut to what is left of the 30 s; no attempt after it is spent.
	want := []time.Duration{500, 1000, 2000, 4000, 5000, 5000, 5000, 5000, 2500}
	for i := range want {
		want[i] *= time.Millisecond
	}
	if !slices.Equal(clock.slept, want) {
		t.Fatal(clock.slept)
	}
	for _, line := range []string{"GET 127.0.0.1, attempt 1, failed: ", "; retrying in 500 ms", "GET 127.0.0.1, attempt 10, failed: ", "; giving up after 30000 ms"} {
		if !strings.Contains(log.String(), line) {
			t.Errorf("%q is not in the log:\n%s", line, log)
		}
	}
}

// Java: RegistryUpstreamRetryTest.anInterruptedWaitEndsTheRetriesUnchanged.
func TestAnInterruptedWaitEndsTheRetriesUnchanged(t *testing.T) {
	stopping := errors.New("stopping")
	u, _ := upstream(t, nil, func(c *Config) {
		c.Sleep = func(context.Context, time.Duration) error { return stopping }
	})
	if _, err := send(t, u, "http://"+closedPort(t)+"/v2/qits/app/blobs/x"); err != stopping {
		t.Fatal(err)
	}
}

func TestAContextThatEndsInAWaitEndsIt(t *testing.T) {
	u, log := upstream(t, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := u.Send(ctx, "GET", "http://"+closedPort(t)+"/v2/a/blobs/x", nil); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	if strings.Count(log.String(), "attempt") > 1 {
		t.Fatal(log)
	}
}

func TestAContextThatEndsInARequestIsNotRetried(t *testing.T) {
	arrived := make(chan struct{})
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		close(arrived)
		<-r.Context().Done()
	}))
	defer s.Close()
	clock := newTicking()
	u, log := upstream(t, clock, nil)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-arrived; cancel() }()
	if _, err := u.Send(ctx, "GET", s.URL+"/v2/a/blobs/x", nil); err != context.Canceled {
		t.Fatal(err)
	}
	if requests.Load() != 1 || len(clock.slept) != 0 || log.String() != "" {
		t.Fatal(requests.Load(), clock.slept, log)
	}
}

// Java: RegistryUpstreamRetryTest.onlyWhatTheNextAttemptMaySeeDifferentlyIsTransient.
func TestOnlyWhatTheNextAttemptMaySeeDifferentlyIsTransient(t *testing.T) {
	var got []int
	for _, status := range []int{400, 401, 403, 404, 429, 500, 501, 502, 503, 504, 505} {
		if transient(status) {
			got = append(got, status)
		}
	}
	if !slices.Equal(got, []int{502, 503, 504}) {
		t.Fatal(got)
	}
}

// Java: ImageCacheEndToEndTest.aHeldBlobIsServedFromDiskAndTheSecondGetAsksNothingUpstream, its login.
func TestTheChallengeIsAnsweredOnceForManyRequests(t *testing.T) {
	g := newRegistry(t)
	g.serveBytes("/v2/qits/app/blobs/x", []byte("bytes"))
	u, _ := upstream(t, nil, nil)
	for range 3 {
		body, err := io.ReadAll(wantStatus(t, u, g.url+"/v2/qits/app/blobs/x", 200).Body)
		if err != nil || string(body) != "bytes" {
			t.Fatal(body, err)
		}
	}
	if want := []string{"service=registry.test&scope=repository%3Aqits%2Fapp%3Apull"}; !slices.Equal(g.asked, want) {
		t.Fatal(g.asked)
	}
}

// Java: ImageCacheEndToEndTest.aGatewayErrorUpstreamIsRetriedUntilTheRegistryAnswers.
func TestAGatewayErrorUpstreamIsRetriedUntilTheRegistryAnswers(t *testing.T) {
	g := newRegistry(t)
	g.serveBytes("/v2/qits/app/manifests/1.0", []byte("{}"))
	u, _ := upstream(t, newTicking(), nil)
	for _, status := range []int{502, 503, 504} {
		before, _ := g.counts()
		g.set(func() { g.fail = []int{status, status} })
		wantStatus(t, u, g.url+"/v2/qits/app/manifests/1.0", 200)
		if after, _ := g.counts(); after != before+3 {
			t.Errorf("%d: asked %d times", status, after-before)
		}
	}
}

func TestAfterTheBudgetTheLastAnswerIsTheCallers(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(503)
		_, _ = io.WriteString(w, "answer "+strconv.Itoa(int(requests.Add(1))))
	}))
	defer s.Close()
	clock := newTicking()
	u, log := upstream(t, clock, func(c *Config) { c.Budget = 2 * time.Second })
	body, err := io.ReadAll(wantStatus(t, u, s.URL+"/v2/a/manifests/1", 503).Body)
	if err != nil || string(body) != "answer 4" || !strings.Contains(log.String(), "attempt 4, answered 503; giving up after 2000 ms") {
		t.Fatalf("%q %v %s", body, err, log)
	}
}

// Java: ImageCacheEndToEndTest.anUpstreamThatDropsEveryConnectionIsAskedAgainAndThen502.
func TestAnUpstreamThatDropsEveryConnectionIsAskedAgain(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	clock := newTicking()
	u, _ := upstream(t, clock, func(c *Config) { c.Budget = 2 * time.Second })
	if _, err := send(t, u, "http://"+l.Addr().String()+"/v2/a/manifests/1"); err == nil {
		t.Fatal("answered")
	}
	if len(clock.slept) != 3 || accepted.Load() < 4 {
		t.Fatal(clock.slept, accepted.Load())
	}
}

// Java: ImageCacheEndToEndTest.anUpstreamThatRefusesConnectionsAtFirstIsWaitedForAndAnswers.
func TestAnUpstreamThatRefusesConnectionsAtFirstIsWaitedForAndAnswers(t *testing.T) {
	address := closedPort(t)
	clock := newTicking()
	clock.before = func(time.Duration) {
		if len(clock.slept) != 1 {
			return
		}
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Error(err)
			return
		}
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		_ = s.Listener.Close()
		s.Listener = l
		s.Start()
		t.Cleanup(s.Close)
	}
	u, _ := upstream(t, clock, nil)
	wantStatus(t, u, "http://"+address+"/v2/a/manifests/1", 200)
	if len(clock.slept) != 2 {
		t.Fatal(clock.slept)
	}
}

// Java: ImageCacheEndToEndTest.refusalsOtherThanAGatewayErrorPassThroughAfterOneRequest
// and the refusals of upstreamRefusalsPassThroughAndAConnectionFailureIs502.
func TestRefusalsOtherThanAGatewayErrorPassThroughAfterOneRequest(t *testing.T) {
	g := newRegistry(t)
	clock := newTicking()
	u, _ := upstream(t, clock, nil)
	url := g.url + "/v2/qits/app/manifests/latest"
	check := func(requests, mints int) {
		t.Helper()
		if r, m := g.counts(); r != requests || m != mints {
			t.Fatalf("%d requests and %d mints, want %d and %d", r, m, requests, mints)
		}
	}
	// A 401 to the minted token: the one mint, the one request with it, and no retry.
	g.set(func() { g.fail = []int{401} })
	wantStatus(t, u, url, 401)
	check(1, 1)
	// With a token held: the request, the one new token, the request again, and that answer.
	g.set(func() { g.fail = []int{401, 401} })
	wantStatus(t, u, url, 401)
	check(3, 2)
	for i, status := range []int{403, 404, 429, 500} {
		g.set(func() { g.fail = []int{status} })
		wantStatus(t, u, url, status)
		check(4+i, 2)
	}
	if len(clock.slept) != 0 {
		t.Fatal(clock.slept)
	}
}

// Java: ImageCacheEndToEndTest.aTokenRealmWithoutItsBackendIsAskedAgainAndARefusingOneIsNot.
func TestATokenRealmWithoutItsBackendIsAskedAgainAndARefusingOneIsNot(t *testing.T) {
	g := newRegistry(t)
	g.serveBytes("/v2/a/manifests/1", []byte("{}"))
	clock := newTicking()
	u, _ := upstream(t, clock, nil)
	g.set(func() { g.mints = []int{500} })
	_, err := send(t, u, g.url+"/v2/a/manifests/1")
	var final *Refused
	if want := "the token realm of " + g.url + " answered 500 for " + clientID; !errors.As(err, &final) || err.Error() != want {
		t.Fatal(err)
	}
	if _, mints := g.counts(); mints != 1 {
		t.Fatal(mints)
	}
	g.set(func() { g.mints = []int{503} })
	wantStatus(t, u, g.url+"/v2/a/manifests/1", 200)
	if _, mints := g.counts(); mints != 3 || len(clock.slept) != 1 {
		t.Fatal(mints, clock.slept)
	}
}

func TestATokenRealmThatStaysSilentIsAskedAgain(t *testing.T) {
	var asked atomic.Int32
	var s *httptest.Server
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token" && asked.Add(1) == 1:
			_, _ = io.WriteString(w, `{"token":`) // and then nothing: the limit covers the body
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case r.URL.Path == "/token":
			_, _ = io.WriteString(w, `{"token":"t"}`)
		case r.Header.Get("Authorization") != "Bearer t":
			w.Header().Set("WWW-Authenticate", "Bearer realm="+s.URL+"/token")
			w.WriteHeader(401)
		}
	}))
	defer s.Close()
	clock := newTicking()
	u, _ := upstream(t, clock, func(c *Config) { c.MintLimit = time.Second })
	wantStatus(t, u, s.URL+"/v2/a/blobs/x", 200)
	if asked.Load() != 2 || len(clock.slept) != 1 {
		t.Fatal(asked.Load(), clock.slept)
	}
}

func TestAnswersOfTheTokenRealm(t *testing.T) {
	for _, c := range []struct {
		answer string
		held   int    // how many seconds the token is used for
		err    string // instead
	}{
		{`{"token":"%s","expires_in":300}`, 240, ""},
		{`{"token":"%s","expires_in":100}`, 80, ""},
		{`{"access_token":"%s","expires_in":3600}`, 3540, ""},
		{`{"token":" ","access_token":"%s","expires_in":300}`, 240, ""},
		{`{"token":null,"access_token":"%s"}`, 48, ""},
		{`{"token":"%s"}`, 48, ""},
		{`{"token":"%s","expires_in":0}`, 48, ""},
		{`{"token":"%s","expires_in":-5}`, 48, ""},
		{`{"token":"%s","expires_in":null}`, 48, ""},
		{`{"token":"%s","expires_in":"300"}`, 48, ""},
		{`{"token":"%s","expires_in":300.9}`, 240, ""},
		{`{"token":"%s","expires_in":1e300}`, 365*24*3600 - 60, ""},
		{`{"expires_in":300}`, 0, "answered without a token"},
		{`["registry-token"]`, 0, "answered something not JSON"},
		{`registry-token`, 0, "answered something not JSON"},
		{``, 0, "answered something not JSON"},
		{`{"token":"registry-token\nX: y"}`, 0, "answered a token that no header can carry"},
	} {
		t.Run(c.answer, func(t *testing.T) {
			g := newRegistry(t)
			g.token = c.answer
			g.serveBytes("/v2/a/blobs/x", nil)
			clock := newTicking()
			u, _ := upstream(t, clock, nil)
			url := g.url + "/v2/a/blobs/x"
			if c.err != "" {
				var final *Refused
				if _, err := send(t, u, url); !errors.As(err, &final) || !strings.HasSuffix(err.Error(), c.err) || len(clock.slept) != 0 {
					t.Fatal(err, clock.slept)
				}
				return
			}
			wantStatus(t, u, url, 200)
			clock.advance(time.Duration(c.held)*time.Second - time.Millisecond)
			wantStatus(t, u, url, 200)
			if _, mints := g.counts(); mints != 1 {
				t.Fatal("asked for another token too early")
			}
			clock.advance(time.Millisecond)
			wantStatus(t, u, url, 200)
			if _, mints := g.counts(); mints != 2 {
				t.Fatal("still uses the old token")
			}
		})
	}
}

// The registry's own clock may be ahead of ours: the held token is refused, and
// replaced within the same request.
func TestAHeldTokenThatIsRefusedIsReplacedOnce(t *testing.T) {
	g := newRegistry(t)
	g.serveBytes("/v2/a/blobs/x", nil)
	u, _ := upstream(t, nil, nil)
	wantStatus(t, u, g.url+"/v2/a/blobs/x", 200)
	g.set(func() { g.minted++ })
	wantStatus(t, u, g.url+"/v2/a/blobs/x", 200)
	if _, mints := g.counts(); mints != 2 {
		t.Fatal(mints)
	}
}

func TestATokenIsKeptPerHostAndNotPerScope(t *testing.T) {
	var mu sync.Mutex
	var scopes []string
	var s *httptest.Server
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			mu.Lock()
			scopes = append(scopes, r.URL.Query().Get("scope"))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"token":"for-`+r.URL.Query().Get("scope")+`"}`)
			return
		}
		scope := strings.Split(r.URL.Path, "/")[2]
		if r.Header.Get("Authorization") != "Bearer for-"+scope {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+s.URL+`/token",scope="`+scope+`"`)
			w.WriteHeader(401)
		}
	}))
	defer s.Close()
	u, _ := upstream(t, nil, nil)
	for _, name := range []string{"a", "a", "b", "a"} {
		wantStatus(t, u, s.URL+"/v2/"+name+"/blobs/x", 200)
	}
	if !slices.Equal(scopes, []string{"a", "b", "a"}) {
		t.Fatal(scopes)
	}
	// Each request uses the token it got itself, however the others replace the held one.
	var all sync.WaitGroup
	for i := range 16 {
		all.Go(func() {
			resp, err := u.Send(t.Context(), "GET", s.URL+"/v2/"+string("ab"[i%2])+"/blobs/x", nil)
			if err != nil || resp.StatusCode != 200 {
				t.Error(resp, err)
				return
			}
			_ = resp.Body.Close()
		})
	}
	all.Wait()
}

func TestChallenges(t *testing.T) {
	for _, c := range []struct {
		lines []string
		query string // of the token request
	}{
		{[]string{`Bearer realm="%s",service="s",scope="repository:a:pull"`}, "service=s&scope=repository%3Aa%3Apull"},
		{[]string{`bearer Realm = "%s" , SERVICE = s`}, "service=s"},
		{[]string{`Bearer realm="%s",scope="repository:a:pull,push"`}, "scope=repository%3Aa%3Apull%2Cpush"},
		{[]string{`Bearer realm="%s",service="",scope=""`}, ""},
		{[]string{`Bearer realm=%s,service=s`}, "service=s"},
		{[]string{`Bearer realm="%s?x=1",service=s`}, "x=1&service=s"},
		{[]string{`Bearer realm="%s",service="a \"quoted\" name"`}, "service=a+%22quoted%22+name"},
		{[]string{`Basic realm="elsewhere"`, `Bearer realm="%s",service="s"`}, "service=s"},
		{[]string{`Basic realm="else, where", Bearer realm="%s",service="s"`}, "service=s"},
		{[]string{`Bearer realm="%s",service="s", Basic realm="elsewhere"`}, "service=s"},
		{[]string{`Negotiate YII=, Bearer service="other", Bearer realm="%s"`}, ""},
		{[]string{`Negotiate`, `Bearer realm="%s"`}, ""},
	} {
		t.Run(strings.Join(c.lines, "|"), func(t *testing.T) {
			g := newRegistry(t)
			g.serveBytes("/v2/a/blobs/x", nil)
			g.challenge = func(string) []string {
				var lines []string
				for _, line := range c.lines {
					lines = append(lines, strings.ReplaceAll(line, "%s", g.url+"/token"))
				}
				return lines
			}
			u, _ := upstream(t, nil, nil)
			wantStatus(t, u, g.url+"/v2/a/blobs/x", 200)
			if !slices.Equal(g.asked, []string{c.query}) {
				t.Fatalf("%q", g.asked)
			}
		})
	}
}

func TestAChallengeThatCannotBeAnswered(t *testing.T) {
	for _, c := range []struct{ line, err string }{
		{``, ""},
		{`Basic realm="x"`, ""},
		{`Bearer`, ""},
		{`Bearer service="s"`, ""},
		{`Bearerrealm="x"`, ""},
		{`="x", ,`, ""},
		{`Bearer realm=""`, "names a non-http realm"},
		{`Bearer realm="/token"`, "names a non-http realm"},
		{`Bearer realm="https:///token"`, "names a non-http realm"},
		{`Bearer realm="ftp://x/token"`, "names a non-http realm"},
		{`Bearer realm="http://x/%zz?signature"`, "names a malformed realm"},
		{`Bearer realm="`, "names a non-http realm"},
		{`Bearer realm="\`, "names a non-http realm"},
	} {
		t.Run(c.line, func(t *testing.T) {
			g := newRegistry(t)
			g.challenge = func(string) []string { return []string{c.line} }
			clock := newTicking()
			u, _ := upstream(t, clock, nil)
			resp, err := send(t, u, g.url+"/v2/a/blobs/x")
			if c.err == "" && (err != nil || resp.StatusCode != 401) {
				t.Fatal(resp, err)
			}
			var final *Refused
			if c.err != "" && (!errors.As(err, &final) || !strings.HasSuffix(err.Error(), c.err)) {
				t.Fatal(err)
			}
			if _, mints := g.counts(); mints != 0 || len(clock.slept) != 0 {
				t.Fatal(mints, clock.slept)
			}
		})
	}
}

// storage is where a registry redirects to: another origin. It records what it
// was sent.
func storage(t *testing.T, h http.HandlerFunc) (string, *[]string) {
	t.Helper()
	var mu sync.Mutex
	asked := &[]string{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*asked = append(*asked, r.Method+" "+r.RequestURI+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Accept"))
		mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s.URL, asked
}

func redirect(location string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(307)
	}
}

// Java: ImageCacheEndToEndTest.theImageMirrorIsReachedUnderItsSlugAndARedirectedBlobLosesTheBearer.
func TestARedirectedBlobLosesTheBearer(t *testing.T) {
	g := newRegistry(t)
	const signed = "/a//b%2Fc%20d/../e?signature=x%2Fy+z==&q=1&q"
	elsewhere, asked := storage(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "layer") })
	g.serve("/v2/hub/library/alpine/blobs/x", redirect(elsewhere+signed))
	u, _ := upstream(t, nil, nil)
	resp, err := u.Send(t.Context(), "GET", g.url+"/v2/hub/library/alpine/blobs/x", http.Header{"Accept": {"a/b"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "layer" {
		t.Fatal(string(body), err)
	}
	if want := []string{"GET " + signed + "  a/b"}; !slices.Equal(*asked, want) {
		t.Fatalf("%q", *asked)
	}
}

func TestARelativeRedirectKeepsTheBearerAndSoDoesTheWayBack(t *testing.T) {
	g := newRegistry(t)
	elsewhere, asked := storage(t, func(w http.ResponseWriter, _ *http.Request) { redirect(g.url+"/v2/a/blobs/z")(w, nil) })
	g.serve("/v2/a/blobs/x", redirect("y?signature=1"))
	g.serve("/v2/a/blobs/y", redirect(elsewhere))
	g.serveBytes("/v2/a/blobs/z", []byte("z"))
	u, _ := upstream(t, nil, nil)
	resp, err := u.Send(t.Context(), "HEAD", g.url+"/v2/a/blobs/x", nil)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Length") != "1" {
		t.Fatal(resp, err)
	}
	if want := []string{"HEAD /v2/a/blobs/x", "HEAD /v2/a/blobs/y", "HEAD /v2/a/blobs/z"}; !slices.Equal(g.requests, want) {
		t.Fatal(g.requests)
	}
	if !slices.Equal(*asked, []string{"HEAD /  "}) {
		t.Fatalf("%q", *asked)
	}
}

func TestRedirectsThatAreNotFollowed(t *testing.T) {
	for _, c := range []struct{ location, err string }{
		{"loop?signature=1", "more than 5 redirects from 127.0.0.1"},
		{"http://storage/%zz?signature=1", "a redirect to a malformed location from 127.0.0.1"},
		{"http://storage/a?signature=1 2", "a redirect to a malformed location from 127.0.0.1"},
		{"http:///a?signature=1", "a redirect to a malformed location from 127.0.0.1"},
		{"ftp://storage/a?signature=1", "a redirect to a non-http location from 127.0.0.1"},
	} {
		t.Run(c.location, func(t *testing.T) {
			g := newRegistry(t)
			g.serve("/v2/a/blobs/loop", redirect(c.location))
			clock := newTicking()
			u, _ := upstream(t, clock, nil)
			_, err := send(t, u, g.url+"/v2/a/blobs/loop")
			var final *Refused
			if !errors.As(err, &final) || err.Error() != c.err || len(clock.slept) != 0 {
				t.Fatal(err, clock.slept)
			}
			if requests, _ := g.counts(); strings.HasPrefix(c.location, "loop") && requests != 6 {
				t.Fatal(requests)
			}
		})
	}
	g := newRegistry(t)
	g.serve("/v2/a/blobs/x", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(302) })
	u, _ := upstream(t, nil, nil)
	wantStatus(t, u, g.url+"/v2/a/blobs/x", 302) // without a Location it is the answer
}

// A storage that is gone is retried from the registry, whose next redirect may
// go elsewhere; its signed URL is in no log line and no error.
func TestARedirectTargetThatIsGoneIsRetriedWithoutNamingIt(t *testing.T) {
	g := newRegistry(t)
	g.serve("/v2/a/blobs/x", redirect("http://"+closedPort(t)+"/a?signature=1"))
	clock := newTicking()
	u, log := upstream(t, clock, func(c *Config) { c.Budget = time.Second })
	if _, err := send(t, u, g.url+"/v2/a/blobs/x"); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatal(err)
	}
	if requests, _ := g.counts(); requests != 3 || !strings.Contains(log.String(), "giving up") {
		t.Fatal(requests, log)
	}
}

// The storage's challenge names a realm that has no business with our secret.
func TestAnotherOriginsChallengeIsNotAnswered(t *testing.T) {
	g := newRegistry(t)
	var elsewhere string
	elsewhere, asked := storage(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+elsewhere+`/token"`)
		w.WriteHeader(401)
	})
	g.serve("/v2/a/blobs/x", redirect(elsewhere+"/a"))
	u, _ := upstream(t, nil, nil)
	for range 2 {
		wantStatus(t, u, g.url+"/v2/a/blobs/x", 401)
	}
	if want := "GET /a  "; !slices.Equal(*asked, []string{want, want}) {
		t.Fatalf("%q", *asked)
	}
	if _, mints := g.counts(); mints != 1 {
		t.Fatal("the registry's token was thrown away")
	}
}

func TestAnUpstreamWithoutHeadersIsGivenUp(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer s.Close()
	u, _ := upstream(t, nil, func(c *Config) {
		c.Limits, c.Budget = stream.Limits{Head: 50 * time.Millisecond}, 50*time.Millisecond
	})
	var head *stream.HeadError
	if _, err := send(t, u, s.URL+"/v2/a/blobs/x"); !errors.As(err, &head) {
		t.Fatal(err)
	}
}

// The other half of "failed before anything was sent": this one is not retried.
func TestABodyThatBreaksOffIsTheCallers(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(r *http.Request)
		want func(error) bool
	}{
		"reset": {func(*http.Request) { panic(http.ErrAbortHandler) },
			func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) }},
		"silent": {func(r *http.Request) { <-r.Context().Done() },
			func(err error) bool { var idle *stream.IdleError; return errors.As(err, &idle) }},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRegistry(t)
			g.serve("/v2/a/blobs/x", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "10")
				_, _ = io.WriteString(w, "123456789")
				_ = http.NewResponseController(w).Flush()
				c.end(r)
			})
			clock := newTicking()
			u, _ := upstream(t, clock, func(c *Config) {
				if name == "silent" {
					c.Limits = stream.Limits{Head: patience, Idle: 200 * time.Millisecond}
				}
			})
			body, err := io.ReadAll(wantStatus(t, u, g.url+"/v2/a/blobs/x", 200).Body)
			if string(body) != "123456789" || !c.want(err) {
				t.Fatalf("%q %v", body, err)
			}
			if requests, _ := g.counts(); requests != 1 || len(clock.slept) != 0 {
				t.Fatal(requests, clock.slept)
			}
		})
	}
}

func TestTheDaemonsOwnLimits(t *testing.T) {
	c := NewRegistryUpstream(Config{}).c
	if c.Limits != (stream.Limits{Head: time.Minute, Idle: time.Minute}) || c.Budget != 30*time.Second || c.MintLimit != 30*time.Second {
		t.Fatal(c.Limits, c.Budget, c.MintLimit)
	}
}

func TestARefusedTokenIsForgottenButNotItsReplacement(t *testing.T) {
	g := newRegistry(t)
	g.serveBytes("/v2/a/blobs/x", nil)
	u, _ := upstream(t, nil, nil)
	wantStatus(t, u, g.url+"/v2/a/blobs/x", 200)
	held := u.held(g.url)
	u.drop(g.url, "an older one")
	if held == "" || u.held(g.url) != held {
		t.Fatal("the replacement was dropped")
	}
	g.set(func() { g.fail, g.mints = []int{401}, []int{500} })
	if _, err := send(t, u, g.url+"/v2/a/blobs/x"); err == nil {
		t.Fatal("answered")
	}
	if u.held(g.url) != "" {
		t.Fatal("the refused token is still held")
	}
}

func TestAnAnswerThatIsNotTheCallersIsClosed(t *testing.T) {
	var running sync.WaitGroup
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running.Add(1)
		defer running.Done()
		w.WriteHeader(503)
		_, _ = io.WriteString(w, "a body without an end")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer s.Close()
	u, _ := upstream(t, newTicking(), func(c *Config) { c.Budget = 2 * time.Second })
	resp, err := u.Send(t.Context(), "GET", s.URL+"/v2/a/blobs/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	ended := make(chan struct{})
	go func() { running.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(patience):
		s.CloseClientConnections()
		t.Fatal("an answer was left open")
	}
}

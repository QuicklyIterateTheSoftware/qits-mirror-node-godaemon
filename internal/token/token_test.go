package token

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const patience = 20 * time.Second

// door is a token endpoint that answers status and body, with %d in the body
// replaced by the number of the call.
type door struct {
	calls  atomic.Int32
	mu     sync.Mutex
	status int
	body   string
	form   string
	header http.Header
	hold   chan struct{} // when set, a call is answered only once it is closed
	held   chan struct{} // gets one value per call that waits
}

func (d *door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := d.calls.Add(1)
	form, _ := io.ReadAll(r.Body)
	d.mu.Lock()
	d.form, d.header = string(form), r.Header.Clone()
	status, body := d.status, d.body
	d.mu.Unlock()
	if d.hold != nil {
		d.held <- struct{}{}
		<-d.hold
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, strings.ReplaceAll(body, "%d", fmt.Sprint(n)))
}

func (d *door) answers(status int, body string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status, d.body = status, body
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func source(t *testing.T, d *door) (*Source, *clock) {
	t.Helper()
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)
	client := stream.NewClient(stream.ConnectLimit)
	t.Cleanup(client.CloseIdleConnections)
	c := &clock{now: time.Unix(1000, 0)}
	return New(Config{Client: client, URL: server.URL + "/idp/token", ClientID: "id", ClientSecret: "s3cret",
		Audience: "aud", Now: c.Now}), c
}

func ask(t *testing.T, s *Source, want string) {
	t.Helper()
	if got, err := s.Token(t.Context()); err != nil || got != want {
		t.Fatalf("%q %v, expected %q", got, err, want)
	}
}

func TestTheClientsPairAndTheAudienceAreInTheFormAndNeverInAHeader(t *testing.T) {
	d := &door{status: 200, body: `{"access_token":"t%d","expires_in":300}`}
	s, _ := source(t, d)
	ask(t, s, "t1")
	if d.form != "grant_type=client_credentials&client_id=id&client_secret=s3cret&audience=aud" {
		t.Error(d.form)
	}
	if d.header.Get("Authorization") != "" || d.header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Error(d.header)
	}
}

func TestAPairOutsideTheUnreservedSetIsFormEncodedAndABlankAudienceIsNotSent(t *testing.T) {
	d := &door{status: 200, body: `{"access_token":"t"}`}
	s, _ := source(t, d)
	s.c.ClientID, s.c.ClientSecret, s.c.Audience = "a b&c", "x=y+z%", " "
	ask(t, s, "t")
	v, err := url.ParseQuery(d.form)
	if err != nil || v.Get("client_id") != "a b&c" || v.Get("client_secret") != "x=y+z%" || v.Has("audience") {
		t.Fatal(d.form)
	}
}

func TestATokenIsKeptUntilItsMarginBeforeExpiry(t *testing.T) {
	for _, c := range []struct {
		name, expires string
		kept          time.Duration
	}{
		{"60 s before", `,"expires_in":3600`, 3540 * time.Second},
		{"a fifth when that is less", `,"expires_in":50`, 40 * time.Second},
		{"300 s when it does not say", ``, 240 * time.Second},
		{"300 s when it says null", `,"expires_in":null`, 240 * time.Second},
		{"a year at most", `,"expires_in":1e300`, 365*24*time.Hour - time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, clock := source(t, &door{status: 200, body: `{"access_token":"t%d"` + c.expires + `}`})
			ask(t, s, "t1")
			clock.pass(c.kept - time.Second)
			ask(t, s, "t1")
			clock.pass(time.Second)
			ask(t, s, "t2")
		})
	}
}

func TestATokenWithoutALifeIsAnsweredOnceAndNotKept(t *testing.T) {
	for _, expires := range []string{"0", "-5"} {
		s, _ := source(t, &door{status: 200, body: `{"access_token":"t%d","expires_in":` + expires + `}`})
		ask(t, s, "t1")
		ask(t, s, "t2")
	}
}

// The lifetime runs from the request, not from its answer.
func TestTheTimeTheRequestTookCountsAgainstTheToken(t *testing.T) {
	d := &door{status: 200, body: `{"access_token":"t%d","expires_in":300}`, hold: make(chan struct{}), held: make(chan struct{}, 9)}
	s, clock := source(t, d)
	got := make(chan string, 1)
	go func() {
		token, _ := s.Token(context.Background())
		got <- token
	}()
	<-d.held
	clock.pass(20 * time.Second)
	close(d.hold)
	if first := <-got; first != "t1" {
		t.Fatal(first)
	}
	clock.pass(219 * time.Second)
	ask(t, s, "t1")
	clock.pass(time.Second)
	ask(t, s, "t2")
}

func TestTheDefaultClockCountsATimeAsleep(t *testing.T) {
	if now := New(Config{}).c.Now().String(); strings.Contains(now, "m=") {
		t.Fatal("the clock stops while the machine sleeps: " + now)
	}
}

func TestManyCallersShareOneRequest(t *testing.T) {
	d := &door{status: 200, body: `{"access_token":"t%d"}`, hold: make(chan struct{}), held: make(chan struct{}, 99)}
	s, _ := source(t, d)
	got := make(chan string, 50)
	for range cap(got) {
		go func() {
			token, err := s.Token(context.Background())
			got <- fmt.Sprint(token, err)
		}()
	}
	<-d.held
	time.Sleep(50 * time.Millisecond)
	close(d.hold)
	for range cap(got) {
		if token := <-got; token != "t1<nil>" {
			t.Fatal(token)
		}
	}
	if n := d.calls.Load(); n != 1 {
		t.Fatal(n)
	}
}

func TestACallerThatGivesUpDoesNotCancelTheRequestForTheOthers(t *testing.T) {
	d := &door{status: 200, body: `{"access_token":"t%d"}`, hold: make(chan struct{}), held: make(chan struct{}, 9)}
	s, _ := source(t, d)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := s.Token(ctx) // the one that starts the request
		first <- err
	}()
	<-d.held
	second := make(chan string, 1)
	go func() {
		token, _ := s.Token(context.Background())
		second <- token
	}()
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatal("the caller waits for the request it gave up on")
	}
	close(d.hold)
	if token := <-second; token != "t1" {
		t.Fatal(token)
	}
	ask(t, s, "t1")
}

func TestACallerThatHasEndedAsksForNothing(t *testing.T) {
	d := &door{status: 200, body: `{"access_token":"t%d"}`}
	s, _ := source(t, d)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if n := d.calls.Load(); n != 0 {
		t.Fatal(n)
	}
}

func TestADroppedTokenIsReplacedAndItsReplacementSurvivesALateDrop(t *testing.T) {
	s, _ := source(t, &door{status: 200, body: `{"access_token":"t%d"}`})
	ask(t, s, "t1")
	s.Drop("t1")
	ask(t, s, "t2")
	s.Drop("t1") // another request got its 401 only now
	ask(t, s, "t2")
}

func TestAFailureNamesStatusAndClientAndIsNotKept(t *testing.T) {
	d := &door{}
	s, _ := source(t, d)
	for _, c := range []struct {
		status     int
		body, want string
	}{
		{401, `{"error":"invalid_client","echo":"leaked"}`, "the token endpoint answered 401 for id"},
		{302, `leaked`, "the token endpoint answered 302 for id"},
		{201, `{"access_token":"leaked"}`, "the token endpoint answered 201 for id"},
		{200, `<leaked>`, "the token endpoint answered something that is not JSON"},
		{200, `{"access_token":"a","expires_in":"leaked"}`, "the token endpoint answered something that is not JSON"},
		{200, `{"access_token":" ","x":"leaked"}`, "the token endpoint answered without an access_token"},
	} {
		d.answers(c.status, c.body)
		if token, err := s.Token(t.Context()); err == nil || err.Error() != c.want || token != "" {
			t.Errorf("%d %s: %q %v", c.status, c.body, token, err)
		}
	}
	d.answers(200, `{"access_token":"good"}`)
	ask(t, s, "good")
}

func TestAnEndpointThatIsNotThereIsAnErrorWithoutTheSecret(t *testing.T) {
	d := &door{status: 200}
	s, _ := source(t, d)
	s.c.URL = "http://127.0.0.1:1/idp/token"
	_, err := s.Token(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "the token endpoint did not answer: ") || strings.Contains(err.Error(), "s3cret") {
		t.Fatal(err)
	}
}

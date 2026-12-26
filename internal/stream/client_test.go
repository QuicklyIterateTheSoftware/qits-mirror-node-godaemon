package stream

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestOurRequestsAskForNoCompressionAndTheBodyArrivesAsSent(t *testing.T) {
	asked := make(chan http.Header, 1)
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		asked <- r.Header.Clone()
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, "not unpacked")
	})
	resp := get(t, newClient(t), url, Limits{})
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "not unpacked" || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("%q %v %v", body, resp.Header, err)
	}
	if h := <-asked; h.Values("Accept-Encoding") != nil {
		t.Fatal(h)
	}
}

func TestARedirectIsAnsweredAndNotFollowed(t *testing.T) {
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Error("followed to " + r.URL.Path)
		}
		http.Redirect(w, r, "/elsewhere?signature=x", http.StatusTemporaryRedirect)
	})
	resp := get(t, newClient(t), url, Limits{})
	if resp.StatusCode != 307 || resp.Header.Get("Location") != "/elsewhere?signature=x" {
		t.Fatal(resp.StatusCode, resp.Header)
	}
}

func TestARedirectToWhatIsNoURLIsAnAnswerToo(t *testing.T) {
	url := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://storage/%zz?signature=x")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	resp := get(t, newClient(t), url, Limits{})
	if resp.StatusCode != 307 || resp.Header.Get("Location") != "http://storage/%zz?signature=x" {
		t.Fatal(resp.StatusCode, resp.Header)
	}
}

func TestNoProxyIsUsed(t *testing.T) {
	if NewClient(ConnectLimit).Transport.(*http.Transport).Proxy != nil {
		t.Fatal("the client would read the proxy variables")
	}
}

func secure(t *testing.T, h http.HandlerFunc) (string, *http.Client) {
	t.Helper()
	s := httptest.NewUnstartedServer(h)
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	client := newClient(t)
	client.Transport.(*http.Transport).TLSClientConfig =
		&tls.Config{RootCAs: s.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	return s.URL, client
}

func TestAnHTTP2UpstreamIsAskedOverHTTP11(t *testing.T) {
	url, client := secure(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) })
	resp := get(t, client, url, Limits{Idle: patience})
	body, _ := io.ReadAll(resp.Body)
	if resp.ProtoMajor != 1 || string(body) != "HTTP/1.1" {
		t.Fatal(resp.Proto, string(body))
	}
}

// Every request opens a connection of its own: the handler answers only once all
// have arrived, which one shared connection would not allow to happen.
func TestParallelRequestsUseParallelConnections(t *testing.T) {
	const parallel = 8
	var arrived sync.WaitGroup
	arrived.Add(parallel)
	all := make(chan struct{})
	go func() { arrived.Wait(); close(all) }()
	url, client := secure(t, func(w http.ResponseWriter, r *http.Request) {
		arrived.Done()
		select {
		case <-all:
			_, _ = io.WriteString(w, "ok")
		case <-time.After(patience):
			http.Error(w, "the others did not arrive", http.StatusGatewayTimeout)
		}
	})
	failed := make(chan string, parallel)
	var done sync.WaitGroup
	for range parallel {
		done.Add(1)
		go func() {
			defer done.Done()
			resp, err := Do(client, request(t, t.Context(), url), Limits{Head: 2 * patience, Idle: patience})
			if err != nil {
				failed <- err.Error()
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if body, _ := io.ReadAll(resp.Body); string(body) != "ok" {
				failed <- resp.Status
			}
		}()
	}
	done.Wait()
	close(failed)
	for f := range failed {
		t.Error(f)
	}
}

// A listener whose queue is full does not refuse, it stays silent.
func TestAConnectionThatIsNeverAcceptedEndsAtTheConnectLimit(t *testing.T) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := errors.Join(syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}), syscall.Listen(fd, 0)); err != nil {
		t.Fatal(err)
	}
	name, _ := syscall.Getsockname(fd)
	address := (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: name.(*syscall.SockaddrInet4).Port}).String()
	full := false
	for range 8 {
		c, err := net.DialTimeout("tcp", address, 300*time.Millisecond)
		if err != nil {
			full = true
			break
		}
		defer func() { _ = c.Close() }()
	}
	if !full {
		t.Skip("this kernel accepts beyond the queue")
	}
	client := NewClient(200 * time.Millisecond)
	started := time.Now()
	_, err = Do(client, request(t, t.Context(), "http://"+address+"/"), Limits{})
	if took := time.Since(started); err == nil || took > patience/2 {
		t.Fatal(err, took)
	}
}

func silentListener(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l.Addr().String()
}

func TestAHandshakeThatIsNeverAnsweredEndsAtTheConnectLimit(t *testing.T) {
	client := NewClient(200 * time.Millisecond)
	started := time.Now()
	_, err := Do(client, request(t, t.Context(), "https://"+silentListener(t)+"/"), Limits{})
	if took := time.Since(started); err == nil || took > patience/2 {
		t.Fatal(err, took)
	}
}

func TestAnUpstreamThatDoesNotAnswerEndsAtTheHeadLimit(t *testing.T) {
	_, err := Do(newClient(t), request(t, t.Context(), "http://"+silentListener(t)+"/"), Limits{Head: 150 * time.Millisecond})
	var head *HeadError
	if !errors.As(err, &head) || err.Error() != "the upstream did not answer within 0.15 s" {
		t.Fatal(err)
	}
}

func TestTheHeadLimitDoesNotBoundTheBody(t *testing.T) {
	const head = time.Second
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		flush(w)
		time.Sleep(head + 300*time.Millisecond)
		_, _ = io.WriteString(w, "late")
	})
	body, err := io.ReadAll(get(t, newClient(t), url, Limits{Head: head}).Body)
	if err != nil || string(body) != "late" {
		t.Fatalf("%q %v", body, err)
	}
}

func TestAnErrorNamesNoURL(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	address := l.Addr().String()
	_ = l.Close()
	_, err := Do(newClient(t), request(t, t.Context(), "http://"+address+"/x?X-Amz-Signature=abc"), Limits{Head: patience})
	if err == nil || strings.Contains(err.Error(), "Signature") || !strings.Contains(err.Error(), "refused") {
		t.Fatal(err)
	}
}

func TestACallersOwnEndIsNoLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := Do(newClient(t), request(t, ctx, "http://"+silentListener(t)+"/"), Limits{Head: patience})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func stopsAfterTheFirstBytes(ended chan<- struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first")
		flush(w)
		<-r.Context().Done()
		close(ended)
	}
}

func idles(t *testing.T, url string, client *http.Client, ended <-chan struct{}) {
	t.Helper()
	resp := get(t, client, url, Limits{Idle: 300 * time.Millisecond})
	body, err := io.ReadAll(resp.Body)
	var idle *IdleError
	if string(body) != "first" || !errors.As(err, &idle) || err.Error() != "the upstream sent nothing for 0.3 s" {
		t.Fatalf("%q %v", body, err)
	}
	if _, err := resp.Body.Read(make([]byte, 1)); !errors.As(err, &idle) {
		t.Fatal("a second read: ", err)
	}
	within(t, ended, "the upstream to see the request end")
}

func TestAnUpstreamThatStopsSendingEndsAtTheIdleLimit(t *testing.T) {
	ended := make(chan struct{})
	idles(t, upstream(t, stopsAfterTheFirstBytes(ended)), newClient(t), ended)
}

func TestATLSUpstreamThatStopsSendingEndsAtTheIdleLimit(t *testing.T) {
	ended := make(chan struct{})
	url, client := secure(t, stopsAfterTheFirstBytes(ended))
	idles(t, url, client, ended)
}

func TestASlowButSteadyUpstreamIsNotCut(t *testing.T) {
	t.Parallel()
	const idle = time.Second
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		for range 15 {
			_, _ = io.WriteString(w, "x")
			flush(w)
			time.Sleep(idle / 10)
		}
	})
	started := time.Now()
	body, err := io.ReadAll(get(t, newClient(t), url, Limits{Idle: idle}).Body)
	if err != nil || len(body) != 15 || time.Since(started) < idle {
		t.Fatal(len(body), err, time.Since(started))
	}
}

func TestTimeBetweenTwoReadsIsNotTheUpstreamsIdleness(t *testing.T) {
	const idle = 200 * time.Millisecond
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 8))
	})
	resp := get(t, newClient(t), url, Limits{Idle: idle})
	var got int
	for {
		n, err := resp.Body.Read(make([]byte, 3))
		got += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(got, err)
		}
		time.Sleep(2 * idle)
	}
	if got != 8 {
		t.Fatal(got)
	}
}

func TestClosingTheBodyEndsAReadInAnotherGoroutine(t *testing.T) {
	ended := make(chan struct{})
	resp := get(t, newClient(t), upstream(t, stopsAfterTheFirstBytes(ended)), Limits{Idle: patience})
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(resp.Body)
		read <- err
	}()
	time.Sleep(50 * time.Millisecond)
	_ = resp.Body.Close()
	if err := within(t, read, "the read to end"); err == nil {
		t.Fatal("an ended body looked whole")
	}
	within(t, ended, "the upstream to see the request end")
}

func TestAConnectionIsKeptAfterAWholeBody(t *testing.T) {
	from := make(chan string, 2)
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) { from <- r.RemoteAddr })
	client := newClient(t)
	for range 2 {
		resp := get(t, client, url, Limits{Head: patience, Idle: patience})
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if first, second := <-from, <-from; first != second {
		t.Fatal(first, second)
	}
}

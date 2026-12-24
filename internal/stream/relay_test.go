package stream

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// relay is the forwarding handler of the package comment.
func relay(t *testing.T, url string, l Limits, ended chan<- error) http.HandlerFunc {
	client := newClient(t)
	return func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, url, nil)
		resp, err := Do(client, req, l)
		if err != nil {
			ended <- err
			Fail(w, r, http.StatusBadGateway, "the upstream could not be reached: "+err.Error()+"\n")
			return
		}
		defer func() { _ = resp.Body.Close() }()
		Keep(w.Header(), resp.Header, "Content-Type", "Content-Length", "ETag")
		w.WriteHeader(resp.StatusCode)
		_, err = Copy(w, resp.Body)
		ended <- err
		if err != nil {
			Fail(w, r, http.StatusBadGateway, "the upstream failed: "+err.Error()+"\n")
		}
	}
}

func TestChunksReachTheClientAsTheyArrive(t *testing.T) {
	next := make(chan struct{})
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		for _, word := range []string{"one", "two"} {
			_, _ = io.WriteString(w, word)
			flush(w)
			<-next
		}
	})
	ended := make(chan error, 1)
	_, reader := raw(t, serve(t, 0, relay(t, url, Limits{Idle: patience}, ended)), get11)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"one", "two"} {
		got := make([]byte, 3)
		if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != word {
			t.Fatalf("%q %v", got, err)
		}
		next <- struct{}{}
	}
	if rest, err := io.ReadAll(resp.Body); err != nil || len(rest) != 0 {
		t.Fatal(rest, err)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestAnUpstreamThatBreaksInTheMiddleBreaksTheClientsAnswer(t *testing.T) {
	for _, length := range []string{"1000", ""} {
		for _, sent := range []string{"ten bytes.", ""} {
			t.Run("length "+length+", sent "+sent, func(t *testing.T) {
				url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("ETag", `"abc"`)
					if length != "" {
						w.Header().Set("Content-Length", length)
					}
					_, _ = io.WriteString(w, sent)
					flush(w)
					panic(http.ErrAbortHandler)
				})
				ended := make(chan error, 1)
				_, reader := raw(t, serve(t, 0, relay(t, url, Limits{Idle: patience}, ended)), get11)
				resp, err := http.ReadResponse(reader, nil)
				var body []byte
				if err == nil {
					body, err = io.ReadAll(resp.Body)
				}
				var read *ReadError
				if cause := <-ended; !errors.As(cause, &read) {
					t.Fatal(cause)
				}
				if sent != "" {
					if err == nil {
						t.Fatalf("the client saw a whole answer: %q", body)
					}
				} else if err != nil || resp.StatusCode != 502 || resp.Header.Get("ETag") != "" {
					// Before the first byte the client can still be told.
					t.Fatalf("%v %q %v", resp, body, err)
				}
			})
		}
	}
}

func TestAnUpstreamThatStopsSendingBreaksTheClientsAnswer(t *testing.T) {
	upstreamEnded := make(chan struct{})
	url := upstream(t, stopsAfterTheFirstBytes(upstreamEnded))
	ended := make(chan error, 1)
	_, reader := raw(t, serve(t, 0, relay(t, url, Limits{Idle: 200 * time.Millisecond}, ended)), get11)
	if body, err := readAnswer(reader); err == nil {
		t.Fatalf("the client saw a whole answer: %q", body)
	}
	var idle *IdleError
	if err := <-ended; !errors.As(err, &idle) {
		t.Fatal(err)
	}
	within(t, upstreamEnded, "the upstream to see the request end")
}

// The client pauses for longer than the upstream may: only the upstream's own
// silence counts against it.
func TestAClientThatPausesDoesNotMakeTheUpstreamIdle(t *testing.T) {
	t.Parallel()
	const idle = 300 * time.Millisecond
	const size = 512 * 1024
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, io.LimitReader(zeros{}, size))
	})
	ended := make(chan error, 1)
	_, reader := raw(t, serve(t, patience, relay(t, url, Limits{Idle: idle}, ended)), get11)
	time.Sleep(3 * idle)
	body, err := readAnswer(reader)
	if err != nil || len(body) != size {
		t.Fatal(len(body), err)
	}
}

func TestAClientThatLeavesEndsTheUpstreamsRequest(t *testing.T) {
	upstreamEnded := make(chan struct{})
	url := upstream(t, stopsAfterTheFirstBytes(upstreamEnded))
	ended := make(chan error, 1)
	c, reader := raw(t, serve(t, 0, relay(t, url, Limits{Idle: patience}, ended)), get11)
	if _, err := http.ReadResponse(reader, nil); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	within(t, upstreamEnded, "the upstream to see the request end")
	if err := within(t, ended, "the handler to end"); err == nil {
		t.Fatal("no error for a client that left")
	}
}

type short struct{}

func (short) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestCopyTellsTheTwoSidesApart(t *testing.T) {
	var read *ReadError
	var write *WriteError
	if n, err := Copy(io.Discard, io.MultiReader(strings.NewReader("abc"), failing{})); n != 3 || !errors.As(err, &read) || err.Error() != "broken" {
		t.Error(n, err)
	}
	if n, err := Copy(short{}, strings.NewReader("abc")); n != 2 || !errors.As(err, &write) || !errors.Is(err, io.ErrShortWrite) {
		t.Error(n, err)
	}
	var out strings.Builder
	if n, err := Copy(&out, io.LimitReader(zeros{}, 3*ChunkSize+1)); n != 3*ChunkSize+1 || err != nil || int64(out.Len()) != n {
		t.Error(n, err)
	}
}

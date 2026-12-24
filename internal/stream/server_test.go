package stream

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
)

const get11 = "GET / HTTP/1.1\r\nHost: x\r\n\r\n"

func TestAClientThatStopsReadingIsCutAtTheWriteLimit(t *testing.T) {
	ended := make(chan error, 1)
	address := serve(t, 300*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		_, err := Copy(w, zeros{})
		ended <- err
		Fail(w, r, 502, "unused")
	})
	_, reader := raw(t, address, get11)
	err := within(t, ended, "the handler to end")
	var write *WriteError
	var stalled *StalledError
	if !errors.As(err, &write) || !errors.As(err, &stalled) || err.Error() != "the client read nothing for 0.3 s" {
		t.Fatal(err)
	}
	if _, err := readAnswer(reader); err == nil {
		t.Fatal("the cut answer looked whole")
	}
}

func TestTheStallIsToldInMinutes(t *testing.T) {
	if s := (&StalledError{WriteLimit}).Error(); s != "the client read nothing for 10 minutes" {
		t.Fatal(s)
	}
}

func readAnswer(reader *bufio.Reader) (string, error) {
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestASlowButSteadyClientIsNotCut(t *testing.T) {
	t.Parallel()
	const limit = 2 * time.Second
	const size = 512 * 1024
	ended := make(chan error, 1)
	address := serve(t, limit, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		_, err := Copy(w, io.LimitReader(zeros{}, size))
		ended <- err
	})
	_, reader := raw(t, address, get11)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	total := 0
	for buffer := make([]byte, 16*1024); ; {
		n, err := io.ReadFull(resp.Body, buffer)
		total += n
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			t.Fatal(total, err)
		}
		time.Sleep(limit / 20)
	}
	if err := within(t, ended, "the handler to end"); err != nil || total != size || time.Since(started) < limit*3/2 {
		t.Fatal(total, err, time.Since(started))
	}
}

func TestOneLongWriteToASlowClientIsNotCutEither(t *testing.T) {
	t.Parallel()
	const limit = 2 * time.Second
	const size = 512 * 1024
	address := serve(t, limit, func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write(make([]byte, size)); err != nil {
			t.Error(err)
		}
	})
	_, reader := raw(t, address, get11)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for buffer := make([]byte, 16*1024); ; time.Sleep(limit / 20) {
		n, err := io.ReadFull(resp.Body, buffer)
		if total += n; err != nil {
			break
		}
	}
	if total != size {
		t.Fatal(total)
	}
}

func TestAWaitBeforeTheFirstByteIsNotTheClients(t *testing.T) {
	const limit = 200 * time.Millisecond
	address := serve(t, limit, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * limit)
		Plain(w, r, 200, "waited\n")
	})
	_, reader := raw(t, address, get11)
	if body, err := readAnswer(reader); err != nil || body != "waited\n" {
		t.Fatalf("%q %v", body, err)
	}
}

func TestAConnectionLeftIdleForLongerThanTheWriteLimitIsStillGood(t *testing.T) {
	const limit = 200 * time.Millisecond
	address := serve(t, limit, func(w http.ResponseWriter, r *http.Request) {
		_, _ = Copy(w, strings.NewReader("ok"))
	})
	c, reader := raw(t, address, get11)
	for i := range 2 {
		if body, err := readAnswer(reader); err != nil || body != "ok" {
			t.Fatalf("answer %d: %q %v", i, body, err)
		}
		time.Sleep(3 * limit)
		_, _ = io.WriteString(c, get11)
	}
}

// Every way to end an answer early, for every way a client learns its length.
// HTTP/1.0 without a length is the hard one: there the connection's end is the
// body's end.
func TestAnAnswerThatEndsEarlyNeverLooksWhole(t *testing.T) {
	endings := map[string]func(http.ResponseWriter, *http.Request){
		"abort":   func(http.ResponseWriter, *http.Request) { Abort() },
		"fail":    func(w http.ResponseWriter, r *http.Request) { Fail(w, r, 502, "too late") },
		"a panic": func(http.ResponseWriter, *http.Request) { panic("a bug") },
	}
	protocols := map[string]struct{ request, length string }{
		"chunked":  {get11, ""},
		"length":   {get11, "1000"},
		"HTTP/1.0": {"GET / HTTP/1.0\r\n\r\n", ""},
	}
	for ending, end := range endings {
		for protocol, p := range protocols {
			t.Run(ending+", "+protocol, func(t *testing.T) {
				address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
					if p.length != "" {
						w.Header().Set("Content-Length", p.length)
					}
					_, _ = WriteChunk(w, []byte("part of it"))
					end(w, r)
				})
				_, reader := raw(t, address, p.request)
				if body, err := readAnswer(reader); err == nil {
					t.Fatalf("the client saw a whole answer: %q", body)
				}
			})
		}
	}
}

func TestAHandlerThatIgnoresAFailedWriteStillCutsAnHTTP10Client(t *testing.T) {
	ended := make(chan struct{})
	address := serve(t, 200*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		_, _ = Copy(w, zeros{})
		close(ended)
	})
	_, reader := raw(t, address, "GET / HTTP/1.0\r\n\r\n")
	within(t, ended, "the handler to end")
	if body, err := readAnswer(reader); err == nil {
		t.Fatalf("the client saw a whole answer of %d bytes", len(body))
	}
}

func TestAStoppingServerBreaksAnAnswerInTheMiddle(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	server := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = WriteChunk(w, []byte("part of it"))
		close(entered)
		<-release
	}), ServerOptions{Log: logging.Discard()})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(l) }()
	defer close(release)
	_, reader := raw(t, l.Addr().String(), "GET / HTTP/1.0\r\n\r\n")
	within(t, entered, "the handler to begin")
	_ = server.Close()
	if body, err := readAnswer(reader); err == nil {
		t.Fatalf("the client saw a whole answer: %q", body)
	}
}

func TestAnAbortBeforeAnythingWasSentAnswersNothing(t *testing.T) {
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		Abort()
	})
	_, reader := raw(t, address, get11)
	if n, err := reader.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatal(n, err)
	}
}

func TestWhileNothingWasSentAFailureIsStillAnAnswer(t *testing.T) {
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(200)
		_, err := Copy(w, io.MultiReader(failing{}))
		Fail(w, r, 502, "the upstream failed: "+err.Error()+"\n")
	})
	_, reader := raw(t, address, get11)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 502 || string(body) != "the upstream failed: broken\n" || resp.Header.Get("ETag") != "" {
		t.Fatalf("%d %q %v", resp.StatusCode, body, resp.Header)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("broken") }

func TestRewindIsRefusedOnceAByteWasSent(t *testing.T) {
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		if !Rewind(w) {
			t.Error("refused before anything was sent")
		}
		_, _ = io.WriteString(w, "x")
		if Rewind(w) {
			t.Error("not refused after a byte")
		}
	})
	_, reader := raw(t, address, get11)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
}

func TestAContentTypeIsNeverGuessed(t *testing.T) {
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			w.Header().Set("Content-Type", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, "<html>")
	})
	for query, want := range map[string]string{"": "", "?a/b": "a/b"} {
		resp := get(t, newClient(t), "http://"+address+"/"+query, Limits{})
		if values := resp.Header.Values("Content-Type"); strings.Join(values, "|") != want || (want == "") != (values == nil) {
			t.Errorf("%q: %q", query, values)
		}
	}
}

func TestAStatusWithoutABodyIsWhole(t *testing.T) {
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"abc"`)
		w.WriteHeader(304)
		_, _ = Copy(w, strings.NewReader("ignored"))
	})
	c, reader := raw(t, address, get11)
	for range 2 { // the second needs the connection of the first
		resp, err := http.ReadResponse(reader, nil)
		if err != nil || resp.StatusCode != 304 || resp.Header.Get("ETag") != `"abc"` {
			t.Fatal(resp, err)
		}
		_, _ = io.WriteString(c, get11)
	}
}

func TestPlainAnswersHeadWithoutABody(t *testing.T) {
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) { Plain(w, r, 503, "not ready\n") })
	_, reader := raw(t, address, "HEAD / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	answer, err := io.ReadAll(reader)
	if err != nil || !bytes.HasPrefix(answer, []byte("HTTP/1.1 503 ")) || !bytes.HasSuffix(answer, []byte("\r\n\r\n")) ||
		!bytes.Contains(answer, []byte("Content-Type: text/plain; charset=utf-8\r\n")) {
		t.Fatalf("%q %v", answer, err)
	}
}

func TestTheRequestIsReadWhileTheAnswerIsWritten(t *testing.T) {
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Error(err)
		}
		_, _ = Copy(w, r.Body)
	})
	c, reader := raw(t, address, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	var resp *http.Response
	for i, word := range []string{"one", "two"} {
		_, _ = fmt.Fprintf(c, "%x\r\n%s\r\n", len(word), word)
		if i == 0 {
			var err error
			if resp, err = http.ReadResponse(reader, nil); err != nil {
				t.Fatal(err)
			}
		}
		echo := make([]byte, len(word))
		if _, err := io.ReadFull(resp.Body, echo); err != nil || string(echo) != word {
			t.Fatalf("%q %v", echo, err)
		}
	}
	_, _ = io.WriteString(c, "0\r\n\r\n")
	if rest, err := io.ReadAll(resp.Body); err != nil || len(rest) != 0 {
		t.Fatal(rest, err)
	}
}

func TestTheTargetIsReadAsItWasSent(t *testing.T) {
	seen := make(chan Target, 1)
	address := serve(t, 0, func(w http.ResponseWriter, r *http.Request) { seen <- RawTarget(r) })
	for sent, want := range map[string]Target{
		"/a%2Fb/../c//d":         {"/a%2Fb/../c//d", "", false},
		"//x/@scope%2fname?":     {"//x/@scope%2fname", "", true},
		"/x?a=%20b?c":            {"/x", "a=%20b?c", true},
		"http://host:1/x%2Fy?q=": {"/x%2Fy", "q=", true},
		"http://host":            {"/", "", false},
	} {
		_, reader := raw(t, address, "GET "+sent+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, err := readAnswer(reader); err != nil {
			t.Fatal(sent, err)
		}
		if got := <-seen; got != want {
			t.Errorf("%s: %+v", sent, got)
		}
	}
}

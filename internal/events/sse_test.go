package events

import (
	"bufio"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func parse(lines ...string) []Event {
	var p Parser
	var events []Event
	for _, line := range lines {
		if e, ok := p.Accept(line); ok {
			events = append(events, e)
		}
	}
	return events
}

func wantEvents(t *testing.T, got []Event, want ...Event) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// Java: SseParserTest.anEventIsItsIdAndData
func TestAnEventIsItsIDAndData(t *testing.T) {
	wantEvents(t, parse(": open", "id:e-1", `data:{"name":"SCMPublishCommit"}`, ""),
		Event{"e-1", "", `{"name":"SCMPublishCommit"}`})
}

// Java: SseParserTest.commentsAreNoEvents
func TestCommentsAreNoEvents(t *testing.T) {
	wantEvents(t, parse(":open", "", ":keepalive", "", ":", ""))
}

// Java: SseParserTest.dataLinesJoinWithANewline
func TestDataLinesJoinWithANewline(t *testing.T) {
	wantEvents(t, parse("data: {", `data:   "a": 1`, "data:}", ""), Event{Data: "{\n  \"a\": 1\n}"})
}

// Java: SseParserTest.oneSpaceAfterTheColonIsNotPartOfTheValue
func TestOneSpaceAfterTheColonIsNotPartOfTheValue(t *testing.T) {
	wantEvents(t, parse("data: x", "", "data:  x", "", "data", ""), Event{Data: "x"}, Event{Data: " x"}, Event{})
}

// Java: SseParserTest.theIdCarriesOverAndTheTypeDoesNot
func TestTheIDCarriesOverAndTheTypeDoesNot(t *testing.T) {
	wantEvents(t, parse("id: 1", "event: special", "retry: 5000", "data: a", "", "data: b", ""),
		Event{"1", "special", "a"}, Event{"1", "", "b"})
	// New: a type without data ends with its event, and an id with a NUL is none.
	wantEvents(t, parse("id: 1", "event: special", "", "id: \x00", "data: a", ""), Event{"1", "", "a"})
}

// Java: SseParserTest.anEventWithoutItsEmptyLineIsDropped
func TestAnEventWithoutItsEmptyLineIsDropped(t *testing.T) {
	wantEvents(t, parse("id: 1", "data: cut off"))
}

func TestLinesEndAsJavasDo(t *testing.T) {
	r := lineReader{in: bufio.NewReader(strings.NewReader("a\nb\r\nc\rd\n\ne\r\n\r\n\r\rlast")), left: 100}
	var got []string
	for {
		line, err := r.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, line)
	}
	if want := []string{"a", "b", "c", "d", "", "e", "", "", "", "last"}; !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

// The \n may never come, and the event before it must not wait for it.
func TestALineThatEndsWithACarriageReturnIsAnsweredAtOnce(t *testing.T) {
	in, out := io.Pipe()
	defer func() { _ = out.Close() }()
	r := lineReader{in: bufio.NewReader(in), left: 100}
	go func() { _, _ = io.WriteString(out, "a\r") }()
	line := make(chan string, 1)
	go func() {
		s, _ := r.next()
		line <- s
	}()
	select {
	case s := <-line:
		if s != "a" {
			t.Fatal(s)
		}
	case <-time.After(patience):
		t.Fatal("the line waits for what follows it")
	}
}

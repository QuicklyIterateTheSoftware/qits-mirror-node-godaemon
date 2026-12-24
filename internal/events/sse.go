package events

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// Event is one complete server-sent event. ID is the last one the stream set,
// "" before the first; Type is "" when the event named none.
type Event struct{ ID, Type, Data string }

// Parser reads server-sent events line by line, as the HTML specification does:
// data lines join with a newline, a line that starts with ":" is a comment, an
// empty line ends the event, and one that has no such end is dropped. It reads
// what the platform's other followers read, so that all see the same stream.
type Parser struct {
	data    strings.Builder
	hasData bool
	kind    string
	lastID  string
}

// Accept takes one line without its end, and answers the event that an empty
// line completes.
func (p *Parser) Accept(line string) (Event, bool) {
	if line == "" {
		event, complete := Event{p.lastID, p.kind, p.data.String()}, p.hasData
		p.data.Reset()
		p.hasData, p.kind = false, ""
		if !complete {
			return Event{}, false
		}
		return event, true
	}
	if line[0] == ':' {
		return Event{}, false
	}
	field, value, _ := strings.Cut(line, ":")
	value = strings.TrimPrefix(value, " ")
	switch field {
	case "data":
		if p.hasData {
			p.data.WriteByte('\n')
		}
		p.data.WriteString(value)
		p.hasData = true
	case "id":
		if !strings.Contains(value, "\x00") {
			p.lastID = value
		}
	case "event":
		p.kind = value
	}
	return Event{}, false
}

var errFrameTooLarge = errors.New("a frame is larger than the mirror reads")

// lineReader splits a stream at \n, \r and \r\n. A line that ends with \r is
// answered at once, without waiting for a \n that may never come.
type lineReader struct {
	in *bufio.Reader
	// left is how many bytes may still be read before it is set again.
	left    int
	afterCR bool
}

// next answers the last line of a stream without its end too, and only then the
// io.EOF.
func (r *lineReader) next() (string, error) {
	var line []byte
	for {
		b, err := r.in.ReadByte()
		if err != nil {
			if err == io.EOF && len(line) > 0 {
				return string(line), nil
			}
			return "", err
		}
		if b == '\n' && r.afterCR {
			r.afterCR = false
			continue
		}
		r.afterCR = b == '\r'
		if b == '\n' || b == '\r' {
			return string(line), nil
		}
		if r.left--; r.left < 0 {
			return "", errFrameTooLarge
		}
		line = append(line, b)
	}
}

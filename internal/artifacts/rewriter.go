package artifacts

import (
	"bytes"
	"io"
)

// rewriteTarballs points an npm packument's tarball urls at this mirror: in every
// "tarball": "<origin>/… the origin becomes local. qits-artifacts writes them on
// its own origin, and a client would fetch every tarball past the mirror.
//
// It works on the text and not on parsed JSON, because a packument can have tens
// of megabytes: every other byte stays as it is, and a url that is spelled with
// escapes is not recognised. origin and local have no trailing slash. Without a
// match the answer is body itself.
func rewriteTarballs(body []byte, origin, local string) []byte {
	key, start := []byte(`"tarball"`), []byte(origin+"/")
	var origins []int // where each origin that goes begins
	for at := 0; ; {
		next := bytes.Index(body[at:], key)
		if next < 0 {
			break
		}
		at += next + len(key)
		url, ok := stringAfterColon(body, at)
		if ok && bytes.HasPrefix(body[url:], start) {
			origins = append(origins, url)
			at = url + len(start)
		} else {
			at-- // the closing quote may open the next "tarball"
		}
	}
	if origins == nil {
		return body
	}
	out := make([]byte, 0, len(body)+len(origins)*(len(local)-len(origin)))
	from := 0
	for _, at := range origins {
		out = append(append(out, body[from:at]...), local...)
		from = at + len(origin)
	}
	return append(out, body[from:]...)
}

// stringAfterColon answers where the text of the string value begins that
// follows a key ending at i.
func stringAfterColon(body []byte, i int) (int, bool) {
	for _, want := range []byte(`:"`) {
		for i < len(body) && whitespace(body[i]) {
			i++
		}
		if i == len(body) || body[i] != want {
			return 0, false
		}
		i++
	}
	return i, true
}

// whitespace is Java's \s, which has one more than JSON and than Go's: \v.
func whitespace(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' }

// tarballReader is rewriteTarballs for a body that is not held whole: it answers
// the same bytes and keeps no more than two of its chunks. The one exception is a
// key followed by more than a chunk of white space, which stays as it is.
type tarballReader struct {
	in            io.Reader
	origin, local string

	held []byte // read, and not decided yet
	out  []byte // decided, and not answered yet
	err  error  // what ended in
}

const tarballChunk = 64 << 10

func (r *tarballReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.out) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		chunk := make([]byte, tarballChunk)
		n, err := r.in.Read(chunk)
		r.held, r.err = append(r.held, chunk[:n]...), err
		r.decide()
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

// decide moves from held to out what no later byte can change.
func (r *tarballReader) decide() {
	key, start := []byte(`"tarball"`), []byte(r.origin+"/")
	var out []byte
	from, at := 0, 0 // held[:from] is in out, and no key begins in held[from:at]
	keep := len(r.held)
	for {
		next := bytes.Index(r.held[at:], key)
		if next < 0 {
			if r.err == nil { // a key may have begun
				keep = max(at, len(r.held)-len(key)+1)
			}
			break
		}
		at += next
		url, ok := stringAfterColon(r.held, at+len(key))
		switch {
		case ok && bytes.HasPrefix(r.held[url:], start):
			out = append(append(out, r.held[from:url]...), r.local...)
			from = url + len(r.origin)
			at = url + len(start)
			continue
		case r.err == nil && len(r.held)-at <= tarballChunk && (ok && bytes.HasPrefix(start, r.held[url:]) || !ok && unfinished(r.held[at+len(key):])):
			keep = at
		default:
			at += len(key) - 1 // the closing quote may open the next "tarball"
			continue
		}
		break
	}
	r.out = append(out, r.held[from:keep]...)
	r.held = append([]byte(nil), r.held[keep:]...)
}

// unfinished says whether rest, which follows a key, may still become a colon
// and a string.
func unfinished(rest []byte) bool {
	colon := false
	for _, c := range rest {
		switch {
		case whitespace(c):
		case c == ':' && !colon:
			colon = true
		default:
			return false
		}
	}
	return true
}

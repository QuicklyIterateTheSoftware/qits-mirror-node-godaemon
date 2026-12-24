package artifacts

import "bytes"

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

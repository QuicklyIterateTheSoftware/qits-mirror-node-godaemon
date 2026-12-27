package artifacts

import (
	"io"
	"math/rand/v2"
	"strings"
	"testing"
)

const (
	origin = "https://registry.qits.example.org"
	local  = "http://10.0.0.1:47380/artifacts/registry"
)

// ArtifactPathsTest.aPackumentsTarballUrlsOnAnUpstreamOriginPointAtTheMirror
func TestAPackumentsTarballUrlsOnTheUpstreamsOriginPointAtTheMirror(t *testing.T) {
	body := `{"versions":{"1.0.0":{"dist":{"tarball":"https://registry.qits.example.org/artifacts/npm/npm/@qits/a/-/a-1.0.0.tgz"}},` +
		`"2.0.0":{"dist":{"tarball" : "https://registry.qits.example.org/artifacts/npm/npmjs/a/-/a-2.0.0.tgz","shasum":"ü"}},` +
		`"3.0.0":{"dist":{"tarball":"https://elsewhere.example.org/a-3.0.0.tgz"}}},` +
		`"homepage":"https://registry.qits.example.org/"}`
	want := strings.ReplaceAll(body, origin+"/artifacts/npm", local+"/artifacts/npm")
	if got := string(rewriteTarballs([]byte(body), origin, local)); got != want {
		t.Fatal(got)
	}
}

// Each expected value was confirmed by running the Java class.
func TestOnlyTheOriginOfATarballUrlChanges(t *testing.T) {
	const o, l = "https://r.x", "http://h:1/artifacts/registry"
	for body, want := range map[string]string{
		// Whitespace is Java's \s.
		"\"tarball\" \t\r\n\f\v:\v\"https://r.x/a": "\"tarball\" \t\r\n\f\v:\v\"http://h:1/artifacts/registry/a",
		// Whatever is not matched stays, byte for byte.
		"\xff\"tarball\":\"https://r.x/\xfe\xc3":                   "\xff\"tarball\":\"http://h:1/artifacts/registry/\xfe\xc3",
		`{"b":1.0e2,"a":"\u00fc","tarball":"https://r.x/","b":-0}`: `{"b":1.0e2,"a":"\u00fc","tarball":"http://h:1/artifacts/registry/","b":-0}`,
		// A key that begins with another's closing quote.
		`"tarball"tarball":"https://r.x/a`:               `"tarball"tarball":"http://h:1/artifacts/registry/a`,
		`"tarball":"https://r.x/"tarball":"https://r.x/`: `"tarball":"http://h:1/artifacts/registry/"tarball":"http://h:1/artifacts/registry/`,
	} {
		if got := string(rewriteTarballs([]byte(body), o, l)); got != want {
			t.Errorf("%q became %q", body, got)
		}
	}
	for _, body := range []string{
		"", "null", `"tarball"`, `"tarball":`, `"tarball":"`, `"tarball":"https://r.x`, `"tarball":"https://r.x"`,
		`"tarball":"https://r.xy/a"`, `"tarball":"http://r.x/a"`, `"Tarball":"https://r.x/a"`,
		`"tarball":"https:\/\/r.x\/a"`, `\"tarball\":\"https://r.x/a\"`, `"tarball":["https://r.x/a"]`,
		"\"tarball\"\u00a0:\"https://r.x/a\"", "\"tarball\"\x1c:\"https://r.x/a\"",
	} {
		in := []byte(body)
		if out := rewriteTarballs(in, o, l); string(out) != body || len(in) > 0 && &out[0] != &in[0] {
			t.Errorf("%q became %q, or a copy", body, out)
		}
	}
}

func TestARewrittenBodyIsMadeAtItsFinalSize(t *testing.T) {
	body := []byte(strings.Repeat(`{"tarball":"`+origin+`/a"},`, 1000))
	for _, to := range []string{local, "http://h"} {
		out := rewriteTarballs(body, origin, to)
		if len(out) != len(body)+1000*(len(to)-len(origin)) || cap(out) > len(out)+len(out)/4 {
			t.Error(len(out), cap(out))
		}
	}
}

// cutReader answers in parts of at most size bytes.
type cutReader struct {
	in   io.Reader
	size int
}

func (r cutReader) Read(p []byte) (int, error) {
	return r.in.Read(p[:min(len(p), 1+rand.IntN(r.size))])
}

// Wherever the body is cut, reading it answers what rewriteTarballs does.
func TestABodyIsRewrittenTheSameAsItPasses(t *testing.T) {
	const o, l = "https://r.x", "http://h:1/artifacts/registry"
	parts := []string{`"tarball"`, `:`, `"`, o, "/", " ", "\n", `"tarball":"` + o + `/a"`, `"tarball" : "` + o + `/`, `"tarball":"https://r.xy/`,
		`"tarb`, `all"`, "x", `"tarball":"https://r`, `{"a":"ü"},`, "\xff", l}
	for range 20_000 {
		var body strings.Builder
		for range rand.IntN(12) {
			body.WriteString(parts[rand.IntN(len(parts))])
		}
		want := string(rewriteTarballs([]byte(body.String()), o, l))
		got, err := io.ReadAll(&tarballReader{in: cutReader{strings.NewReader(body.String()), 7}, origin: o, local: l})
		if err != nil || string(got) != want {
			t.Fatalf("%q became %q (%v), want %q", body.String(), got, err, want)
		}
	}
	large := strings.Repeat(`{"tarball":"`+o+`/a","n":"`+strings.Repeat("y", 1000)+`"},`, 5000)
	got, err := io.ReadAll(&tarballReader{in: strings.NewReader(large), origin: o, local: l})
	if err != nil || string(got) != strings.ReplaceAll(large, o, l) {
		t.Fatal(len(got), err)
	}
}

// A body is never held whole, whatever is in it, and its error is passed on.
func TestTheReaderHoldsNoMoreThanTwoChunks(t *testing.T) {
	r := &tarballReader{in: io.MultiReader(strings.NewReader(`"tarball"`+strings.Repeat(" ", 1<<20)), brokenReader{}), origin: origin, local: local}
	total, buffer := 0, make([]byte, 4096)
	for {
		n, err := r.Read(buffer)
		total += n
		if len(r.held) > 2*tarballChunk || len(r.out) > 2*tarballChunk {
			t.Fatal(len(r.held), len(r.out))
		}
		if err != nil {
			if err != io.ErrUnexpectedEOF || total != 1<<20+9 {
				t.Fatal(total, err)
			}
			return
		}
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

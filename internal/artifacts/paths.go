// Package artifacts is the read-through cache in front of qits-artifacts. Java:
// ArtifactsProxy, ArtifactPaths, PackumentRewriter.
//
// # What happens to a request
//
// Proxy.ServeHTTP refuses what is no path of qits-artifacts, answers a Go lookup
// that qits-artifacts could only refuse, and then goes one of two ways:
//
//   - A file that never changes (cacheable) comes from the store. When it is not
//     held, one download fetches it for all who ask meanwhile: it is stored whole
//     first and then sent to each of them, so none ever sees a part of it as the
//     whole. The download belongs to no client and goes on when all have left.
//   - Everything else is forwarded, every time, as it arrives. A JSON body is
//     held instead, to point its tarball urls at this mirror.
//
// A file that the disk does not take or give is forwarded too, as long as nothing
// of it was sent. Only what the upstream does wrong is an error for the client.
//
// # Paths
//
// Every path here is the raw one after /artifacts/registry, never decoded and
// without its query. Ask in this order: refusal (400), foreignGoModule (404),
// javaURI (400), cacheable. Only a path that refusal let through may reach the
// others or the store.
package artifacts

import (
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
)

var (
	// timestamped is what follows <artifact>-<base>- in a timestamped snapshot.
	timestamped = regexp.MustCompile(`^[0-9]{8}\.[0-9]{6}-[0-9]+[.-][^\r\n]+$`)

	// npmScoped is @scope%2fname, how npm and pnpm ask for a packument: the only
	// encoded slash that is let through. Its "%" keeps it out of the cache.
	npmScoped = regexp.MustCompile(`^@[A-Za-z0-9][A-Za-z0-9._~-]*%2[Ff][A-Za-z0-9][A-Za-z0-9._~-]*$`)

	// goVersion is a canonical version as go writes it in a proxy path ("!r" is
	// "R"). go also asks @v/<query>.info for a branch or a commit, and that moves.
	goVersion = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
		`(-[0-9a-z!-]+(\.[0-9a-z!-]+)*)?(\+incompatible)?$`)

	// baselineBlob is a picture baseline, named by the sha256 of its bytes. A web
	// app's release reads thousands of them (qits-5367). It is this one repository
	// only: the other blobs, a CI run's caches and artifacts, may be large and are
	// read once.
	baselineBlob = regexp.MustCompile(`^/artifacts/api/repositories/ci-baselines/blobs/([0-9a-f]{64})$`)
)

// relayed is whether path is PyPI's or Hugging Face's. These are never cached
// and no body of theirs is rewritten: a model repository may hold a file of any
// name on a moving branch, too large to be stored before its first byte is sent.
func relayed(path string) bool {
	return strings.HasPrefix(path, "/artifacts/pypi/") || strings.HasPrefix(path, "/artifacts/huggingface/")
}

// refusal is why path is answered 400, "" when it is not.
func refusal(path string) string {
	if len(path) < 2 || path[0] != '/' {
		return "an artifact path is required"
	}
	if strings.Contains(path, `\`) {
		return "a backslash is not allowed in an artifact path"
	}
	segments := path[1:]
	if relayed(path) {
		segments = strings.TrimSuffix(segments, "/") // as every PyPI index page ends
	}
	for segment := range strings.SplitSeq(segments, "/") {
		if segment == "" {
			return "an empty or absolute path segment is not allowed"
		}
		lower := strings.ToLower(segment)
		if strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
			return "an encoded backslash or NUL is not allowed"
		}
		if strings.Contains(lower, "%2f") && !npmScoped.MatchString(segment) {
			return "an encoded slash is not allowed outside an npm scoped name"
		}
		if dots := strings.ReplaceAll(lower, "%2e", "."); dots == "." || dots == ".." {
			return "'.' and '..' are not allowed in an artifact path"
		}
	}
	return ""
}

// foreignGoModule is the module, unescaped, that a lookup in the hosted Go
// repository (/artifacts/go/go/) names when it is not under prefix, the platform's
// module prefix. qits-artifacts could only answer 404, and go then asks its next
// proxy. "" is every other path: it is handled like any. So is one that go itself
// never writes, and every path when prefix is "".
func foreignGoModule(path, prefix string) string {
	lookup, hosted := strings.CutPrefix(path, "/artifacts/go/go/")
	if prefix == "" || !hosted || strings.Contains(path, "%") {
		return ""
	}
	// <module…>/@latest or <module…>/@v/<file>
	segments := strings.Split(lookup, "/")
	n := len(segments)
	var module []string
	switch {
	case n >= 2 && segments[n-1] == "@latest":
		module = segments[:n-1]
	case n >= 3 && segments[n-2] == "@v" && segments[n-1] != "":
		module = segments[:n-2]
	default:
		return ""
	}
	if module[0] == "sumdb" || slices.ContainsFunc(module, func(s string) bool {
		return s == "" || strings.HasPrefix(s, "@")
	}) {
		return ""
	}
	name, ok := unescapeGo(strings.Join(module, "/"))
	prefix = strings.TrimSuffix(prefix, "/")
	if !ok || name == prefix || strings.HasPrefix(name, prefix+"/") {
		return ""
	}
	return name
}

// unescapeGo undoes go's escaping of module paths: "!x" is "X". It is false for
// what go never writes.
func unescapeGo(escaped string) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		if c >= 'A' && c <= 'Z' {
			return "", false
		}
		if c == '!' {
			i++
			if i == len(escaped) || escaped[i] < 'a' || escaped[i] > 'z' {
				return "", false
			}
			c = escaped[i] - ('a' - 'A')
		}
		out.WriteByte(c)
	}
	return out.String(), true
}

// baselineDigest is the sha256 that the bytes of a picture baseline must have, ""
// for every other path.
func baselineDigest(path string) string {
	if blob := baselineBlob.FindStringSubmatch(path); blob != nil {
		return blob[1]
	}
	return ""
}

// partOf is the half of the store that keeps path. The baselines are in the capped
// one: they grow by hundreds of MB a day, and qits-artifacts neither deletes them
// nor lists them for the inventory sync, which keeps the other half small.
func partOf(path string) artifactstore.Part {
	if baselineDigest(path) != "" {
		return artifactstore.Mirror
	}
	return artifactstore.Registry
}

// cacheable is whether path names a file that never changes once it is
// published. The cache forgets nothing by itself, so a file that moves would be
// served old for ever; whatever is not recognised is therefore asked for every
// time. It goes by the shape of the file, not by the repository; baselineBlob is
// the exception.
func cacheable(path string, hasQuery bool) bool {
	if hasQuery || strings.Contains(path, "%") || relayed(path) || !ascii(path) {
		return false
	}
	if baselineDigest(path) != "" {
		return true
	}
	segments := strings.Split(strings.TrimRight(path[1:], "/"), "/")
	n := len(segments)
	file := segments[n-1]
	// The store's own temporary names start with a dot; a published file's never do.
	if strings.HasPrefix(file, ".") {
		return false
	}
	if slices.Contains(segments, "sumdb") || file == "@latest" {
		return false
	}
	if n >= 2 && segments[n-2] == "@v" {
		dot := strings.LastIndexByte(file, '.')
		if dot < 0 {
			return false
		}
		switch file[dot:] {
		case ".info", ".mod", ".zip":
			return goVersion.MatchString(file[:dot])
		}
		return false
	}
	// npm: <name>/-/<file>.tgz
	if n >= 2 && segments[n-2] == "-" {
		return strings.HasSuffix(file, ".tgz")
	}
	// A Maven file named -SNAPSHOT is whatever was deployed last.
	if strings.HasPrefix(file, "maven-metadata") || strings.Contains(file, "-SNAPSHOT") {
		return false
	}
	// Maven: …/<artifact>/<version>/<artifact>-<version>[-classifier].<ext>[.sha1|.asc…]
	if n < 4 {
		return false
	}
	artifact, version := segments[n-3], segments[n-2]
	if base, snapshot := strings.CutSuffix(version, "-SNAPSHOT"); snapshot {
		rest, ok := strings.CutPrefix(file, artifact+"-"+base+"-")
		return ok && timestamped.MatchString(rest)
	}
	rest, ok := strings.CutPrefix(file, artifact+"-"+version)
	return ok && rest != "" && (rest[0] == '.' || rest[0] == '-')
}

// ascii is false for the raw bytes no client sends unescaped. The name such a
// file has on the disk depends on the locale the Java daemon was built with, so
// it is not stored at all.
func ascii(path string) bool {
	return !strings.ContainsFunc(path, func(c rune) bool { return c >= 0x80 })
}

package artifacts

import (
	"strings"
	"testing"
)

// The tests that name an ArtifactPathsTest method are ports of it. The expected
// values of the others were confirmed by running the Java class.

const (
	demo    = "/artifacts/maven/maven/eu/wohlben/qits/demo"
	central = "/artifacts/maven/central/org/apache/commons/commons-lang3"
	prefix  = "qits.example.org"
	hosted  = "/artifacts/go/go/"
)

func classified(t *testing.T, want bool, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if cacheable(path, false) != want {
			t.Errorf("cacheable(%q) is not %v", path, want)
		}
	}
}

// ArtifactPathsTest.mavenReleaseFilesAndTheirChecksumsAndSignaturesAreCached
func TestMavenReleaseFilesTheirChecksumsAndSignaturesAreCached(t *testing.T) {
	classified(t, true,
		demo+"/1.2.3/demo-1.2.3.jar",
		demo+"/1.2.3/demo-1.2.3.pom",
		demo+"/1.2.3/demo-1.2.3-sources.jar",
		demo+"/1.2.3/demo-1.2.3.jar.sha1",
		demo+"/1.2.3/demo-1.2.3.jar.md5",
		demo+"/1.2.3/demo-1.2.3.pom.sha256",
		demo+"/1.2.3/demo-1.2.3.pom.sha512",
		demo+"/1.2.3/demo-1.2.3.jar.asc",
		demo+"/2026.1206.114529/demo-2026.1206.114529.module",
		central+"/3.17.0/commons-lang3-3.17.0.jar")
}

// ArtifactPathsTest.timestampedSnapshotFilesAreCachedButLiteralSnapshotsAndMetadataAreForwarded
func TestTimestampedSnapshotsAreCachedLiteralOnesAndMetadataAreNot(t *testing.T) {
	classified(t, true,
		demo+"/1.0-SNAPSHOT/demo-1.0-20261206.114529-3.jar",
		demo+"/1.0-SNAPSHOT/demo-1.0-20261206.114529-3-tests.jar.sha1")
	classified(t, false,
		demo+"/1.0-SNAPSHOT/demo-1.0-SNAPSHOT.jar",
		demo+"/1.0-SNAPSHOT/demo-1.0-SNAPSHOT.pom.sha1",
		demo+"/1.0-SNAPSHOT/maven-metadata.xml",
		demo+"/1.0-SNAPSHOT/other-1.0-20261206.114529-3.jar",
		demo+"/maven-metadata.xml",
		demo+"/maven-metadata.xml.sha1",
		demo+"/maven-metadata.xml.md5",
		demo+"/maven-metadata.xml.sha256")
}

// ArtifactPathsTest.npmTarballsAreCachedAndPackumentsForwarded
func TestNpmTarballsAreCachedPackumentsAreNot(t *testing.T) {
	classified(t, true,
		"/artifacts/npm/npmjs/lodash/-/lodash-4.17.21.tgz",
		"/artifacts/npm/npm/@qits/angular/-/angular-1.0.0.tgz")
	classified(t, false,
		"/artifacts/npm/npmjs/lodash",
		"/artifacts/npm/npm/@qits%2fangular",
		"/artifacts/npm/npm/@qits/angular")
}

// ArtifactPathsTest.goModuleVersionFilesAreCachedAndListLatestAndSumdbForwarded
func TestGoVersionFilesAreCachedListLatestAndSumdbAreNot(t *testing.T) {
	const mod = "/artifacts/go/golang/github.com/!burnt!sushi/toml"
	classified(t, true,
		mod+"/@v/v1.4.0.info",
		mod+"/@v/v1.4.0.mod",
		mod+"/@v/v1.4.0.zip",
		"/artifacts/go/go/qits.wohlben.eu/qits-integrations-golib/@v/v0.20261204.81632.zip",
		mod+"/@v/v0.0.0-20231010123456-abcdef012345.mod",
		mod+"/@v/v2.0.0+incompatible.info",
		mod+"/@v/v1.0.0-!r!c.1.zip")
	classified(t, false,
		mod+"/@v/list",
		mod+"/@latest",
		mod+"/@v/v1.4.0.txt",
		"/artifacts/go/golang/sumdb/sum.golang.org/supported",
		"/artifacts/go/golang/sumdb/sum.golang.org/lookup/x@v1.0.0")
	// A query moves: a branch, a moving tag, a commit, a version that is not canonical.
	for _, query := range []string{"master", "main", "abcdef0", "v1.4", "v1", "v01.2.3", "V1.2.3", "latest"} {
		classified(t, false, mod+"/@v/"+query+".info")
	}
}

// ArtifactPathsTest.anythingUnclassifiedQueriedOrHiddenIsForwarded
func TestWhatIsUnknownQueriedOrHiddenIsNotCached(t *testing.T) {
	if cacheable(demo+"/1.2.3/demo-1.2.3.jar", true) {
		t.Error("with a query")
	}
	classified(t, false,
		"/artifacts/go/go/index.html",
		demo+"/1.2.3/.demo-1.2.3.jar.qits-tmp-x",
		demo+"/1.2.3/README",
		"/a.jar")
}

// baselines is the blob list of the repository; a blob is below it.
const baselines = "/artifacts/api/repositories/ci-baselines/blobs"

// ArtifactPathsTest.onlyTheBlobsOfTheBaselinesRepositoryAreCached
func TestOnlyTheBlobsOfTheBaselinesRepositoryAreCached(t *testing.T) {
	id := strings.Repeat("0123456789abcdef", 4)
	classified(t, true, baselines+"/"+id)
	if cacheable(baselines+"/"+id, true) {
		t.Error("with a query")
	}
	classified(t, false,
		baselines,
		baselines+"/"+id[1:],
		baselines+"/"+id+"0",
		baselines+"/"+strings.ToUpper(id),
		baselines+"/g"+id[1:],
		baselines+"/%30"+id[1:],
		baselines+"/"+id+"/",
		baselines+"/"+id+"/x",
		baselines+"/"+id+"\n",
		"/x"+baselines+"/"+id,
		"/artifacts/api/repositories/ci-screenshots/blobs/"+id,
		"/artifacts/api/repositories/ci-baselines-2/blobs/"+id,
		"/artifacts/api/repositories/ci-baselines/files/"+id,
		"/artifacts/api/inventory/files")
}

// ArtifactPathsTest.traversalAbsolutePathsAndEncodedSlashesAreRefused
func TestTraversalAbsolutePathsAndEncodedSlashesAreRefused(t *testing.T) {
	for _, path := range []string{
		"", "/", "/a/../b.jar", "/a/./b.jar", "/..", "/a/%2e%2e/b", "/a/%2E./b", "//etc/passwd", "/a//b",
		"/a%2Fb/c.jar", "/a%2fb", `/a\b`, "/a%5cb", "/a%00b", "/@scope%2f..",
		"/artifacts/pypi/pypi/simple/requests//", "/artifacts/pypi/pypi/simple/../", demo + "/",
	} {
		if refusal(path) == "" {
			t.Errorf("%q is let through", path)
		}
	}
	for _, path := range []string{
		demo + "/1.2.3/demo-1.2.3.jar",
		"/artifacts/pypi/pypi/simple/requests/",
		"/artifacts/npm/npm/@qits%2fangular",
		"/artifacts/npm/npm/@qits%2Fangular",
		"/artifacts/go/golang/github.com/!burnt!sushi/toml/@v/list",
	} {
		if why := refusal(path); why != "" {
			t.Errorf("%q: %s", path, why)
		}
	}
}

var forms = []string{
	"/@v/list", "/@latest", "/@v/v1.2.3.info", "/@v/v1.2.3.mod", "/@v/v1.2.3.zip",
	"/@v/v0.0.0-20261204081632-abcdef123456.zip", "/@v/main.info",
}

func foreign(t *testing.T, want, path, prefix string) {
	t.Helper()
	if got := foreignGoModule(path, prefix); got != want {
		t.Errorf("foreignGoModule(%q, %q) = %q, not %q", path, prefix, got, want)
	}
}

// ArtifactPathsTest.everyModuleFormOfAThirdPartyModuleOnTheHostedPathIsForeign
func TestEveryFormOfAThirdPartyModuleOnTheHostedPathIsForeign(t *testing.T) {
	for _, form := range forms {
		foreign(t, "example.com/lib", hosted+"example.com/lib"+form, prefix)
		foreign(t, "github.com/BurntSushi/toml", hosted+"github.com/!burnt!sushi/toml"+form, prefix)
		foreign(t, "", "/artifacts/go/golang/golang.org/x/text"+form, prefix)
	}
}

// ArtifactPathsTest.aModuleUnderThePlatformPrefixIsNotForeign
func TestAModuleUnderThePlatformsPrefixIsNotForeign(t *testing.T) {
	for _, form := range forms {
		foreign(t, "", hosted+prefix+"/qits-integrations-golib"+form, prefix)
		foreign(t, "", hosted+prefix+"/!demo/v2"+form, prefix)
		foreign(t, "", hosted+prefix+form, prefix)
		foreign(t, "", hosted+prefix+"/x"+form, prefix+"/")
	}
}

// ArtifactPathsTest.thePrefixMatchesWholeElementsOnly
func TestThePrefixMatchesWholeElementsOnly(t *testing.T) {
	foreign(t, prefix+"x/demo", hosted+prefix+"x/demo/@v/list", prefix)
	foreign(t, prefix+".evil.com/demo", hosted+prefix+".evil.com/demo/@latest", prefix)
	foreign(t, "Qits.example.org/demo", hosted+"!qits.example.org/demo/@latest", prefix)
	foreign(t, "example.org/qits.example.org", hosted+"example.org/"+prefix+"/@latest", prefix)
}

// ArtifactPathsTest.whatIsNotAHostedModuleLookupIsLeftAlone
func TestWhatIsNotAHostedModuleLookupIsLeftAlone(t *testing.T) {
	for _, path := range []string{
		"/artifacts/maven/maven/example/lib/1.0/lib-1.0.jar",
		"/artifacts/go/golang/github.com/cenkalti/backoff/v5/@v/v5.0.3.mod",
		"/artifacts/npm/npm/lodash",
		hosted + "sumdb/sum.golang.org/supported",
		hosted + "sumdb/sum.golang.org/lookup/example.com/lib@v1.0.0",
		hosted + "example.com/lib",
		hosted + "example.com/lib/@v",
		hosted + "example.com/lib/@v/",
		hosted + "example.com/lib/@v/list/extra",
		hosted + "@latest",
		hosted + "@v/list",
		hosted + "example.com/Lib/@v/list",
		hosted + "example.com/lib!/@v/list",
		hosted + "example.com/li!Ab/@v/list",
		hosted + "example.com/%6cib/@v/list",
	} {
		foreign(t, "", path, prefix)
	}
}

// ArtifactPathsTest.withoutAPrefixNothingIsForeign
func TestWithoutAPrefixNothingIsForeign(t *testing.T) {
	for _, form := range forms {
		foreign(t, "", hosted+"example.com/lib"+form, "")
	}
}

func TestEachRefusalSaysWhatJavaSays(t *testing.T) {
	for path, want := range map[string]string{
		"":                        "an artifact path is required",
		"a/b":                     "an artifact path is required",
		`/a\b/..`:                 "a backslash is not allowed in an artifact path",
		"/a//..":                  "an empty or absolute path segment is not allowed",
		"/artifacts/pypi//":       "an empty or absolute path segment is not allowed",
		"/a%2f%5C":                "an encoded backslash or NUL is not allowed",
		"/a%2Fb":                  "an encoded slash is not allowed outside an npm scoped name",
		"/@a%2f.b":                "an encoded slash is not allowed outside an npm scoped name",
		"/@a%2fb%2fc":             "an encoded slash is not allowed outside an npm scoped name",
		"/x/%2E%2e":               "'.' and '..' are not allowed in an artifact path",
		"/x/...":                  "",
		"/x/%252e%252e/y":         "", // forwarded as it is, and never stored
		"/artifacts/huggingface/": "",
	} {
		if got := refusal(path); got != want {
			t.Errorf("%q: %q", path, got)
		}
	}
}

func TestOddShapesAreClassifiedAsInJava(t *testing.T) {
	classified(t, true,
		"/g/a/1/a-1.",        // an empty extension
		"/g/a/1/a-1-",        // an empty classifier
		"/x/@v/v1.2.3-!.zip", // go never writes it
		"/a/-/.x/-/b.tgz",    // only the last name must not be hidden
		"/g/a/-SNAPSHOT/a--20261206.114529-3.jar",
		"/g/sum/1/sum-1.sha1")
	classified(t, false,
		"/g/a/1/a-1",
		"/g/a/1/a-10.jar",
		"/g/a/1/a-1%2b.jar",
		"/a/1/a-1.jar", // too short for a group
		"/x/@v/v1.2.3",
		"/x/@v/v1.2.3.zip.sha1",
		"/x/@v/v1.2.3.ZIP",
		"/x/@v/v1.2.3-.zip",
		"/x/-/b.tar.gz",
		"/x/-/a/1/a-1.jar/-/b.jar",
		"/sumdb/g/a/1/a-1.jar",
		"/g/a/1.0-SNAPSHOT/a-1.0-20261206.114529-3",
		"/g/a/1.0-SNAPSHOT/a-1.0-20261206.114529-.jar",
		"/g/a/1.0-SNAPSHOT/a-1.0-20261206.114529-3.jar-SNAPSHOT",
		"/artifacts/huggingface/g/a/1/a-1.jar",
		"/artifacts/pypi/x/-/a.tgz")
}

func TestAPathWithRawBytesBeyondASCIIIsNotCached(t *testing.T) {
	classified(t, false, "/g/ä/1/ä-1.jar", "/g/a/1/a-1.\xe9")
}

func TestWhatIsCacheableNeverLeavesTheStore(t *testing.T) {
	const jar = "/g/a/1/a-1.jar"
	for _, evil := range []string{"/..", "/%2e%2e", "/.%2E", "/%2f..", "/.", "/", `/\..`, "/%00", "/..%2f..", "/%5c.."} {
		for at := range len(jar) {
			if jar[at] != '/' {
				continue
			}
			path := jar[:at] + evil + jar[at:]
			if refusal(path) == "" && cacheable(path, false) {
				t.Errorf("%q", path)
			}
		}
	}
	if strings.Contains(refusal(jar), " ") {
		t.Error(refusal(jar))
	}
}

package settings

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// Java: MirrorNodeSettingsTest, the same names. Its three cases that also start
// the daemon for the exit code 2 have that half in cmd/qits-mirror-node.

type environment map[string]string

func (e environment) get(name string) string { return e[name] }

// with sets name, value pairs below the prefix; "" is not set.
func (e environment) with(pairs ...string) environment {
	out := environment{}
	for k, v := range e {
		out[k] = v
	}
	for i := 0; i < len(pairs); i += 2 {
		out[Prefix+pairs[i]] = pairs[i+1]
	}
	return out
}

func runnerEnvironment() environment {
	return environment{}.with(
		"CLIENT_ID", "node-mirror-abc",
		"CLIENT_SECRET", "s3cret",
		"TOKEN_URL", "https://idp.qits.example.org/idp/token",
		"GITHOST_URL", "https://githost.qits.example.org/git/",
		"EVENTS_URL", "https://events.qits.example.org",
		"PROJECTS_URL", "https://projects.qits.example.org",
		"DATA_DIR", "/var/lib/qits-mirror-node",
		"BIND_ADDRESS", "172.30.0.1",
		"PORT", "47380")
}

func imagesOnlyEnvironment() environment {
	return environment{}.with(
		"GIT", "false",
		"IMAGES", "true",
		"CLIENT_ID", "node-mirror-abc",
		"CLIENT_SECRET", "s3cret",
		"TOKEN_URL", "https://idp.qits.example.org/idp/token",
		"REGISTRY_URL", "https://registry.qits.example.org/")
}

func artifactsEnvironment() environment {
	return runnerEnvironment().with("ARTIFACTS", "true", "REGISTRY_URL", "https://registry.qits.example.org")
}

func parsed(t *testing.T, e environment) Settings {
	t.Helper()
	s, err := Parse(e.get)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func refused(t *testing.T, e environment) string {
	t.Helper()
	s, err := Parse(e.get)
	var inv *Invalid
	if !errors.As(err, &inv) {
		t.Fatalf("not refused: %v %v", s, err)
	}
	return err.Error()
}

func equal[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %v, expected %v", what, got, want)
	}
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%q does not say %q", text, part)
		}
	}
}

func TestTheRunnersEnvironmentIsReadAsItIsHandedOver(t *testing.T) {
	s := parsed(t, runnerEnvironment())
	equal(t, "no trailing slash", s.GithostURL, "https://githost.qits.example.org/git")
	equal(t, "data dir", s.DataDir, "/var/lib/qits-mirror-node")
	equal(t, "address", s.BindAddress, "172.30.0.1")
	equal(t, "port", s.Port, 47380)
	equal(t, "audience", s.Audience, "qits-platform")
	equal(t, "parallelism", s.SyncParallelism, 2)
	if strings.Contains(s.String(), "s3cret") {
		t.Error("the secret is in the log line: " + s.String())
	}
}

func TestTheGithostsApisAreReadAtTheGitBasesOriginWithNoNewVariable(t *testing.T) {
	equal(t, "with /git", parsed(t, runnerEnvironment()).GithostAPIURL(), "https://githost.qits.example.org")
	equal(t, "without /git", parsed(t, runnerEnvironment().with("GITHOST_URL", "https://githost.qits.example.org")).GithostAPIURL(),
		"https://githost.qits.example.org")
	equal(t, "git off", parsed(t, runnerEnvironment().with("GITHOST_URL", "", "EVENTS_URL", "", "PROJECTS_URL", "",
		"GIT", "false", "IMAGES", "true", "REGISTRY_URL", "https://registry.qits.example.org")).GithostAPIURL(), "")
}

func TestAMissingVariableIsNamedAndEveryOneOfThemAtOnce(t *testing.T) {
	equal(t, "the sentence", refused(t, runnerEnvironment().with("CLIENT_SECRET", "", "EVENTS_URL", "  ")),
		"the environment does not set QITS_MIRROR_NODE_CLIENT_SECRET, QITS_MIRROR_NODE_EVENTS_URL")
}

func TestAnEmptyEnvironmentRefusesTheStart(t *testing.T) {
	equal(t, "the sentence", refused(t, environment{}), "the environment does not set QITS_MIRROR_NODE_CLIENT_ID, "+
		"QITS_MIRROR_NODE_CLIENT_SECRET, QITS_MIRROR_NODE_TOKEN_URL, QITS_MIRROR_NODE_GITHOST_URL, "+
		"QITS_MIRROR_NODE_EVENTS_URL, QITS_MIRROR_NODE_PROJECTS_URL")
}

func TestUnsetBindAddressAndPortMeanEveryInterfaceOn8080(t *testing.T) {
	s := parsed(t, runnerEnvironment().with("BIND_ADDRESS", "", "PORT", ""))
	equal(t, "address", s.BindAddress, "0.0.0.0")
	equal(t, "port", s.Port, 8080)
}

func TestTheProbeAsksTheBindAddressOrTheLoopback(t *testing.T) {
	for bind, host := range map[string]string{"0.0.0.0": "127.0.0.1", "172.30.0.1": "172.30.0.1", "::": "[::1]", "fd00::1": "[fd00::1]"} {
		equal(t, bind, ProbeHost(bind), host)
	}
}

func TestABadBindAddressOrPortRefusesTheStart(t *testing.T) {
	equal(t, "address", refused(t, runnerEnvironment().with("BIND_ADDRESS", "gateway")),
		"QITS_MIRROR_NODE_BIND_ADDRESS is not an IP address: gateway")
	equal(t, "port", refused(t, runnerEnvironment().with("PORT", "70000")), "QITS_MIRROR_NODE_PORT is not a port: 70000")
}

func TestGitIsOnAndArtifactsOffUnlessSaidOtherwise(t *testing.T) {
	s := parsed(t, runnerEnvironment())
	equal(t, "git", s.Git, true)
	equal(t, "artifacts", s.Artifacts, false)
	equal(t, "registry", s.RegistryURL, "")
	equal(t, "artifacts dir", s.ArtifactsDir, "/var/lib/qits-mirror-node-artifacts")
}

func TestArtifactsAloneNeedsTheTwoUpstreamsButNoneOfGitsUrls(t *testing.T) {
	e := runnerEnvironment().with("GITHOST_URL", "", "EVENTS_URL", "", "PROJECTS_URL", "", "GIT", "false", "ARTIFACTS", "TRUE")
	equal(t, "the sentence", refused(t, e), "the environment does not set QITS_MIRROR_NODE_REGISTRY_URL")
	s := parsed(t, e.with("REGISTRY_URL", "https://registry.qits.example.org/", "ARTIFACTS_DIR", "/srv/artifacts"))
	equal(t, "git", s.Git, false)
	equal(t, "artifacts", s.Artifacts, true)
	equal(t, "no trailing slash", s.RegistryURL, "https://registry.qits.example.org")
	equal(t, "artifacts dir", s.ArtifactsDir, "/srv/artifacts")
	equal(t, "githost", s.GithostURL, "")
}

func TestBothPartsOnNeedEveryUrlAndTheCredentialsAlways(t *testing.T) {
	contains(t, refused(t, runnerEnvironment().with("ARTIFACTS", "true", "PROJECTS_URL", "", "TOKEN_URL", "")),
		"QITS_MIRROR_NODE_PROJECTS_URL", "QITS_MIRROR_NODE_TOKEN_URL", "QITS_MIRROR_NODE_REGISTRY_URL")
}

func TestAFlagThatIsNotABooleanOrBothPartsOffRefusesTheStart(t *testing.T) {
	equal(t, "no boolean", refused(t, runnerEnvironment().with("ARTIFACTS", "yes")),
		"QITS_MIRROR_NODE_ARTIFACTS must be true or false: yes")
	refused(t, runnerEnvironment().with("ARTIFACTS", "false", "GIT", "false"))
}

func TestAnImagesOnlyMirrorNeedsNoGithostEventsOrProjectsVariables(t *testing.T) {
	s := parsed(t, imagesOnlyEnvironment())
	equal(t, "git", s.Git, false)
	equal(t, "artifacts", s.Artifacts, false)
	equal(t, "images", s.Images, true)
	equal(t, "githost", s.GithostURL, "")
	equal(t, "no trailing slash", s.RegistryURL, "https://registry.qits.example.org")
	equal(t, "address", s.ImagesBindAddress, "0.0.0.0")
	equal(t, "port", s.ImagesPort, 47381)
	equal(t, "dir", s.ImagesDir, "/var/lib/qits-mirror-node-images")
	equal(t, "images cap", s.ImagesMaxBytes, 21474836480)
	equal(t, "artifacts cap", s.ArtifactsMirrorMaxBytes, 21474836480)
	if strings.Contains(s.String(), "s3cret") {
		t.Error("the secret is in the log line: " + s.String())
	}
}

func TestAllThreePartsReadEveryVariableAndShareTheRegistryUrl(t *testing.T) {
	e := runnerEnvironment().with("ARTIFACTS", "true", "IMAGES", "TRUE", "REGISTRY_URL", "https://registry.qits.example.org",
		"IMAGES_BIND_ADDRESS", "172.31.0.1", "IMAGES_PORT", "47381", "IMAGES_DIR", "/srv/images",
		"IMAGES_MAX_BYTES", "1048576", "ARTIFACTS_MIRROR_MAX_BYTES", "2097152")
	s := parsed(t, e)
	equal(t, "the parts", [3]bool{s.Git, s.Artifacts, s.Images}, [3]bool{true, true, true})
	equal(t, "githost", s.GithostURL, "https://githost.qits.example.org/git")
	equal(t, "registry", s.RegistryURL, "https://registry.qits.example.org")
	equal(t, "address", s.ImagesBindAddress, "172.31.0.1")
	equal(t, "dir", s.ImagesDir, "/srv/images")
	equal(t, "images cap", s.ImagesMaxBytes, 1048576)
	equal(t, "artifacts cap", s.ArtifactsMirrorMaxBytes, 2097152)
	contains(t, refused(t, e.with("GITHOST_URL", "")), "QITS_MIRROR_NODE_GITHOST_URL")
}

func TestImagesIsOffUnlessSaidOtherwise(t *testing.T) {
	equal(t, "images", parsed(t, runnerEnvironment()).Images, false)
}

func TestEveryPartOffRefusesTheStart(t *testing.T) {
	equal(t, "the sentence", refused(t, imagesOnlyEnvironment().with("IMAGES", "false")),
		"QITS_MIRROR_NODE_GIT, QITS_MIRROR_NODE_ARTIFACTS and QITS_MIRROR_NODE_IMAGES are all false: there is nothing to serve")
}

func TestImagesWithoutTheRegistryUrlRefusesTheStart(t *testing.T) {
	contains(t, refused(t, imagesOnlyEnvironment().with("REGISTRY_URL", "")), "QITS_MIRROR_NODE_REGISTRY_URL")
}

func TestABadImagesSwitchOrACollidingPortRefusesTheStart(t *testing.T) {
	refused(t, imagesOnlyEnvironment().with("IMAGES", "yes"))
	e := runnerEnvironment().with("IMAGES", "true", "REGISTRY_URL", "https://registry.qits.example.org", "IMAGES_PORT", "47380")
	equal(t, "the sentence", refused(t, e),
		"QITS_MIRROR_NODE_PORT and QITS_MIRROR_NODE_IMAGES_PORT are both 47380 on overlapping addresses")
	parsed(t, e.with("IMAGES_BIND_ADDRESS", "172.31.0.1")) // new: two addresses may share a port
}

func TestTheGoModulePrefixIsReadAsGivenAndNeverDerived(t *testing.T) {
	equal(t, "unset", parsed(t, artifactsEnvironment()).GoModulePrefix, "")
	e := artifactsEnvironment().with("GO_MODULE_PREFIX", "qits.example.org/")
	s := parsed(t, e)
	equal(t, "set", s.GoModulePrefix, "qits.example.org")
	contains(t, s.String(), "goModulePrefix=qits.example.org")
	equal(t, "artifacts off", parsed(t, e.with("ARTIFACTS", "false")).GoModulePrefix, "")
}

func TestAGoModulePrefixThatIsNoModulePathRefusesTheStart(t *testing.T) {
	for _, bad := range []string{"localhost", "Qits.Example.org", "https://qits.example.org", "qits.example.org//x", "qits example.org"} {
		equal(t, bad, refused(t, artifactsEnvironment().with("GO_MODULE_PREFIX", bad)),
			"QITS_MIRROR_NODE_GO_MODULE_PREFIX is not a Go module path such as qits.example.org: "+bad)
	}
}

// --- new: no Java test holds these ---------------------------------------------------------------

func TestTheTwoVariablesTheRunnerStillSendsAreAcceptedWhateverTheySay(t *testing.T) {
	e := artifactsEnvironment().with("IMAGES", "true")
	with := parsed(t, e.with("MIRROR_URL", "not a url", "IMAGE_MIRROR_URL", "https://mirror.qits.example.org"))
	if without := parsed(t, e); with != without {
		t.Fatalf("%v differs from %v", with, without)
	}
}

func TestTheSecretIsInNoPrintedForm(t *testing.T) {
	s := parsed(t, runnerEnvironment())
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		for _, value := range []any{s, &s} {
			if out := fmt.Sprintf(verb, value); strings.Contains(out, "s3cret") {
				t.Error(verb, out)
			}
		}
	}
	equal(t, "the value itself", string(s.ClientSecret), "s3cret")
}

func TestTheTextFormNamesEverySettingButTheSecret(t *testing.T) {
	equal(t, "text", parsed(t, runnerEnvironment()).String(),
		"MirrorNodeSettings[clientId=node-mirror-abc, tokenUrl=https://idp.qits.example.org/idp/token, git=true, "+
			"artifacts=false, images=false, githostUrl=https://githost.qits.example.org/git, "+
			"eventsUrl=https://events.qits.example.org, projectsUrl=https://projects.qits.example.org, "+
			"dataDir=/var/lib/qits-mirror-node, registryUrl=null, goModulePrefix=null, "+
			"artifactsDir=/var/lib/qits-mirror-node-artifacts, artifactsMirrorMaxBytes=21474836480, "+
			"imagesDir=/var/lib/qits-mirror-node-images, imagesMaxBytes=21474836480, bindAddress=172.30.0.1, port=47380, "+
			"syncParallelism=2, imagesBindAddress=0.0.0.0, imagesPort=47381, inventoryInterval=6h0m0s]")
}

func TestANumberThatIsNoneOrTooSmallRefusesTheStart(t *testing.T) {
	for _, c := range [][3]string{
		{"PORT", "0", "must be at least 1: 0"},
		{"PORT", "80a", "is not a number: 80a"},
		{"SYNC_PARALLELISM", "-1", "must be at least 1: -1"},
		{"SYNC_PARALLELISM", "3000000000", "is not a number: 3000000000"},
		{"IMAGES_MAX_BYTES", "1e9", "is not a number: 1e9"},
		{"ARTIFACTS_MIRROR_MAX_BYTES", "0", "must be at least 1: 0"},
		{"IMAGES_PORT", "65536", "is not a port: 65536"},
	} {
		equal(t, c[0], refused(t, runnerEnvironment().with(c[0], c[1])), Prefix+c[0]+" "+c[2])
	}
}

func TestAUrlThatCannotBeAskedRefusesTheStart(t *testing.T) {
	const noHost = " must be an http or https url with a host"
	for bad, why := range map[string]string{
		"idp.qits.example.org":       noHost,
		"ftp://idp.qits.example.org": noHost,
		"HTTPS://idp.example.org":    noHost,
		"https:///idp/token":         noHost,
		"https://":                   noHost,
		"https://my_host/x":          noHost,
		"https://host:80a/x":         noHost,
		"https://host/a b":           " is not a url: Illegal character at index 14: https://host/a b",
		"https://host/%zz":           " is not a url: Illegal character at index 13: https://host/%zz",
		"https://host/%2":            " is not a url: Illegal character at index 13: https://host/%2",
	} {
		equal(t, bad, refused(t, runnerEnvironment().with("TOKEN_URL", bad)), TokenURL+why)
	}
	for _, good := range []string{"http://127.0.0.1:8080/x", "https://[fd00::1]:8443", "http://localhost", "http://a-1.b:80/%2F?x=[1]"} {
		equal(t, good, parsed(t, runnerEnvironment().with("TOKEN_URL", good+"//")).TokenURL, good)
	}
}

func TestTheInventoryIntervalIsAShortOrAnIsoDurationOfAtLeastASecond(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"": 6 * time.Hour, "90s": 90 * time.Second, "30m": 30 * time.Minute, "6h": 6 * time.Hour, "1d": 24 * time.Hour,
		"PT6H": 6 * time.Hour, "pt1h30m": 90 * time.Minute, "P1DT1S": 24*time.Hour + time.Second, "P2D": 48 * time.Hour,
		"PT1.5S": 1500 * time.Millisecond, "PT1M-10S": 50 * time.Second, "-PT-5S": 5 * time.Second, "PT2.S": 2 * time.Second,
		"300000d": math.MaxInt64, "1s": time.Second,
	} {
		equal(t, value, parsed(t, runnerEnvironment().with("INVENTORY_INTERVAL", value)).InventoryInterval, want)
	}
	for _, bad := range []string{"6", "6H", "6h30m", "1.5h", "P", "PT", "P1DT", "P1W", "-6h", "99999999999999999999s", "PT9223372036854775808S"} {
		equal(t, bad, refused(t, runnerEnvironment().with("INVENTORY_INTERVAL", bad)),
			InventoryInterval+" is not a duration such as 6h, 30m or PT6H: "+bad)
	}
	for _, short := range []string{"0s", "PT0.999S", "PT-6H", "-PT6H"} {
		equal(t, short, refused(t, runnerEnvironment().with("INVENTORY_INTERVAL", short)),
			InventoryInterval+" must be at least a second: "+short)
	}
}

// Package settings is everything the mirror is told: the QITS_MIRROR_NODE_*
// variables the system runner sets, with their defaults and refusals. Java:
// MirrorNodeSettings. A blank value counts as not set.
//
// MIRROR_URL and IMAGE_MIRROR_URL are not read. The runner still sends both, and
// starts no mirror without them, so they are accepted without a word.
package settings

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
)

// The variables' names.
const (
	Prefix                  = "QITS_MIRROR_NODE_"
	ClientID                = Prefix + "CLIENT_ID"
	ClientSecret            = Prefix + "CLIENT_SECRET"
	TokenURL                = Prefix + "TOKEN_URL"
	Audience                = Prefix + "AUDIENCE"
	GithostURL              = Prefix + "GITHOST_URL"
	EventsURL               = Prefix + "EVENTS_URL"
	ProjectsURL             = Prefix + "PROJECTS_URL"
	DataDir                 = Prefix + "DATA_DIR"
	BindAddress             = Prefix + "BIND_ADDRESS"
	Port                    = Prefix + "PORT"
	SyncParallelism         = Prefix + "SYNC_PARALLELISM"
	Git                     = Prefix + "GIT"
	Artifacts               = Prefix + "ARTIFACTS"
	RegistryURL             = Prefix + "REGISTRY_URL"
	ArtifactsDir            = Prefix + "ARTIFACTS_DIR"
	GoModulePrefix          = Prefix + "GO_MODULE_PREFIX"
	ArtifactsMirrorMaxBytes = Prefix + "ARTIFACTS_MIRROR_MAX_BYTES"
	Images                  = Prefix + "IMAGES"
	ImagesDir               = Prefix + "IMAGES_DIR"
	ImagesMaxBytes          = Prefix + "IMAGES_MAX_BYTES"
	ImagesBindAddress       = Prefix + "IMAGES_BIND_ADDRESS"
	ImagesPort              = Prefix + "IMAGES_PORT"
	InventoryInterval       = Prefix + "INVENTORY_INTERVAL"
)

// The defaults. The directories are where the runner mounts the volumes.
const (
	DefaultAudience                      = "qits-platform"
	DefaultDataDir                       = "/var/lib/qits-mirror-node"
	DefaultArtifactsDir                  = "/var/lib/qits-mirror-node-artifacts"
	DefaultImagesDir                     = "/var/lib/qits-mirror-node-images"
	DefaultBindAddress                   = "0.0.0.0"
	DefaultPort                          = 8080
	DefaultImagesPort                    = 47381
	DefaultSyncParallelism               = 2
	DefaultArtifactsMirrorMaxBytes int64 = 20 << 30
	DefaultImagesMaxBytes          int64 = 20 << 30
	DefaultInventoryInterval             = 6 * time.Hour
)

// Env answers a variable's value, "" when it is not set: os.Getenv.
type Env func(name string) string

// Invalid is a start refused for its environment; its text is the sentence to
// log.
type Invalid struct{ sentence string }

func (e *Invalid) Error() string { return e.sentence }

func invalid(format string, args ...any) error { return &Invalid{fmt.Sprintf(format, args...)} }

// Settings are the parsed environment. No URL has a trailing slash.
type Settings struct {
	ClientID     string
	ClientSecret logging.Secret
	TokenURL     string
	Audience     string

	// Which parts run.
	Git, Artifacts, Images bool

	// "" while git is off. GithostURL is the base every repository is cloned from,
	// https://githost.qits.<d>/git.
	GithostURL, EventsURL, ProjectsURL string
	DataDir                            string // <DataDir>/<projectId>/<name>.git

	// RegistryURL is qits-artifacts' origin, "" while artifacts and images are off.
	RegistryURL string
	// GoModulePrefix is "" when not set or artifacts is off: every lookup is then
	// forwarded.
	GoModulePrefix          string
	ArtifactsDir            string
	ArtifactsMirrorMaxBytes int64
	ImagesDir               string
	ImagesMaxBytes          int64

	// The listener for git and artifacts.
	BindAddress string
	Port        int
	// The listener for images.
	ImagesBindAddress string
	ImagesPort        int

	SyncParallelism   int
	InventoryInterval time.Duration
}

// Parse reads the environment. Its error is an *Invalid. The order of the checks
// is Java's, so that the same mistake gets the same sentence.
func Parse(env Env) (Settings, error) {
	p := parser{env: env}
	var s Settings
	s.Git, s.Artifacts, s.Images = p.flag(Git, true), p.flag(Artifacts, false), p.flag(Images, false)
	if p.err == nil && !s.Git && !s.Artifacts && !s.Images {
		p.refuse(invalid("%s, %s and %s are all false: there is nothing to serve", Git, Artifacts, Images))
	}
	if p.err != nil {
		return Settings{}, p.err
	}

	var missing []string
	required := func(needed bool, name string) string {
		if !needed {
			return ""
		}
		value := p.optional(name, "")
		if value == "" {
			missing = append(missing, name)
		}
		return value
	}
	s.ClientID = required(true, ClientID)
	s.ClientSecret = logging.Secret(required(true, ClientSecret))
	s.TokenURL = required(true, TokenURL)
	s.GithostURL = required(s.Git, GithostURL)
	s.EventsURL = required(s.Git, EventsURL)
	s.ProjectsURL = required(s.Git, ProjectsURL)
	s.RegistryURL = required(s.Artifacts || s.Images, RegistryURL)
	if len(missing) > 0 {
		return Settings{}, invalid("the environment does not set %s", strings.Join(missing, ", "))
	}

	s.Audience = p.optional(Audience, DefaultAudience)
	s.DataDir = filepath.Clean(p.optional(DataDir, DefaultDataDir))
	s.ArtifactsDir = filepath.Clean(p.optional(ArtifactsDir, DefaultArtifactsDir))
	s.ImagesDir = filepath.Clean(p.optional(ImagesDir, DefaultImagesDir))
	if s.Artifacts {
		s.GoModulePrefix = p.goModulePrefix()
	}
	s.BindAddress, s.Port = p.address(BindAddress), p.port(Port, DefaultPort)
	s.ImagesBindAddress, s.ImagesPort = p.address(ImagesBindAddress), p.port(ImagesPort, DefaultImagesPort)
	if (s.Git || s.Artifacts) && s.Images && s.Port == s.ImagesPort && overlap(s.BindAddress, s.ImagesBindAddress) {
		p.refuse(invalid("%s and %s are both %d on overlapping addresses", Port, ImagesPort, s.Port))
	}
	s.RegistryURL = p.url(RegistryURL, s.RegistryURL)
	s.TokenURL = p.url(TokenURL, s.TokenURL)
	s.GithostURL = p.url(GithostURL, s.GithostURL)
	s.EventsURL = p.url(EventsURL, s.EventsURL)
	s.ProjectsURL = p.url(ProjectsURL, s.ProjectsURL)
	s.ArtifactsMirrorMaxBytes = p.positive(ArtifactsMirrorMaxBytes, DefaultArtifactsMirrorMaxBytes, 64)
	s.ImagesMaxBytes = p.positive(ImagesMaxBytes, DefaultImagesMaxBytes, 64)
	s.SyncParallelism = int(p.positive(SyncParallelism, DefaultSyncParallelism, 32))
	s.InventoryInterval = p.interval()
	if p.err != nil {
		return Settings{}, p.err
	}
	return s, nil
}

// ProbeAddress is where `probe` asks for /live: the main listener, or the image
// listener when it is the only one. It needs none of the credentials.
func ProbeAddress(env Env) (host string, port int, err error) {
	p := parser{env: env}
	if p.flag(Git, true) || p.flag(Artifacts, false) {
		port = p.port(Port, DefaultPort)
		host = p.address(BindAddress)
	} else {
		port = p.port(ImagesPort, DefaultImagesPort)
		host = p.address(ImagesBindAddress)
	}
	return ProbeHost(host), port, p.err
}

// ProbeHost is bindAddress as a URL's host, or the loopback when the server
// listens on every interface.
func ProbeHost(bindAddress string) string {
	switch {
	case bindAddress == "0.0.0.0":
		return "127.0.0.1"
	case bindAddress == "::":
		return "[::1]"
	case strings.Contains(bindAddress, ":"):
		return "[" + bindAddress + "]"
	}
	return bindAddress
}

// GithostAPIURL is the githost's origin for its APIs: GithostURL without its
// /git, for the githost serves both on one host. "" while git is off.
func (s Settings) GithostAPIURL() string { return strings.TrimSuffix(s.GithostURL, "/git") }

// String is what a log line may say about the settings: never the secret.
func (s Settings) String() string {
	or := func(value string) string {
		if value == "" {
			return "null"
		}
		return value
	}
	return fmt.Sprintf("MirrorNodeSettings[clientId=%s, tokenUrl=%s, git=%t, artifacts=%t, images=%t, githostUrl=%s, "+
		"eventsUrl=%s, projectsUrl=%s, dataDir=%s, registryUrl=%s, goModulePrefix=%s, artifactsDir=%s, "+
		"artifactsMirrorMaxBytes=%d, imagesDir=%s, imagesMaxBytes=%d, bindAddress=%s, port=%d, syncParallelism=%d, "+
		"imagesBindAddress=%s, imagesPort=%d, inventoryInterval=%s]",
		s.ClientID, s.TokenURL, s.Git, s.Artifacts, s.Images, or(s.GithostURL),
		or(s.EventsURL), or(s.ProjectsURL), s.DataDir, or(s.RegistryURL), or(s.GoModulePrefix), s.ArtifactsDir,
		s.ArtifactsMirrorMaxBytes, s.ImagesDir, s.ImagesMaxBytes, s.BindAddress, s.Port, s.SyncParallelism,
		s.ImagesBindAddress, s.ImagesPort, s.InventoryInterval)
}

// parser keeps the first refusal; what it answers after that is of no use.
type parser struct {
	env Env
	err error
}

func (p *parser) refuse(err error) {
	if p.err == nil {
		p.err = err
	}
}

func (p *parser) optional(name, fallback string) string {
	if value := strings.TrimSpace(p.env(name)); value != "" {
		return value
	}
	return fallback
}

func (p *parser) flag(name string, fallback bool) bool {
	value := p.optional(name, strconv.FormatBool(fallback))
	switch strings.ToLower(value) {
	case "true":
		return true
	case "false":
		return false
	}
	p.refuse(invalid("%s must be true or false: %s", name, value))
	return false
}

func (p *parser) positive(name string, fallback int64, bits int) int64 {
	value := p.optional(name, "")
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, bits)
	if err != nil {
		p.refuse(invalid("%s is not a number: %s", name, value))
	} else if parsed < 1 {
		p.refuse(invalid("%s must be at least 1: %s", name, value))
	}
	return parsed
}

func (p *parser) port(name string, fallback int64) int {
	port := p.positive(name, fallback, 32)
	if port > 65535 {
		p.refuse(invalid("%s is not a port: %d", name, port))
	}
	return int(port)
}

var addressLike = regexp.MustCompile(`^[0-9A-Fa-f.:]+$`)

func (p *parser) address(name string) string {
	value := p.optional(name, DefaultBindAddress)
	if !addressLike.MatchString(value) {
		p.refuse(invalid("%s is not an IP address: %s", name, value))
	}
	return value
}

func overlap(a, b string) bool {
	wildcard := func(address string) bool { return address == "0.0.0.0" || address == "::" }
	return a == b || wildcard(a) || wildcard(b)
}

// modulePrefix is a module path as go checks it: a lower-case host name with a
// dot, then path elements.
var modulePrefix = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+(/[A-Za-z0-9._~-]+)*$`)

func (p *parser) goModulePrefix() string {
	value := p.optional(GoModulePrefix, "")
	if value == "" {
		return ""
	}
	value = strings.TrimRight(value, "/")
	if !modulePrefix.MatchString(value) {
		p.refuse(invalid("%s is not a Go module path such as qits.example.org: %s", GoModulePrefix, value))
	}
	return value
}

var (
	// notInURL is what java.net.URI refuses and url.Parse partly lets pass.
	notInURL  = regexp.MustCompile("[\\x00-\\x20\\x7f\"<>\\\\^`{|}]|%(?:[^0-9A-Fa-f]|.[^0-9A-Fa-f]|.?$)")
	hostLabel = `[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?`
	// urlHost is a host java.net.URI would name: a DNS name whose last label begins
	// with a letter (so no "_" anywhere), an IPv4 or a bracketed IPv6 address.
	urlHost = regexp.MustCompile(`^(?:(?:` + hostLabel + `\.)*[A-Za-z](?:[A-Za-z0-9-]*[A-Za-z0-9])?\.?` +
		`|\d{1,3}(?:\.\d{1,3}){3}|\[[0-9A-Fa-f:.]+\])$`)
	urlScheme = regexp.MustCompile(`^https?://`)
)

// url is value without its trailing slashes, so that every path is joined to it
// with exactly one. "" is a url that is not needed.
func (p *parser) url(name, value string) string {
	if value == "" {
		return ""
	}
	trimmed := strings.TrimRight(value, "/")
	if at := notInURL.FindStringIndex(trimmed); at != nil {
		p.refuse(invalid("%s is not a url: Illegal character at index %d: %s", name, at[0], trimmed))
		return ""
	}
	parsed, err := url.Parse(trimmed)
	host := ""
	if err == nil {
		host = strings.TrimSuffix(parsed.Host, ":"+parsed.Port())
		host = strings.TrimSuffix(host, ":")
	}
	if !urlScheme.MatchString(trimmed) || !urlHost.MatchString(host) {
		p.refuse(invalid("%s must be an http or https url with a host", name))
		return ""
	}
	return trimmed
}

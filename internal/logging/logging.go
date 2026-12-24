// Package logging is the daemon's one logger and the one rule about what never
// reaches it: the client secret, a token and an Authorization header are never
// logged. A value known to be secret is a Secret, which prints as Redacted
// however it is formatted. The handler is a second belt: it replaces every
// attribute whose key names a secret, and secret-shaped spans in free text.
// Copied from qits-system-runner-godaemon, without its log shipping.
package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

// Redacted is what a secret is printed as.
const Redacted = "<redacted>"

// Secret is a string that prints as Redacted under every fmt verb, in slog, in
// JSON and as a field of a struct that is printed. string(s) is the value.
type Secret string

// Format covers every verb, %#v, %x and %q among them.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, Redacted) }

// String never yields the secret.
func (Secret) String() string { return Redacted }

// LogValue never yields the secret.
func (Secret) LogValue() slog.Value { return slog.StringValue(Redacted) }

// MarshalText never yields the secret.
func (Secret) MarshalText() ([]byte, error) { return []byte(Redacted), nil }

// secretKeys are attribute keys, lowercased and without '-' and '_', whose
// value is always replaced.
var secretKeys = map[string]bool{
	"token": true, "accesstoken": true, "secret": true, "clientsecret": true,
	"bearer": true, "authorization": true, "password": true,
}

func secretKey(key string) bool {
	return secretKeys[strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(key))]
}

var (
	bearerLike = []*regexp.Regexp{
		regexp.MustCompile(`(?i)((?:bearer|basic)\s+)[A-Za-z0-9._~+/=-]{8,}`),
		regexp.MustCompile(`(?i)((?:client_secret|secret|token|password)=)[^&\s"']+`),
		regexp.MustCompile(`(?i)("(?:client_secret|secret|token|password|access_token)"\s*:\s*")[^"]*`),
	}
	jwt = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\b`)
)

// Redact removes secret-shaped spans from free text, such as git's stderr.
func Redact(text string) string {
	for _, re := range bearerLike {
		text = re.ReplaceAllString(text, "${1}"+Redacted)
	}
	return jwt.ReplaceAllString(text, Redacted)
}

type handler struct{ next slog.Handler }

func (h handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, Redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = redactAttr(a)
	}
	return handler{h.next.WithAttrs(clean)}
}

func (h handler) WithGroup(name string) slog.Handler { return handler{h.next.WithGroup(name)} }

func redactAttr(a slog.Attr) slog.Attr {
	if secretKey(a.Key) {
		return slog.String(a.Key, Redacted)
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Redact(v.String()))
	case slog.KindGroup:
		clean := make([]any, len(v.Group()))
		for i, g := range v.Group() {
			clean[i] = redactAttr(g)
		}
		return slog.Group(a.Key, clean...)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return slog.String(a.Key, Redact(err.Error()))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}

// New is the daemon's logger: text lines on w (stdout in the container, which
// `docker logs` keeps), redacting, at level.
func New(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(handler{slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})})
}

// Discard is a logger that writes nothing, for tests.
func Discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

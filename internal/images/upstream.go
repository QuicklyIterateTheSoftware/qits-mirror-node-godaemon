// Package images is the image cache: Server, the read-only registry API in front
// of the platform's registry for the node's builders, and RegistryUpstream, its way
// out. Java: ImageHttpServer, RegistryUpstream.
package images

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	maxRedirects = 5
	// RetryBudget is how long after its first attempt Send still starts another:
	// long enough to outlast a restart of the platform's gateway, which resets the
	// node's tunnel, and short enough to fail a build within a minute when the
	// upstream is really gone.
	RetryBudget  = 30 * time.Second
	firstBackoff = 500 * time.Millisecond
	maxBackoff   = 5 * time.Second
	headLimit    = 60 * time.Second
	idleLimit    = 60 * time.Second
	// mintLimit bounds one token request, its answer's body included.
	mintLimit = 30 * time.Second
	maxAnswer = 1 << 20
	// defaultLifetime is for a token without a usable expires_in, in seconds.
	defaultLifetime = 60
	// maxMargin is how long before expiry a token is given up, at most; a fifth of
	// its lifetime when that is less.
	maxMargin = 60
)

// Config is a RegistryUpstream's. What is zero gets the daemon's own value.
type Config struct {
	Client       *http.Client // stream.NewClient's
	ClientID     string
	ClientSecret logging.Secret
	Log          *slog.Logger

	// For tests.
	Limits    stream.Limits
	MintLimit time.Duration
	Budget    time.Duration
	Now       func() time.Time
	// Sleep waits between two attempts, or answers why it did not.
	Sleep func(ctx context.Context, d time.Duration) error
}

// RegistryUpstream asks the platform's registry, through the public edge. It
// answers the edge's Bearer challenge as any registry client does, with a token
// from the realm the challenge names, for the daemon's client id and secret as
// HTTP Basic. It is safe for many goroutines.
type RegistryUpstream struct {
	c Config

	mu sync.Mutex
	// tokens is by origin and not by scope: a token of another repository's scope
	// is answered 401 and replaced.
	tokens map[string]heldToken
}

type heldToken struct {
	value string
	until time.Time // without a monotonic part
}

// Refused is a failure that asking again would not change. Send does not retry
// it.
type Refused struct{ text string }

func (e *Refused) Error() string { return e.text }

func refused(format string, args ...any) error { return &Refused{fmt.Sprintf(format, args...)} }

// NewRegistryUpstream asks for nothing yet.
func NewRegistryUpstream(c Config) *RegistryUpstream {
	if c.Limits == (stream.Limits{}) {
		c.Limits = stream.Limits{Head: headLimit, Idle: idleLimit}
	}
	if c.MintLimit <= 0 {
		c.MintLimit = mintLimit
	}
	if c.Budget <= 0 {
		c.Budget = RetryBudget
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Sleep == nil {
		c.Sleep = sleep
	}
	return &RegistryUpstream{c: c, tokens: map[string]heldToken{}}
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Send asks for target with method (GET or HEAD) and header, and answers the
// final answer, whatever its status: logged in, redirects followed. The caller
// closes its body. The answer's Request must not be logged, its URL can carry a
// signature.
//
// An attempt that failed before an answer's headers were here, or that was
// answered 502, 503 or 504, is repeated for up to RetryBudget. Then the last
// answer or error is the caller's. A body that breaks off is not repeated: it is
// the caller's to read, and may have reached a client already.
//
// ctx covers the body too. When it ends, Send answers its error at once.
func (u *RegistryUpstream) Send(ctx context.Context, method, target string, header http.Header) (*http.Response, error) {
	first, err := url.Parse(target)
	if err != nil || first.Host == "" {
		return nil, refused("the registry's url cannot be asked")
	}
	started := u.c.Now()
	backoff := firstBackoff
	for attempt := 1; ; attempt++ {
		resp, err := u.exchange(ctx, method, first, header)
		var outcome string
		switch {
		case err == nil && !transient(resp.StatusCode):
			return resp, nil
		case err == nil:
			outcome = fmt.Sprintf("answered %d", resp.StatusCode)
		case ctx.Err() != nil:
			return nil, ctx.Err()
		default:
			var final *Refused
			if errors.As(err, &final) {
				return nil, err
			}
			outcome = "failed: " + err.Error()
		}
		elapsed := u.c.Now().Sub(started)
		if elapsed >= u.c.Budget {
			u.c.Log.Warn(fmt.Sprintf("%s %s, attempt %d, %s; giving up after %d ms",
				method, first.Hostname(), attempt, outcome, elapsed.Milliseconds()))
			return resp, err
		}
		delay := min(backoff, u.c.Budget-elapsed)
		u.c.Log.Info(fmt.Sprintf("%s %s, attempt %d, %s; retrying in %d ms",
			method, first.Hostname(), attempt, outcome, delay.Milliseconds()))
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err := u.c.Sleep(ctx, delay); err != nil {
			return nil, err
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// transient is a status that the next attempt may well not see: the edge, or a
// gateway without its backend.
func transient(status int) bool { return status == 502 || status == 503 || status == 504 }

// exchange is one attempt: with the token held, and once more with a new one
// when a challenge answers it.
func (u *RegistryUpstream) exchange(ctx context.Context, method string, target *url.URL, header http.Header) (*http.Response, error) {
	home := origin(target)
	token := u.held(home)
	resp, last, err := u.follow(ctx, method, target, header, token)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || last != home {
		return resp, err
	}
	params := bearerChallenge(resp.Header.Values("WWW-Authenticate"))
	if params == nil {
		return resp, nil
	}
	_ = resp.Body.Close()
	u.drop(home, token)
	if token, err = u.mint(ctx, home, params); err != nil {
		return nil, err
	}
	resp, _, err = u.follow(ctx, method, target, header, token)
	return resp, err
}

func (u *RegistryUpstream) held(home string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if t := u.tokens[home]; u.c.Now().Round(0).Before(t.until) {
		return t.value
	}
	return ""
}

func (u *RegistryUpstream) drop(home, token string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tokens[home].value == token {
		delete(u.tokens, home)
	}
}

// follow is one request and the redirects after it, and the origin that gave the
// final answer. Only target's own origin gets the token.
func (u *RegistryUpstream) follow(ctx context.Context, method string, target *url.URL, header http.Header, token string) (*http.Response, string, error) {
	home, at := origin(target), target
	for hop := 0; ; hop++ {
		req := (&http.Request{Method: method, URL: at, Host: at.Host, Header: header.Clone()}).WithContext(ctx)
		if req.Header == nil {
			req.Header = http.Header{}
		}
		if token != "" && origin(at) == home {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := stream.Do(u.c.Client, req, u.c.Limits)
		if err != nil {
			return nil, "", err
		}
		location := resp.Header.Get("Location")
		if !isRedirect(resp.StatusCode) || location == "" {
			return resp, origin(at), nil
		}
		_ = resp.Body.Close()
		if hop >= maxRedirects {
			return nil, "", refused("more than %d redirects from %s", maxRedirects, target.Hostname())
		}
		// url's own error quotes the location, and a blank in a query would be sent
		// as it is.
		next, err := url.Parse(location)
		if err != nil || strings.Contains(location, " ") {
			return nil, "", refused("a redirect to a malformed location from %s", at.Hostname())
		}
		// An absolute one is taken as it is: resolving would clean a signed path.
		if !next.IsAbs() {
			next = at.ResolveReference(next)
		}
		if next.Scheme != "http" && next.Scheme != "https" {
			return nil, "", refused("a redirect to a non-http location from %s", target.Hostname())
		}
		if next.Hostname() == "" {
			return nil, "", refused("a redirect to a malformed location from %s", at.Hostname())
		}
		at = next
	}
}

func isRedirect(status int) bool {
	switch status {
	case 301, 302, 303, 307, 308:
		return true
	}
	return false
}

// mint asks the challenge's realm for a token and holds it for home.
func (u *RegistryUpstream) mint(ctx context.Context, home string, params map[string]string) (string, error) {
	realm, err := url.Parse(params["realm"])
	if err != nil {
		return "", refused("the challenge from %s names a malformed realm", home)
	}
	if (realm.Scheme != "http" && realm.Scheme != "https") || realm.Hostname() == "" {
		return "", refused("the challenge from %s names a non-http realm", home)
	}
	for _, name := range []string{"service", "scope"} {
		if value := params[name]; value != "" {
			if realm.RawQuery != "" {
				realm.RawQuery += "&"
			}
			realm.RawQuery += name + "=" + url.QueryEscape(value)
		}
	}
	limited, cancel := context.WithTimeout(ctx, u.c.MintLimit)
	defer cancel()
	req := (&http.Request{Method: http.MethodGet, URL: realm, Host: realm.Host, Header: http.Header{}}).WithContext(limited)
	req.SetBasicAuth(u.c.ClientID, string(u.c.ClientSecret))
	req.Header.Set("Accept", "application/json")
	requestedAt := u.c.Now().Round(0)
	resp, err := stream.Do(u.c.Client, req, stream.Limits{})
	if err != nil {
		return "", fmt.Errorf("the token realm of %s did not answer: %w", home, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		text := fmt.Sprintf("the token realm of %s answered %d for %s", home, resp.StatusCode, u.c.ClientID)
		if transient(resp.StatusCode) {
			return "", errors.New(text)
		}
		return "", &Refused{text}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return "", fmt.Errorf("the answer of the token realm of %s broke off: %w", home, err)
	}
	var answer map[string]any
	if json.Unmarshal(body, &answer) != nil {
		return "", refused("the token realm of %s answered something not JSON", home)
	}
	token, _ := answer["token"].(string)
	if strings.TrimSpace(token) == "" {
		token, _ = answer["access_token"].(string)
	}
	if strings.TrimSpace(token) == "" {
		return "", refused("the token realm of %s answered without a token", home)
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", refused("the token realm of %s answered a token that no header can carry", home)
	}
	lifetime := int64(defaultLifetime)
	if seconds, ok := answer["expires_in"].(float64); ok && seconds >= 1 {
		// A year is as good as for ever, and keeps the sum below inside a Duration.
		lifetime = int64(min(seconds, 365*24*3600))
	}
	margin := min(maxMargin, lifetime/5)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.tokens[home] = heldToken{token, requestedAt.Add(time.Duration(lifetime-margin) * time.Second)}
	return token, nil
}

// origin is scheme, host and port, the default ports written out.
func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

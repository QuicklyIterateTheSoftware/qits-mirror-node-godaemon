// Package token is the daemon's access token: a client_credentials grant for its
// node-mirror client, held in memory only and minted again before it expires.
// Java: Bearer. The images part does not use it; it has a login of its own.
//
// The client authenticates with its id and secret in the form body, never with
// HTTP Basic: the request goes through the public edge, which takes a Basic
// Authorization header for a credential of its own.
package token

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

const (
	// maxMargin is how long before expiry a token is renewed, at most; a fifth of
	// its lifetime when that is less.
	maxMargin = 60
	// defaultLifetime is for an answer without expires_in, in seconds.
	defaultLifetime = 300
	// mintLimit bounds one token request, its answer's body included.
	mintLimit = 30 * time.Second
	maxAnswer = 1 << 20
)

// Config is who asks which token endpoint.
type Config struct {
	Client       *http.Client // stream.NewClient's
	URL          string
	ClientID     string
	ClientSecret logging.Secret
	Audience     string           // not sent when blank
	Now          func() time.Time // time.Now without its monotonic part when nil
}

// Source answers tokens. It is safe for many goroutines.
type Source struct {
	c Config

	mu        sync.Mutex
	token     string
	refreshAt time.Time
	running   *mint
}

// mint is one request to the token endpoint; its fields are set before done is
// closed.
type mint struct {
	done  chan struct{}
	token string
	err   error
}

// New asks for nothing yet.
func New(c Config) *Source {
	if c.Now == nil {
		// The monotonic clock stands still while a laptop sleeps, a token's life does not.
		c.Now = func() time.Time { return time.Now().Round(0) }
	}
	return &Source{c: c}
}

// Token is a token that is not about to expire: the held one, or a new one. All
// who ask meanwhile share one request and its outcome. A ctx that ends takes only
// its own caller out of the wait.
func (s *Source) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.token != "" && s.c.Now().Before(s.refreshAt) {
		defer s.mu.Unlock()
		return s.token, nil
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return "", err
	}
	m := s.running
	if m == nil {
		m = &mint{done: make(chan struct{})}
		s.running = m
		go s.run(m)
	}
	s.mu.Unlock()
	select {
	case <-m.done:
		return m.token, m.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Drop forgets refused, a token a service answered 401 to, so that the next
// Token asks for a new one. When another caller has replaced it already, the
// replacement stays.
func (s *Source) Drop(refused string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == refused {
		s.token = ""
	}
}

func (s *Source) run(m *mint) {
	var refreshAt time.Time
	m.token, refreshAt, m.err = s.mint()
	s.mu.Lock()
	if m.err == nil {
		s.token, s.refreshAt = m.token, refreshAt
	}
	s.running = nil
	s.mu.Unlock()
	close(m.done)
}

func (s *Source) mint() (string, time.Time, error) {
	form := "grant_type=client_credentials&client_id=" + url.QueryEscape(s.c.ClientID) +
		"&client_secret=" + url.QueryEscape(string(s.c.ClientSecret))
	if strings.TrimSpace(s.c.Audience) != "" {
		form += "&audience=" + url.QueryEscape(s.c.Audience)
	}
	ctx, cancel := context.WithTimeout(context.Background(), mintLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.c.URL, strings.NewReader(form))
	if err != nil {
		return "", time.Time{}, errors.New("the token endpoint's url cannot be asked")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	requestedAt := s.c.Now()
	resp, err := stream.Do(s.c.Client, req, stream.Limits{})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("the token endpoint did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Only the status is told of a refusal: the body can echo the request.
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("the token endpoint answered %d for %s", resp.StatusCode, s.c.ClientID)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("the token endpoint's answer broke off: %w", err)
	}
	var answer struct {
		AccessToken string       `json:"access_token"`
		ExpiresIn   *json.Number `json:"expires_in"`
	}
	if json.Unmarshal(body, &answer) != nil {
		// The decoder's own error can quote the body.
		return "", time.Time{}, errors.New("the token endpoint answered something that is not JSON")
	}
	if strings.TrimSpace(answer.AccessToken) == "" {
		return "", time.Time{}, errors.New("the token endpoint answered without an access_token")
	}
	lifetime := int64(defaultLifetime)
	if answer.ExpiresIn != nil {
		seconds, err := answer.ExpiresIn.Float64()
		if err != nil {
			return "", time.Time{}, errors.New("the token endpoint answered an expires_in that is no number")
		}
		// A year is as good as for ever, and keeps the sum below inside a Duration.
		lifetime = int64(min(max(seconds, 0), 365*24*3600))
	}
	margin := min(maxMargin, lifetime/5)
	return answer.AccessToken, requestedAt.Add(time.Duration(lifetime-margin) * time.Second), nil
}

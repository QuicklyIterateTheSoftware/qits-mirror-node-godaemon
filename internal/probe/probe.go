// Package probe is `qits-mirror-node probe`, the image's HEALTHCHECK: it asks
// this container's own server for /live. Liveness and not readiness: the parts
// are ready independently, and the runner asks for each itself. Java: Probe.
package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
)

// The exit codes, docker's healthy and unhealthy.
const (
	Live    = 0
	NotLive = 1
)

const (
	connectLimit = 3 * time.Second
	readLimit    = 5 * time.Second
)

// Run prints one line, the status and what the server said, or why there was no
// answer, and answers the exit code. env needs none of the credentials.
func Run(env settings.Env, out io.Writer) int {
	host, port, err := settings.ProbeAddress(env)
	if err != nil {
		_, _ = fmt.Fprintln(out, err)
		return NotLive
	}
	address := host + ":" + strconv.Itoa(port)
	status, text, err := ask("http://"+address+"/live", readLimit)
	if err != nil {
		_, _ = fmt.Fprintf(out, "no answer from %s: %v\n", address, err)
		return NotLive
	}
	_, _ = fmt.Fprintln(out, status, text)
	if status != http.StatusOK {
		return NotLive
	}
	return Live
}

func ask(address string, limit time.Duration) (int, string, error) {
	client := &http.Client{Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: connectLimit}).DialContext,
		ResponseHeaderTimeout: limit,
		DisableKeepAlives:     true,
	}}
	ctx, cancel := context.WithTimeout(context.Background(), connectLimit+limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		var withURL *url.Error
		if errors.As(err, &withURL) {
			err = withURL.Err
		}
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	return resp.StatusCode, strings.TrimSpace(string(body)), err
}

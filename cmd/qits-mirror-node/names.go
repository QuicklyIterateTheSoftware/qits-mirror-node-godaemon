package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

const resolvConf = "/etc/resolv.conf"

// checkNames is an error when the container was started before its machine had a
// name server (qits-5201). Docker copies the machine's resolv.conf in only when
// the container starts, so names would stay unknown until it starts again.
func checkNames(ctx context.Context, conf, platform string) error {
	text, err := os.ReadFile(conf)
	if err != nil && !os.IsNotExist(err) {
		return nil
	}
	for line := range strings.Lines(string(text)) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "nameserver" {
			return nil
		}
	}
	at, err := url.Parse(platform)
	if err != nil {
		return nil // the settings have checked it
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// An address, or a name of the hosts file, needs no server.
	if _, err := net.DefaultResolver.LookupHost(ctx, at.Hostname()); err != nil && ctx.Err() != context.Canceled {
		return fmt.Errorf("%s names no server and %s is not found; a new start of the container copies the machine's file again", conf, at.Hostname())
	}
	return nil
}

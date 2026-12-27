// Command qits-mirror-node is the node mirror: one static binary in the
// qits/qits-mirror-node-go image, which the system runner starts on a build node
// with its settings in QITS_MIRROR_NODE_*.
//
//	qits-mirror-node            the mirror, until SIGTERM
//	qits-mirror-node probe      the image's HEALTHCHECK
//	qits-mirror-node --version  "qits-mirror-node <version>"
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/app"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/names"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/probe"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
)

// The exit codes, the Java daemon's.
const (
	ok            = 0
	cannotListen  = 1 // docker's restart policy tries again
	noNames       = 1 // as cannotListen; a new start brings a new resolv.conf
	misconfigured = 2 // a setting or a directory
)

// memoryLimit is what Go's collector tries to stay below. The container has
// 512 MiB for the daemon and all its git children together. Measured under load
// (qits-5049): the usual peak is just above it at no cost in CPU time. With 350 MB
// really in use the collector takes about half a core, and everything is served.
const memoryLimit = 160 << 20

// nameWatch is how the name servers are checked, at the start and while the mirror
// runs. A variable for the tests; run adds the platform's host.
var nameWatch = names.Watch{Check: names.Check{File: "/etc/resolv.conf"}}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, env settings.Env, out io.Writer) int {
	if len(args) == 1 && args[0] == "--version" {
		_, _ = fmt.Fprintln(out, buildinfo.Name, buildinfo.Version)
		return ok
	}
	if len(args) > 0 && args[0] == "probe" {
		return probe.Run(env, out)
	}
	log := logging.New(out, slog.LevelInfo)
	s, err := settings.Parse(env)
	if err != nil {
		log.Error(fmt.Sprintf("%s cannot start: %v. Exiting.", buildinfo.Name, err))
		return misconfigured
	}
	watch := nameWatch
	if at, err := url.Parse(s.TokenURL); err == nil { // the settings have checked it
		watch.Check.Platform = at.Hostname()
	}
	if err := watch.Check.Run(ctx); err != nil {
		log.Error(fmt.Sprintf("%s cannot start: %v. Exiting.", buildinfo.Name, err))
		return noNames
	}
	if env("GOMEMLIMIT") == "" { // else the runtime has taken that one
		debug.SetMemoryLimit(memoryLimit)
	}
	mirror, err := app.New(s, watch, log)
	if err != nil {
		log.Error(fmt.Sprintf("%s cannot start: %v. Exiting.", buildinfo.Name, err))
		return misconfigured
	}
	if err := mirror.Listen(); err != nil {
		log.Error(fmt.Sprintf("%s %v. Exiting.", buildinfo.Name, err))
		return cannotListen
	}
	if err := mirror.Run(ctx); err != nil {
		log.Error(fmt.Sprintf("%s: %v. Exiting.", buildinfo.Name, err))
		return cannotListen // or noNames, which is the same
	}
	log.Info(buildinfo.Name + " stopped")
	return ok
}

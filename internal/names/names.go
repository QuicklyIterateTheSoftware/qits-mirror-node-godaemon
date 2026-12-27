// Package names tells whether the container's name servers are any good
// (qits-5201, qits-5449). Docker copies the machine's resolv.conf in only when the
// container starts. A machine that had no network then, or that has moved to
// another one since, leaves the mirror without names until it starts again. So the
// daemon ends when no server answers, and docker's restart brings the new file.
//
// Check looks once, at the start of the daemon. Watch looks again and again while
// it runs.
package names

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"
)

const (
	// Limit is for a whole check. A start that fails must take less than 10 s:
	// docker lengthens its pauses only after a container that ran for less.
	Limit = 5 * time.Second

	dnsPort    = 53
	maxServers = 3 // Go's resolver asks no more
)

// Check is one look at the name servers. Port and Limit are the usual ones when
// they are 0.
type Check struct {
	File     string // the resolv.conf, read anew by every Run
	Platform string // the platform's host
	Port     uint16
	Limit    time.Duration
}

// Run is nil as soon as one named server answers, whatever it answers, or the
// platform's host is found: an address, or a name of the hosts file, needs no
// server. The question is the root's, because the platform may answer for its own
// zone, and an outage of the platform must not look like a dead server.
//
// It is nil too when ctx has ended or the file cannot be read: neither says
// anything about the servers.
func (c Check) Run(ctx context.Context) error {
	text, err := os.ReadFile(c.File)
	if err != nil && !os.IsNotExist(err) {
		return nil
	}
	servers := named(string(text))
	within, cancel := context.WithTimeout(ctx, cmp.Or(c.Limit, Limit))
	defer cancel()
	// Room for all, so that nobody waits for a check that has ended. Go's lookup
	// does not notice the cancel, but it ends at the limit.
	good := make(chan bool, len(servers)+1)
	for _, server := range servers {
		go func() { good <- answers(within, netip.AddrPortFrom(server, cmp.Or(c.Port, dnsPort))) }()
	}
	go func() {
		_, err := net.DefaultResolver.LookupHost(within, c.Platform)
		good <- err == nil
	}()
	for range cap(good) {
		select {
		case yes := <-good:
			if yes {
				return nil
			}
		case <-within.Done():
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	const remedy = "a new start of the container copies the machine's file again"
	if len(servers) == 0 {
		return fmt.Errorf("%s names no server and %s is not found; %s", c.File, c.Platform, remedy)
	}
	return fmt.Errorf("no server of %s answers (%s) and %s is not found; %s", c.File, list(servers), c.Platform, remedy)
}

// named are the servers that Go's resolver would ask: it ignores what is no address.
func named(conf string) []netip.Addr {
	var servers []netip.Addr
	for line := range strings.Lines(conf) {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" || len(servers) == maxServers {
			continue
		}
		if server, err := netip.ParseAddr(f[1]); err == nil {
			servers = append(servers, server)
		}
	}
	return servers
}

func list(servers []netip.Addr) string {
	var out []string
	for _, server := range servers {
		out = append(out, server.String())
	}
	return strings.Join(out, ", ")
}

// answers asks the server for the root's name servers. An error such as "connection
// refused" is no answer.
func answers(ctx context.Context, server netip.AddrPort) bool {
	c, err := net.Dial("udp", server.String())
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	defer context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })()
	id := uint16(rand.Uint32())
	query := binary.BigEndian.AppendUint16(nil, id)
	query = append(query,
		1, 0, // recursion desired
		0, 1, 0, 0, 0, 0, 0, 0, // one question
		0,    // the root
		0, 2, // NS
		0, 1) // IN
	if _, err := c.Write(query); err != nil {
		return false
	}
	reply := make([]byte, 512)
	for {
		n, err := c.Read(reply)
		if err != nil {
			return false
		}
		if n >= 2 && binary.BigEndian.Uint16(reply) == id {
			return true
		}
	}
}

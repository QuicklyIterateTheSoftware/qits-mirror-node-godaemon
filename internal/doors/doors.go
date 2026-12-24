// Package doors answers /live and the readiness doors, the same on whichever
// listener serves them. Java: GitHttpServer.doors.
package doors

import (
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// Readiness answers why a part is not ready, and "" when it is. It is asked on
// every request to a readiness door, by many goroutines.
type Readiness func() string

// Parts are the parts' readinesses; nil is a part that is off.
type Parts struct {
	Git, Artifacts, Images Readiness
}

// Serve answers r when it is for one of the doors, and is false otherwise.
//
// /live says only that the server answers. /ready is every part that is on,
// /ready/<part> that part alone, 503 while it is off.
func (p Parts) Serve(w http.ResponseWriter, r *http.Request) bool {
	path := stream.RawTarget(r).Path
	if path != "/live" && path != "/ready" && !strings.HasPrefix(path, "/ready/") {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		stream.Plain(w, r, http.StatusMethodNotAllowed, "GET "+path+"\n")
		return true
	}
	switch path {
	case "/live":
		stream.Plain(w, r, http.StatusOK, "live\n")
	case "/ready":
		answer(w, r, p.whyNot())
	case "/ready/git":
		part(w, r, "git", p.Git)
	case "/ready/artifacts":
		part(w, r, "artifacts", p.Artifacts)
	case "/ready/images":
		part(w, r, "images", p.Images)
	default:
		stream.Plain(w, r, http.StatusNotFound, "/ready, /ready/git, /ready/artifacts or /ready/images\n")
	}
	return true
}

// whyNot is every reason of the parts that are on, "" when there is none. The
// part is named only when more than one is on.
func (p Parts) whyNot() string {
	parts := []struct {
		name  string
		ready Readiness
	}{{"git", p.Git}, {"artifacts", p.Artifacts}, {"images", p.Images}}
	on := 0
	for _, part := range parts {
		if part.ready != nil {
			on++
		}
	}
	var reasons []string
	for _, part := range parts {
		if part.ready == nil {
			continue
		}
		why := part.ready()
		if why != "" && on > 1 {
			why = part.name + ": " + why
		}
		if why != "" {
			reasons = append(reasons, why)
		}
	}
	return strings.Join(reasons, "; ")
}

func part(w http.ResponseWriter, r *http.Request, name string, ready Readiness) {
	if ready == nil {
		stream.Plain(w, r, http.StatusServiceUnavailable, "the "+name+" part of this mirror is off\n")
		return
	}
	answer(w, r, ready())
}

func answer(w http.ResponseWriter, r *http.Request, whyNot string) {
	if whyNot == "" {
		stream.Plain(w, r, http.StatusOK, "ready\n")
	} else {
		stream.Plain(w, r, http.StatusServiceUnavailable, "not ready: "+whyNot+"\n")
	}
}

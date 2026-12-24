package doors

import (
	"net/http/httptest"
	"testing"
)

func ready() string { return "" }

func because(why string) Readiness { return func() string { return why } }

func ask(p Parts, method, target string) (served bool, status int, body, contentType string) {
	w := httptest.NewRecorder()
	served = p.Serve(w, httptest.NewRequest(method, target, nil))
	return served, w.Code, w.Body.String(), w.Header().Get("Content-Type")
}

func TestTheDoorsAnswerWordForWord(t *testing.T) {
	git, all := Parts{Git: ready}, Parts{Git: ready, Artifacts: ready, Images: ready}
	const other = "/ready, /ready/git, /ready/artifacts or /ready/images\n"
	for _, c := range []struct {
		name, method, path string
		parts              Parts
		status             int
		body               string
	}{
		{"live with nothing on", "GET", "/live", Parts{}, 200, "live\n"},
		{"live while nothing is ready", "GET", "/live", Parts{Git: because("x")}, 200, "live\n"},
		{"live with a query", "GET", "/live?x=1", git, 200, "live\n"},
		{"live is read only", "POST", "/live", git, 405, "GET /live\n"},
		{"ready", "GET", "/ready", all, 200, "ready\n"},
		{"ready is read only", "PUT", "/ready", git, 405, "GET /ready\n"},
		{"a part is read only", "DELETE", "/ready/git", git, 405, "GET /ready/git\n"},
		{"one part on is not named", "GET", "/ready", Parts{Artifacts: because("no token yet")}, 503, "not ready: no token yet\n"},
		{"two parts on are named", "GET", "/ready", Parts{Git: ready, Artifacts: because("no token yet")}, 503,
			"not ready: artifacts: no token yet\n"},
		{"every reason is told", "GET", "/ready", Parts{Git: because("a"), Artifacts: because("b"), Images: because("c")}, 503,
			"not ready: git: a; artifacts: b; images: c\n"},
		{"a part ready while another is not", "GET", "/ready/git", Parts{Git: ready, Images: because("c")}, 200, "ready\n"},
		{"a part not ready", "GET", "/ready/images", Parts{Images: because("c")}, 503, "not ready: c\n"},
		{"git off", "GET", "/ready/git", Parts{Images: ready}, 503, "the git part of this mirror is off\n"},
		{"artifacts off", "GET", "/ready/artifacts", git, 503, "the artifacts part of this mirror is off\n"},
		{"images off", "GET", "/ready/images", git, 503, "the images part of this mirror is off\n"},
		{"no such part", "GET", "/ready/npm", git, 404, other},
		{"no part named", "GET", "/ready/", git, 404, other},
		{"an encoded name is another name", "GET", "/ready/gi%74", git, 404, other},
	} {
		served, status, body, contentType := ask(c.parts, c.method, c.path)
		if !served || status != c.status || body != c.body || contentType != "text/plain; charset=utf-8" {
			t.Errorf("%s: %t %d %q %q", c.name, served, status, body, contentType)
		}
		if c.method == "GET" {
			if _, status, body, _ := ask(c.parts, "HEAD", c.path); status != c.status || body != "" {
				t.Errorf("HEAD, %s: %d %q", c.name, status, body)
			}
		}
	}
}

func TestEveryOtherPathIsLeftToTheCaller(t *testing.T) {
	for _, path := range []string{"/", "/readyz", "/live/", "/lives", "/v2/", "//live", "/git/ready", "/%6Cive"} {
		if served, _, _, _ := ask(Parts{Git: ready}, "GET", path); served {
			t.Error(path)
		}
	}
}

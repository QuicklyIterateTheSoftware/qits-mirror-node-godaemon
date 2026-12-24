package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const (
	projectID = "00000000-0000-4000-8000-000000000001"
	otherID   = "00000000-0000-4000-8000-000000000002"
	slug      = "contract"

	projectsPath = "/projects/api/projects"
	patience     = 20 * time.Second
)

type answer struct {
	status int
	body   string
}

// stand is qits-idp, qits-projects and the githost on one port. The n-th token
// is "token-<n>", the first one token-0.
type stand struct {
	t       *testing.T
	url     string
	client  *http.Client
	log     *lines
	minted  atomic.Int32
	mu      sync.Mutex
	asked   []string // path and Authorization header
	answers map[string]answer
	// next are answers given once each, before answers.
	next map[string][]answer
	// special takes a path over completely.
	special map[string]http.HandlerFunc
}

// lines is what was logged.
type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lines) has(part string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.text.String(), part)
}

func newStand(t *testing.T) *stand {
	s := &stand{t: t, log: &lines{}, answers: map[string]answer{}, next: map[string][]answer{}, special: map[string]http.HandlerFunc{}}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	s.url = server.URL
	s.client = stream.NewClient(stream.ConnectLimit)
	t.Cleanup(s.client.CloseIdleConnections)
	return s
}

func (s *stand) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		_, _ = fmt.Fprintf(w, `{"access_token":"token-%d","expires_in":3600}`, s.minted.Add(1)-1)
		return
	}
	path := r.URL.EscapedPath()
	s.mu.Lock()
	s.asked = append(s.asked, path+" "+r.Header.Get("Authorization"))
	a, ok := s.answers[path]
	if !ok {
		a = answer{404, "{}"}
	}
	if queue := s.next[path]; len(queue) > 0 {
		a, s.next[path] = queue[0], queue[1:]
	}
	special := s.special[path]
	s.mu.Unlock()
	if special != nil {
		special(w, r)
		return
	}
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

func (s *stand) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

func (s *stand) answer(path string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[path] = answer{status, body}
}

func (s *stand) directory() *Directory {
	log := logging.New(s.log, slog.LevelInfo)
	tokens := token.New(token.Config{Client: s.client, URL: s.url + "/token", ClientID: "id", ClientSecret: "s3cret"})
	return NewDirectory(Config{Client: s.client, ProjectsURL: s.url, GithostURL: s.url, Tokens: tokens, Log: log})
}

func (s *stand) list() *Catalog {
	s.t.Helper()
	c, err := s.directory().List(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

// fails expects no catalog at all, and an error whose text ends with want.
func (s *stand) fails(want string) {
	s.t.Helper()
	c, err := s.directory().List(s.t.Context())
	if err == nil || c != nil {
		s.t.Fatalf("a listing was answered: %+v", c)
	}
	if !strings.HasSuffix(err.Error(), want) {
		s.t.Fatalf("%q does not end with %q", err, want)
	}
}

func (s *stand) oneProject() { s.answer(projectsPath, 200, entries(project(projectID, slug))) }

func (s *stand) rows(of string, rows ...string) {
	s.answer(repositoriesPath(of), 200, entries(rows...))
}

func repositoriesPath(project string) string {
	return "/githost/api/projects/" + project + "/repositories"
}

func entries(rows ...string) string { return `{"entries":[` + strings.Join(rows, ",") + `]}` }

// quoted is null for "".
func quoted(s string) string {
	if s == "" {
		return "null"
	}
	return strconv.Quote(s)
}

func project(id, slug string) string {
	return `{"project":{"id":"` + id + `","slug":` + quoted(slug) + `}}`
}

func row(id, projectSlug, name string) string {
	return `{"repository":{"id":"` + id + `","projectSlug":` + quoted(projectSlug) + `,"name":` + quoted(name) + `},"declared":true}`
}

func wantRepos(t *testing.T, got []Repo, want ...Repo) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func wantAddress(t *testing.T, c *Catalog, project, name string, want Repo) {
	t.Helper()
	if got, ok := c.ByAddress(project, name); got != want || ok != (want != Repo{}) {
		t.Fatalf("%s/%s is %v %v, want %v", project, name, got, ok, want)
	}
}

func wantRemovable(t *testing.T, c *Catalog, project, name string, want bool) {
	t.Helper()
	if c.Removable(project, name) != want {
		t.Fatalf("removable(%s, %s) is %v", project, name, !want)
	}
}

// The tests down to "The new ones" are ProjectsDirectoryTest's, one for one.

// Java: everyRowOfEveryProjectIsReadFromTheGithostWithTheBearer
func TestEveryRowOfEveryProjectIsReadFromTheGithostWithTheBearer(t *testing.T) {
	s := newStand(t)
	s.answer(projectsPath, 200, entries(project(projectID, slug), project(otherID, "")))
	s.answer(repositoriesPath(slug), 200, `{"repositories":[],"entries":[`+row("r-1", slug, "contract-service")+","+
		row("r-2", "", "contract-qits")+`],"wrapper":null}`)
	s.rows(otherID, row("r-3", "", "other-service"))

	c := s.list()

	wantRepos(t, c.All(), Repo{"r-1", projectID, "contract-service"}, Repo{"r-2", projectID, "contract-qits"},
		Repo{"r-3", otherID, "other-service"})
	wantAddress(t, c, slug, "contract-service", Repo{"r-1", projectID, "contract-service"})
	want := []string{projectsPath + " Bearer token-0", repositoriesPath(slug) + " Bearer token-0",
		repositoriesPath(otherID) + " Bearer token-0"}
	if got := s.requests(); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if !s.log.has("1 repositories of project contract carry no projectSlug or another one; held under it all the same: contract-qits") {
		t.Error("the row without a slug is not told of")
	}
}

// Java: aRowTheMirrorCannotHoldIsSkippedAndTheRestAreKept
func TestARowTheMirrorCannotHoldIsSkippedAndTheRestAreKept(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug, row("r-1", slug, "../escape"), row("r-2", slug, ""), row("", slug, "no-id"), `{"declared":true}`,
		`"not an object"`, row("r-4", slug, "bare.git"), row("r-5", slug, "kept"))
	c := s.list()
	wantRepos(t, c.All(), Repo{"r-5", projectID, "kept"})
	wantRemovable(t, c, projectID, "no-id", false)
}

// Java: aWholeListingMarksWhatItNoLongerNamesRemovable
func TestAWholeListingMarksWhatItNoLongerNamesRemovable(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug, row("r-1", slug, "kept"))
	c := s.list()
	wantRemovable(t, c, projectID, "kept", false)
	wantRemovable(t, c, projectID, "deleted", true)
	wantRemovable(t, c, otherID, "anything", true)
}

// Java: aSkippedProjectRowKeepsEveryProjectTheListingDoesNotName
func TestASkippedProjectRowKeepsEveryProjectTheListingDoesNotName(t *testing.T) {
	s := newStand(t)
	s.answer(projectsPath, 200, entries(project("a/b", "odd"), project(projectID, slug)))
	s.rows(slug, row("r-1", slug, "kept"))
	c := s.list()
	wantRemovable(t, c, projectID, "deleted", true)
	wantRemovable(t, c, otherID, "anything", false)
}

// Java: aProjectIdThatIsNoPathSegmentIsNotAskedFor
func TestAProjectIdThatIsNoPathSegmentIsNotAskedFor(t *testing.T) {
	s := newStand(t)
	s.answer(projectsPath, 200, entries(project("a/b", "odd"), project(projectID, "../x")))
	s.rows(projectID)
	c := s.list()
	if c.Size() != 0 || len(s.requests()) != 2 {
		t.Fatal(c.All(), s.requests())
	}
	wantAddress(t, c, "../x", "anything", Repo{})
}

// Java: twoRepositoriesOfOneNameInTwoProjectsAreHeldApart
func TestTwoRepositoriesOfOneNameInTwoProjectsAreHeldApart(t *testing.T) {
	s := newStand(t)
	s.answer(projectsPath, 200, entries(project(projectID, slug), project(otherID, "other")))
	s.rows(slug, row("r-1", slug, "service"))
	s.rows("other", row("r-2", "other", "service"))
	c := s.list()
	one, two := Repo{"r-1", projectID, "service"}, Repo{"r-2", otherID, "service"}
	wantRepos(t, c.All(), one, two)
	wantAddress(t, c, slug, "service", one)
	wantAddress(t, c, projectID, "service", one)
	wantAddress(t, c, "other", "service", two)
	wantAddress(t, c, otherID, "service", two)
	if one.RelativePath() != projectID+"/service.git" {
		t.Error("the directory on disk stays the id's:", one.RelativePath())
	}
	wantRemovable(t, c, projectID, "deleted", true)
	wantRemovable(t, c, otherID, "deleted", true)
}

// Java: aRowWithoutASlugIsHeldUnderTheProjectAskedFor
func TestARowWithoutASlugIsHeldUnderTheProjectAskedFor(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug, row("r-1", "", "service"))
	c := s.list()
	wantAddress(t, c, slug, "service", Repo{"r-1", projectID, "service"})
	wantRemovable(t, c, projectID, "service", false)
}

// Java: aRowOfAProjectTheMirrorDoesNotKnowIsHeldUnderTheProjectAskedFor
func TestARowOfAProjectTheMirrorDoesNotKnowIsHeldUnderTheProjectAskedFor(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug, row("r-1", "nobody", "service"))
	c := s.list()
	wantRepos(t, c.All(), Repo{"r-1", projectID, "service"})
	wantAddress(t, c, "nobody", "service", Repo{})
}

// Java: aSlugTheGithostDoesNotHoldCostsNoRepository
func TestASlugTheGithostDoesNotHoldCostsNoRepository(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug)
	s.rows(projectID, row("r-1", "", "service"))
	c := s.list()
	wantAddress(t, c, slug, "service", Repo{"r-1", projectID, "service"})
	wantRemovable(t, c, projectID, "service", false)
	if !s.log.has("the githost lists nothing for project contract but 1 repositories for its id " + projectID + "; using those") {
		t.Error("the second question is not told of")
	}
}

// Java: aSlugAnsweredEmptyAndAnIdThatFailsFailTheListing
func TestASlugAnsweredEmptyAndAnIdThatFailsFailTheListing(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug)
	s.answer(repositoriesPath(projectID), 503, "down")
	s.fails(" answered 503")
}

// Java: theGithostsPreviousRecordingReadsAsItsPresentOne. The two files are the
// golden masters of qits-githost-golden-masters 2026.1224.31924, of a project
// asked for by its id and by its slug.
func TestTheGithostsPreviousRecordingReadsAsItsPresentOne(t *testing.T) {
	read := func(file string) []Repo {
		body, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		s := newStand(t)
		s.oneProject()
		s.answer(repositoriesPath(slug), 200, string(body))
		c := s.list()
		wantRemovable(t, c, projectID, "deleted", true)
		return c.All()
	}
	before := read("repositories-by-id.json")
	var names []string
	for _, r := range before {
		names = append(names, r.Name)
	}
	if !slices.Equal(names, []string{"contract-old-service", "contract-qits", "qits-ci-service"}) {
		t.Fatal(names)
	}
	wantRepos(t, read("repositories-by-slug.json"), before...)
}

// Java: noProjectsIsAnEmptyCatalogAndTheGithostIsNotAsked. New: nothing is
// removable then; Java would have removed every mirror of the node.
func TestNoProjectsIsAnEmptyCatalogAndTheGithostIsNotAsked(t *testing.T) {
	s := newStand(t)
	s.answer(projectsPath, 200, entries())
	c := s.list()
	if c.Size() != 0 || !slices.Equal(s.requests(), []string{projectsPath + " Bearer token-0"}) {
		t.Fatal(c.All(), s.requests())
	}
	wantRemovable(t, c, projectID, "anything", false)
}

// Java: aProjectWithNoRepositoriesAddsNone. New: nothing of it is removable, and
// the projects listing stays whole; Java would have removed its mirrors.
func TestAProjectWithNoRepositoriesAddsNone(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.answer(repositoriesPath(slug), 200, `{"repositories":[],"entries":[],"wrapper":null}`)
	s.answer(repositoriesPath(projectID), 200, `{"repositories":[],"entries":[],"wrapper":null}`)
	c := s.list()
	wantRepos(t, c.All())
	wantRemovable(t, c, projectID, "deleted", false)
	wantRemovable(t, c, otherID, "anything", true)
	if len(s.requests()) != 3 || !s.log.has("the githost lists no repository for project "+projectID+"; no mirror of it is removed") {
		t.Error(s.requests())
	}
}

// Java: aGithostThatIsDownFailsTheListing
func TestAGithostThatIsDownFailsTheListing(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	_ = l.Close()
	s := newStand(t)
	s.oneProject()
	d := s.directory()
	d.c.GithostURL = closed
	if c, err := d.List(t.Context()); err == nil || c != nil {
		t.Fatal(c)
	}
}

// Java: anErrorStatusFromTheGithostFailsTheListing
func TestAnErrorStatusFromTheGithostFailsTheListing(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.answer(repositoriesPath(slug), 503, "down")
	s.fails(s.url + repositoriesPath(slug) + " answered 503")
}

// Java: anUnknownProjectAtTheGithostFailsTheListing
func TestAnUnknownProjectAtTheGithostFailsTheListing(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.fails(" answered 404")
}

// Java: aRefusedTokenIsMintedAgainOnceAndThenBelieved
func TestARefusedTokenIsMintedAgainOnceAndThenBelieved(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.next[repositoriesPath(slug)] = []answer{{401, "{}"}, {200, entries(row("r-1", slug, "a"))}}
	if c := s.list(); c.Size() != 1 {
		t.Fatal(c.All())
	}
	if asked := s.requests(); s.minted.Load() != 2 || asked[len(asked)-1] != repositoriesPath(slug)+" Bearer token-1" {
		t.Fatal(s.minted.Load(), asked)
	}
	s.answer(repositoriesPath(slug), 401, "{}")
	before := len(s.requests())
	s.fails(" answered 401")
	if got := len(s.requests()) - before; got != 3 {
		t.Fatalf("%d requests, want the projects and the githost twice", got)
	}
}

// Java: anAnswerThatIsNotJsonFailsTheListing
func TestAnAnswerThatIsNotJSONFailsTheListing(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.answer(repositoriesPath(slug), 200, "not json")
	s.fails("answered something that is not a JSON object")
}

// Java: anAnswerWithoutEntriesFailsTheListing
func TestAnAnswerWithoutEntriesFailsTheListing(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.answer(repositoriesPath(slug), 200, `{"repositories":[]}`)
	s.fails("the answer carries no entries array")
}

// Java: aProjectListingThatFailsAsksTheGithostNothing
func TestAProjectListingThatFailsAsksTheGithostNothing(t *testing.T) {
	s := newStand(t)
	s.answer(projectsPath, 500, "{}")
	s.fails(" answered 500")
	if len(s.requests()) != 1 {
		t.Fatal(s.requests())
	}
}

// The new ones: every way an answer can be wrong, at each of the three
// questions the listing asks.

func TestAnAnswerThatIsNotOneWholeListingFails(t *testing.T) {
	good := row("r-1", slug, "kept")
	bodies := map[string]string{
		"empty body":          "",
		"null":                "null",
		"an array":            "[" + good + "]",
		"a string":            `"entries"`,
		"cut off":             `{"entries":[` + good,
		"cut off after a row": `{"entries":[` + good + `]`,
		"text after it":       entries(good) + "x",
		"two objects":         entries(good) + entries(),
		"no entries":          "{}",
		"entries null":        `{"entries":null}`,
		"entries an object":   `{"entries":{}}`,
		"entries a string":    `{"entries":""}`,
		"entries a number":    `{"entries":0}`,
		"entries spelt big":   `{"Entries":[]}`,
	}
	questions := map[string]func(*stand, string){
		"projects": func(s *stand, body string) { s.answer(projectsPath, 200, body) },
		"slug": func(s *stand, body string) {
			s.oneProject()
			s.answer(repositoriesPath(slug), 200, body)
		},
		"id": func(s *stand, body string) {
			s.oneProject()
			s.rows(slug)
			s.answer(repositoriesPath(projectID), 200, body)
		},
	}
	for question, ask := range questions {
		for name, body := range bodies {
			t.Run(question+", "+name, func(t *testing.T) {
				s := newStand(t)
				ask(s, body)
				s.fails("")
			})
		}
	}
}

func TestOnlyA200IsAListing(t *testing.T) {
	for _, status := range []int{201, 202, 203, 204, 206, 301, 302, 307, 400, 403, 404, 429, 500, 502, 503, 504} {
		for _, path := range []string{projectsPath, repositoriesPath(slug), repositoriesPath(projectID)} {
			s := newStand(t)
			s.oneProject()
			s.rows(slug)
			s.rows(projectID)
			s.special[path] = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", s.url+repositoriesPath(projectID))
				w.WriteHeader(status)
				if status != 204 {
					_, _ = io.WriteString(w, entries())
				}
			}
			s.fails(fmt.Sprintf("%s answered %d", path, status))
		}
	}
}

func TestAnAnswerThatBreaksOffFailsTheListing(t *testing.T) {
	whole := entries()
	for name, h := range map[string]http.HandlerFunc{
		// What arrived is a listing by itself, but more was announced.
		"with a length": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(whole)+10))
			_, _ = io.WriteString(w, whole)
		},
		"chunked": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, whole)
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.oneProject()
			s.rows(slug)
			s.special[repositoriesPath(projectID)] = h
			c, err := s.directory().List(t.Context())
			if err == nil || c != nil || !strings.Contains(err.Error(), " broke off: ") {
				t.Fatal(c, err)
			}
		})
	}
}

func TestAnAnswerThatStallsOrIsTooLargeFailsTheListing(t *testing.T) {
	const limit = 100 * time.Millisecond
	stall := func(first string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if first != "" {
				_, _ = io.WriteString(w, first)
				_ = http.NewResponseController(w).Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(patience):
			}
		}
	}
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"no head":      {stall(""), "did not answer: the upstream did not answer within 0.1 s"},
		"half a body":  {stall(`{"entries":[`), "broke off: the upstream sent nothing for 0.1 s"},
		"a whole body": {stall(entries()), "broke off: the upstream sent nothing for 0.1 s"},
		"too large": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, entries()+strings.Repeat(" ", 5000))
		}, "answered more than 5000 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.special[projectsPath] = c.h
			d := s.directory()
			// Only the limit that is meant: a slow machine must not trip the others.
			d.limits, d.maxAnswer = stream.Limits{Head: limit, Idle: limit}, 5000
			if name != "no head" {
				d.limits.Head = patience
			}
			if name == "too large" {
				d.limits.Idle = patience
			}
			got, err := d.List(t.Context())
			if err == nil || got != nil || !strings.Contains(err.Error(), c.want) {
				t.Fatal(got, err)
			}
		})
	}
}

func TestATokenThatCannotBeHadFailsTheListing(t *testing.T) {
	s := newStand(t)
	d := s.directory()
	d.c.Tokens = token.New(token.Config{Client: s.client, URL: s.url + "/no-token", ClientID: "id"})
	if c, err := d.List(t.Context()); c != nil || err == nil || err.Error() != "the token endpoint answered 404 for id" {
		t.Fatal(c, err)
	}
}

func TestACancelledListingIsAnErrorAndEndsAtOnce(t *testing.T) {
	s := newStand(t)
	ctx, cancel := context.WithCancel(t.Context())
	s.oneProject()
	s.special[repositoriesPath(slug)] = func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}
	if c, err := s.directory().List(ctx); c != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(c, err)
	}
}

func TestOddRepositoryRowsMakeTheirProjectNotWholeAndNoOther(t *testing.T) {
	for name, odd := range map[string]string{
		"null":                 "null",
		"an array":             "[]",
		"a string":             `"r"`,
		"empty":                "{}",
		"repository null":      `{"repository":null}`,
		"repository a string":  `{"repository":"r"}`,
		"repository an array":  `{"repository":[]}`,
		"repository spelt big": `{"Repository":{"id":"r-9","name":"odd","projectSlug":"contract"}}`,
		"no fields":            `{"repository":{}}`,
		"no id":                `{"repository":{"name":"odd"}}`,
		"id null":              `{"repository":{"id":null,"name":"odd"}}`,
		"id empty":             `{"repository":{"id":"","name":"odd"}}`,
		"id blank":             `{"repository":{"id":" ","name":"odd"}}`,
		"id a number":          `{"repository":{"id":9,"name":"odd"}}`,
		"no name":              `{"repository":{"id":"r-9"}}`,
		"name null":            `{"repository":{"id":"r-9","name":null}}`,
		"name empty":           `{"repository":{"id":"r-9","name":""}}`,
		"name an object":       `{"repository":{"id":"r-9","name":{}}}`,
		"name a number":        `{"repository":{"id":"r-9","name":9}}`,
		"name spelt big":       `{"repository":{"id":"r-9","Name":"odd"}}`,
		"name a path":          `{"repository":{"id":"r-9","name":"a/b"}}`,
		"name with a newline":  `{"repository":{"id":"r-9","name":"odd\n"}}`,
		"name hidden":          `{"repository":{"id":"r-9","name":".odd"}}`,
		"name not UTF-8":       "{\"repository\":{\"id\":\"r-9\",\"name\":\"odd\xff\"}}",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.answer(projectsPath, 200, entries(project(projectID, slug), project(otherID, "other")))
			s.rows(slug, row("r-1", slug, "kept"), odd)
			s.rows("other", row("r-2", "other", "service"))
			c := s.list()
			wantRepos(t, c.All(), Repo{"r-1", projectID, "kept"}, Repo{"r-2", otherID, "service"})
			wantRemovable(t, c, projectID, "odd", false)
			wantRemovable(t, c, projectID, "deleted", false)
			wantRemovable(t, c, otherID, "deleted", true)
		})
	}
}

// A listing of nothing but odd rows is not an empty one: the id is not asked.
func TestOnlyOddRowsAreNoReasonToAskByTheID(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug, "null")
	c := s.list()
	wantRemovable(t, c, projectID, "deleted", false)
	if len(s.requests()) != 2 {
		t.Fatal(s.requests())
	}
}

func TestOddRowsInTheAnswerToTheIDMakeTheProjectNotWhole(t *testing.T) {
	s := newStand(t)
	s.oneProject()
	s.rows(slug)
	s.rows(projectID, "null")
	wantRemovable(t, s.list(), projectID, "deleted", false)
}

func TestOddProjectRowsMakeTheProjectsListingNotWhole(t *testing.T) {
	for name, odd := range map[string]string{
		"null":              "null",
		"a string":          `"p"`,
		"empty":             "{}",
		"project null":      `{"project":null}`,
		"project an array":  `{"project":[]}`,
		"project spelt big": `{"Project":{"id":"p-9","slug":"nine"}}`,
		"no fields":         `{"project":{}}`,
		"id null":           `{"project":{"id":null,"slug":"nine"}}`,
		"id empty":          `{"project":{"id":"","slug":"nine"}}`,
		"id a number":       `{"project":{"id":9,"slug":"nine"}}`,
		"id a path":         `{"project":{"id":"..","slug":"nine"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.answer(projectsPath, 200, entries(odd, project(projectID, slug)))
			s.rows(slug, row("r-1", slug, "kept"))
			c := s.list()
			wantRepos(t, c.All(), Repo{"r-1", projectID, "kept"})
			wantRemovable(t, c, projectID, "deleted", true)
			wantRemovable(t, c, otherID, "anything", false)
			if len(s.requests()) != 2 {
				t.Fatal(s.requests())
			}
		})
	}
}

func TestAProjectWithoutAUsableSlugIsBelievedOnlyWhenItHasRows(t *testing.T) {
	for _, slugField := range []string{"", `,"slug":null`, `,"slug":""`, `,"slug":7`, `,"slug":"a/b"`, `,"Slug":"contract"`} {
		s := newStand(t)
		s.answer(projectsPath, 200, entries(`{"project":{"id":"`+projectID+`"`+slugField+`}}`))
		s.rows(projectID)
		c := s.list()
		wantRemovable(t, c, projectID, "deleted", false)
		wantRemovable(t, c, otherID, "anything", true)

		s.rows(projectID, row("r-1", slug, "kept"))
		wantRemovable(t, s.list(), projectID, "deleted", true)
	}
}

func TestDuplicateRowsMakeTheirProjectsNotWhole(t *testing.T) {
	for name, rows := range map[string][]string{
		"one row twice":      {row("r-1", slug, "a"), row("r-1", slug, "a")},
		"one id, two names":  {row("r-1", slug, "a"), row("r-1", slug, "b")},
		"one name, two ids":  {row("r-1", slug, "a"), row("r-2", slug, "a")},
		"not side by side":   {row("r-1", slug, "a"), row("r-3", slug, "c"), row("r-1", slug, "a")},
		"in another project": {row("r-1", slug, "a"), row("r-9", slug, "nine")},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.answer(projectsPath, 200, entries(project(projectID, slug), project(otherID, "other")))
			s.rows(slug, rows...)
			s.rows("other", row("r-9", "other", "nine"))
			c := s.list()
			wantAddress(t, c, slug, "a", c.byAddress[projectID+"/a"])
			wantRemovable(t, c, projectID, "a", false)
			wantRemovable(t, c, projectID, "deleted", false)
			wantRemovable(t, c, otherID, "deleted", name != "in another project")
		})
	}
}

func TestADuplicateProjectMakesTheProjectsListingNotWhole(t *testing.T) {
	for name, second := range map[string]string{
		"the same row": project(projectID, slug),
		"the same id":  project(projectID, "renamed"),
		// Both projects get the rows of the one the githost holds the slug for.
		"the same slug": project(otherID, slug),
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.answer(projectsPath, 200, entries(project(projectID, slug), second))
			s.rows(slug, row("r-1", slug, "a"))
			s.rows("renamed", row("r-1", slug, "a"))
			c := s.list()
			for _, id := range []string{projectID, otherID, "p-9"} {
				wantRemovable(t, c, id, "deleted", false)
			}
		})
	}
}

// The same project twice, whole the second time only.
func TestAProjectListedTwiceIsWholeOnlyWhenBothAnswersAre(t *testing.T) {
	s := newStand(t)
	s.answer(projectsPath, 200, entries(project(projectID, slug), project(projectID, slug)))
	s.next[repositoriesPath(slug)] = []answer{{200, entries("null")}, {200, entries(row("r-1", slug, "a"))}}
	wantRemovable(t, s.list(), projectID, "deleted", false)
}

// Package contracts_test holds the consumer pacts of the node mirror: what it asks
// of other qits services and reads of their answers, through the daemon's own
// clients, against the providers' golden masters. Java: GithostPactTest,
// ProjectsPactTest, InventoryPactTest.
//
//   - TestOwnPacts: pacts/, rewritten with QITS_GOLDEN_UPDATE=true
//   - TestEveryCallHasAPact: no request without a pact or a reason
//
// The mirror's own doors answer git, Maven, npm, go, buildkit and the runner, no
// REST client, so it records no golden masters and verifies no pacts. pact-go needs
// cgo; only this test package imports it, never the binary.
package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/matchers"

	artifactsgoldenmasters "qits.wohlben.eu/qits-artifacts-goservice-golden-masters"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-goservice-golden-masters"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/imagestore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/inventory"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const consumerName = "qits-mirror-node-godaemon"

func ownPacts(t *testing.T) []contracts.ConsumerPact {
	t.Helper()
	return []contracts.ConsumerPact{idpPact(t), projectsPact(t), githostPact(t), artifactsPact(t)}
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// The guard finds requests that are built with net/http's functions. Those of
// internal/artifacts and internal/images are made by hand from the client's, and it
// does not see them: they are a Maven, npm, Go or registry client's own requests,
// passed on, and no contract of the mirror's.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{
		Pacts: ownPacts(t),
		Excluded: map[string]string{
			"internal/events.Follower.follow": "GET /events/api/stream answers without an end, and the pact verifier waits for the end of an answer",
			"internal/probe.ask":              "the mirror asks its own /live, inside its container",
		},
	})
}

// --- qits-idp: the daemon's token ---------------------------------------------------------------

func idpPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, idpgoldenmasters.FS, "qits-idp-service")
	mint := func(state string, consumes []string, refusal string) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: contracts.OnCall("token.Source: the first request to the platform, and before a token expires"),
			State:   state, OperationID: "issueToken", Client: "internal/token.Source.mint", Consumes: consumes,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				bearer, err := token.New(token.Config{Client: http.DefaultClient, URL: base + "/idp/token",
					ClientID: op.Params["clientId"], ClientSecret: logging.Secret(op.Params["clientSecret"]),
					Audience: op.Params["audience"]}).Token(ctx)
				if refusal != "" {
					if err == nil || !strings.HasPrefix(err.Error(), refusal) {
						return fmt.Errorf("want a refusal, got %v", err)
					}
					return nil
				}
				if err == nil && bearer == "" {
					err = errors.New("no token was read")
				}
				return err
			},
		}
	}
	return gm.Pact(t, consumerName, nil,
		mint("a commissioned client", []string{"access_token", "expires_in"}, ""),
		// Only the status is read: a refusal's body can echo the request.
		mint("no commissioned client with the given id", nil, "the token endpoint answered 401 for "),
	)
}

// --- the listing: qits-projects, then the githost -----------------------------------------------

var listing = contracts.OnCall("gitsync.Node: the listing, at the start and on every connect of the event stream")

const listingClient = "internal/platform.Directory.send"

// list reads the whole listing.
func list(ctx context.Context, t *testing.T, projects, githost string) (*platform.Catalog, error) {
	return platform.NewDirectory(platform.Config{Client: stream.NewClient(stream.ConnectLimit),
		ProjectsURL: projects, GithostURL: githost, Tokens: tokens(t), Log: logging.Discard()}).List(ctx)
}

func projectsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-goservice")
	return gm.Pact(t, consumerName, nil, contracts.GoldenRow{
		Trigger: listing, State: "two projects exist", OperationID: "listProjects", Client: listingClient,
		Consumes: []string{"entries[].project.id", "entries[].project.slug"}, AnyLength: []string{"entries"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			githost := answering(t, map[string]any{"entries": []any{
				map[string]any{"repository": map[string]string{"id": "a-repository", "name": "one"}}}})
			catalog, err := list(ctx, t, base, githost)
			if err != nil {
				return err
			}
			// The mock answers with the first recorded project.
			id := op.Params["projectId"]
			byID, ok := catalog.ByAddress(id, "one")
			if !ok || byID.ProjectID != id {
				return fmt.Errorf("the project %s is not listed", id)
			}
			first, err := recorded[struct {
				Entries []struct{ Project struct{ Slug string } }
			}](projectsgoldenmasters.FS, op)
			if err != nil {
				return err
			}
			slug := first.Entries[0].Project.Slug
			if bySlug, ok := catalog.ByAddress(slug, "one"); !ok || bySlug != byID {
				return fmt.Errorf("the project is not found by its slug %s", slug)
			}
			return nil
		},
	})
}

func githostPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	row := func(state, variant string, project func(op contracts.Operation) map[string]string) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: listing, State: state, OperationID: "listProjectRepositoryRecords", Variant: variant, Client: listingClient,
			Consumes:  []string{"entries[].repository.id", "entries[].repository.name", "entries[].repository.projectSlug"},
			AnyLength: []string{"entries"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				projects := answering(t, map[string]any{"entries": []any{map[string]any{"project": project(op)}}})
				catalog, err := list(ctx, t, projects, base)
				if err != nil {
					return err
				}
				answer, err := recorded[struct {
					Entries []struct{ Repository struct{ ID, Name string } }
				}](githostgoldenmasters.FS, op)
				if err != nil {
					return err
				}
				first := answer.Entries[0].Repository
				if repo, ok := catalog.ByID(first.ID); !ok || repo.ProjectID != op.Params["projectId"] || repo.Name != first.Name {
					return fmt.Errorf("the repository %s is listed as %+v (%t)", first.ID, repo, ok)
				}
				return nil
			},
		}
	}
	return gm.Pact(t, consumerName, nil,
		row("a project with a wrapper repository, asked for by its slug", "", func(op contracts.Operation) map[string]string {
			return map[string]string{"id": op.Params["projectId"], "slug": op.Params["projectSlug"]}
		}),
		// Asked when the slug's answer is empty, or when a project has no usable slug.
		// Without it the whole listing would fail then.
		row("a project with a wrapper repository", "(by the project's id)", func(op contracts.Operation) map[string]string {
			return map[string]string{"id": op.Params["projectId"]}
		}),
	)
}

// --- qits-artifacts: the inventory --------------------------------------------------------------

// inventoryList is one of the two lists: how the cache holds an entry, and what the
// sync calls it in its log line.
type inventoryList struct {
	state, operation, field string
	unlisted                string
	kind                    string
	config                  func(t *testing.T, held []string) (inventory.Config, error)
}

var (
	files = inventoryList{"stored files a node mirror may cache", "listInventoryFiles", "paths",
		"/artifacts/maven/maven/gone/1.0/gone-1.0.jar", "registry files",
		func(t *testing.T, held []string) (inventory.Config, error) {
			dir := t.TempDir()
			store := artifactstore.New(dir, 1<<30, nil)
			if err := store.Prepare(); err != nil {
				return inventory.Config{}, err
			}
			return inventory.Config{Artifacts: store}, putOld(dir+"/registry", held)
		}}
	digests = inventoryList{"image digests a node mirror may cache", "listInventoryDigests", "digests",
		"sha256:" + strings.Repeat("9", 64), "images",
		func(t *testing.T, held []string) (inventory.Config, error) {
			dir := t.TempDir()
			var names []string
			for _, digest := range held {
				names = append(names, strings.TrimPrefix(digest, "sha256:"))
			}
			if err := putOld(dir+"/blobs/sha256", names); err != nil {
				return inventory.Config{}, err
			}
			store, err := imagestore.Open(dir, 1<<30, logging.Discard())
			return inventory.Config{Images: store}, err
		}}
)

func artifactsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, artifactsgoldenmasters.FS, "qits-artifacts-goservice")
	trigger := contracts.OnCall("inventory.Sync: at the start and every QITS_MIRROR_NODE_INVENTORY_INTERVAL")
	const client = "internal/inventory.reader.send"
	var whole []contracts.GoldenRow
	var after []contracts.Row
	for _, l := range []inventoryList{files, digests} {
		op, err := gm.Operation(l.state, l.operation)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := recorded[struct{ Paths, Digests []string }](artifactsgoldenmasters.FS, op)
		listed := append(answer.Paths, answer.Digests...) // it has one of the two
		if err != nil || len(listed) == 0 {
			t.Fatalf("the golden master of %s lists nothing (%v)", l.operation, err)
		}
		whole = append(whole, contracts.GoldenRow{
			Trigger: trigger, State: l.state, OperationID: l.operation, Client: client,
			Consumes: []string{l.field + "[]", "next"}, AnyLength: []string{l.field},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				// The mock answers with the first recorded entry.
				return l.sync(ctx, t, base, listed[:1])
			},
		})

		// The page after a page: the mirror goes on after the entry that "next" names, and
		// takes a "next" only when it is the page's last entry. No recording has two pages,
		// so the first one is made here from the recording, and the provider is held to the
		// second: after the last entry there is nothing. The row is written by hand, because
		// the recording is of the request without a cursor.
		last := listed[len(listed)-1]
		after = append(after, contracts.Row{
			Trigger: trigger, State: l.state, OperationID: l.operation, Variant: "(after the last entry)", Client: client,
			Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
				return i.WithRequest(consumer.Method(op.Method), op.Path, func(b *consumer.V4RequestBuilder) {
					b.Query("after", matchers.S(last))
				}).WillRespondWith(op.Status, func(b *consumer.V4ResponseBuilder) {
					b.Header("Content-Type", matchers.Term("application/json", "application/json.*"))
					b.JSONBody(map[string]any{l.field: []string{}, "next": nil})
				})
			},
			Call: func(ctx context.Context, base string) error {
				return l.sync(ctx, t, firstPage(t, base, map[string]any{l.field: listed, "next": last}), listed)
			},
		})
	}
	p := gm.Pact(t, consumerName, nil, whole...)
	p.Rows = append(p.Rows, after...)
	return p
}

// sync runs the inventory sync once over a cache that holds listed and one entry
// more, which alone must be deleted.
func (l inventoryList) sync(ctx context.Context, t *testing.T, registry string, listed []string) error {
	c, err := l.config(t, append(slices.Clone(listed), l.unlisted))
	if err != nil {
		return err
	}
	log := &standin.Log{}
	c.Registry, c.Interval, c.Client, c.Tokens, c.Log = registry, time.Hour, stream.NewClient(stream.ConnectLimit), tokens(t), log.Logger()
	s := inventory.New(c)
	s.Start()
	defer s.Stop()
	want := fmt.Sprintf("inventory sync, %s: %d kept, 1 deleted, 0 skipped", l.kind, len(listed))
	for ctx.Err() == nil {
		if said := log.String(); strings.Contains(said, want) {
			return nil
		} else if strings.Contains(said, "inventory sync, "+l.kind+": ") {
			return fmt.Errorf("the sync says %s", said)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return ctx.Err()
}

// --- helpers ------------------------------------------------------------------------------------

// putOld makes files that were put in place an hour ago.
func putOld(dir string, names []string) error {
	then := time.Now().Add(-time.Hour)
	for _, name := range names {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte("held"), 0o644); err != nil {
			return err
		}
		if err := os.Chtimes(file, then, then); err != nil {
			return err
		}
	}
	return nil
}

// firstPage answers a request without a cursor with page and passes every other one
// on, unchanged.
func firstPage(t *testing.T, base string, page any) string {
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	next := httputil.NewSingleHostReverseProxy(target)
	return serving(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	})
}

// answering is a service with one answer for everything.
func answering(t *testing.T, body any) string {
	return serving(t, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(body) })
}

func serving(t *testing.T, h http.HandlerFunc) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// tokens has a token of its own endpoint, whose pact is idpPact.
func tokens(t *testing.T) *token.Source {
	endpoint := serving(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"a-contract-test-bearer","expires_in":3600}`)
	})
	return token.New(token.Config{Client: http.DefaultClient, URL: endpoint, ClientID: "a-client", ClientSecret: "a-secret"})
}

// recorded decodes the recorded answer of op.
func recorded[T any](masters fs.FS, op contracts.Operation) (T, error) {
	var answer T
	raw, err := fs.ReadFile(masters, "golden-masters/"+op.File)
	if err == nil {
		err = json.Unmarshal(raw, &answer)
	}
	return answer, err
}

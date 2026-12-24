// Package platform reads which repositories exist and answers questions about
// them. Java: ProjectsDirectory, Catalog and Repo.
//
// A mirror on disk is deleted when the listing no longer names it. So the rule
// of this package is: whatever is odd about an answer fails the whole listing,
// or makes the part it is in "not whole", and nothing of a part that is not
// whole is removable. README.md lists the cases.
package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const (
	// answerLimit bounds the wait for an answer's headers, and each wait for more
	// of its body.
	answerLimit = 60 * time.Second
	// maxAnswer is the largest listing that is read, in bytes.
	maxAnswer = 32 << 20
)

// Config is who asks which platform.
type Config struct {
	Client      *http.Client // stream.NewClient's
	ProjectsURL string       // qits-projects' origin
	GithostURL  string       // the githost's origin for its APIs, settings.GithostAPIURL
	Tokens      *token.Source
	Log         *slog.Logger
}

// Directory reads the projects from qits-projects and each project's
// repositories from the githost.
type Directory struct {
	c         Config
	limits    stream.Limits
	maxAnswer int64
}

// NewDirectory asks for nothing yet.
func NewDirectory(c Config) *Directory {
	return &Directory{c, stream.Limits{Head: answerLimit, Idle: answerLimit}, maxAnswer}
}

// List reads the whole listing. Any request that fails is an error, never a
// partial listing. A row that is skipped or doubtful is no error, but the
// catalog then removes nothing on that listing's account.
//
// An archived repository is listed like any other. The listing would say so, but
// the mirror holds it all the same.
func (d *Directory) List(ctx context.Context) (*Catalog, error) {
	projects, err := d.entries(ctx, d.c.ProjectsURL+"/projects/api/projects", "project")
	if err != nil {
		return nil, err
	}
	var repos []Repo
	slugs := map[string]string{}
	whole := map[string]bool{}
	listingWhole := projects.whole
	if len(projects.objects) == 0 {
		// Believed, it would remove every mirror of the node.
		d.warn("the projects listing names no project; no mirror is removed on its account")
		listingWhole = false
	}
	for _, project := range projects.objects {
		id := text(project, "id")
		if !IsSegment(id) {
			d.warn("the projects listing names a project id that is not a path segment; skipped")
			listingWhole = false
			continue
		}
		slug := text(project, "slug")
		if !IsSegment(slug) {
			slug = ""
		}
		wholeBefore, idAgain := whole[id]
		_, slugAgain := slugs[slug]
		if idAgain || slugAgain {
			d.warn("the projects listing names project %s or its slug twice", id)
			listingWhole = false
		}
		if slug != "" {
			slugs[slug] = id
		}
		found, foundWhole, err := d.repositories(ctx, id, slug)
		if err != nil {
			return nil, err
		}
		repos = append(repos, found...)
		whole[id] = foundWhole && (wholeBefore || !idAgain)
	}
	d.doubtDuplicates(repos, whole)
	return NewCatalog(repos, slugs, whole, listingWhole), nil
}

// doubtDuplicates marks every project not whole that has a repository whose id
// or address was listed before: such an answer may lack another row. Two
// projects with one slug get the same rows and are found here too.
func (d *Directory) doubtDuplicates(repos []Repo, whole map[string]bool) {
	byID, byAddress := map[string]Repo{}, map[string]Repo{}
	for _, r := range repos {
		first, sameID := byID[r.ID]
		_, sameAddress := byAddress[r.Label()]
		if sameID || sameAddress {
			d.warn("the repository listing names %s twice, by its id or its name", r.Label())
			whole[r.ProjectID] = false
			if sameID {
				whole[first.ProjectID] = false
			}
		}
		byID[r.ID], byAddress[r.Label()] = r, r
	}
}

// repositories reads one project's repositories and whether they are whole. slug
// is "" for a project without a usable one, which is asked for by its id.
//
// The githost answers 200 and no rows for a project it does not know, just as
// for one without repositories. It learns a slug only from the first write that
// names it. So an empty answer to a slug is asked again by the project's id, and
// a project without any repository is never whole: a mirror of it that nobody
// needs costs some disk, a listing wrongly believed costs all of its clones.
func (d *Directory) repositories(ctx context.Context, projectID, slug string) ([]Repo, bool, error) {
	asked := projectID
	if slug != "" {
		asked = slug
	}
	rows, err := d.githostRows(ctx, asked)
	if err != nil {
		return nil, false, err
	}
	if slug != "" && rows.whole && len(rows.objects) == 0 {
		if rows, err = d.githostRows(ctx, projectID); err != nil {
			return nil, false, err
		}
		if !rows.whole || len(rows.objects) > 0 {
			d.warn("the githost lists nothing for project %s but %d repositories for its id %s; using those",
				slug, len(rows.objects), projectID)
		}
	}
	if len(rows.objects) == 0 {
		// Not a warning: a project may well be empty, and it is read again and again.
		d.c.Log.Info(fmt.Sprintf("the githost lists no repository for project %s; no mirror of it is removed", projectID))
		rows.whole = false
	}
	var repos []Repo
	var unjoined []string
	for _, row := range rows.objects {
		repo, err := NewRepo(text(row, "id"), projectID, text(row, "name"))
		if err != nil {
			rows.whole = false
			d.warn("the repository listing of project %s has a row the mirror cannot hold (%s); skipped", asked, err)
			continue
		}
		repos = append(repos, repo)
		if slug != "" && text(row, "projectSlug") != slug {
			unjoined = append(unjoined, repo.Name)
		}
	}
	if len(unjoined) > 0 {
		// The githost answers one project's rows and no other's. A row left out
		// would be a 404 for every clone of it on this node.
		d.warn("%d repositories of project %s carry no projectSlug or another one; held under it all the same: %s",
			len(unjoined), slug, strings.Join(unjoined, ", "))
	}
	return repos, rows.whole, nil
}

func (d *Directory) githostRows(ctx context.Context, project string) (rows, error) {
	return d.entries(ctx, d.c.GithostURL+"/githost/api/projects/"+url.PathEscape(project)+"/repositories", "repository")
}

// object is a JSON object whose fields are not read yet. Not a struct: the
// decoder would match field names in any case, and turn null, a missing field
// and an empty one into the same value without a word.
type object map[string]json.RawMessage

// rows are one listing's objects, and whether every entry was one.
type rows struct {
	objects []object
	whole   bool
}

// entries reads entries[].<field> of the answer to rawURL.
func (d *Directory) entries(ctx context.Context, rawURL, field string) (rows, error) {
	body, err := d.get(ctx, rawURL)
	if err != nil {
		return rows{}, err
	}
	answer, ok := asObject(body)
	if !ok {
		return rows{}, fmt.Errorf("%s answered something that is not a JSON object", rawURL)
	}
	var entries []json.RawMessage
	// null decodes into a nil slice, [] into an empty one, a missing field not at all.
	if json.Unmarshal(answer["entries"], &entries) != nil || entries == nil {
		return rows{}, errors.New("the answer carries no entries array")
	}
	out := rows{whole: true}
	for _, entry := range entries {
		row, _ := asObject(entry)
		if inner, ok := asObject(row[field]); ok {
			out.objects = append(out.objects, inner)
		} else {
			out.whole = false
		}
	}
	return out, nil
}

// asObject is false for anything but one whole JSON object, null included.
func asObject(raw []byte) (object, bool) {
	var o object
	err := json.Unmarshal(raw, &o)
	return o, err == nil && o != nil
}

// text is a field that is a string, "" for any other or none.
func text(o object, field string) string {
	var s string
	if json.Unmarshal(o[field], &s) != nil {
		return ""
	}
	return s
}

func (d *Directory) get(ctx context.Context, rawURL string) ([]byte, error) {
	status, body, used, err := d.send(ctx, rawURL)
	if err == nil && status == http.StatusUnauthorized {
		// A token that was revoked or rotated before its expiry: one new one, whose
		// answer is believed.
		d.c.Tokens.Drop(used)
		status, body, _, err = d.send(ctx, rawURL)
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", rawURL, status)
	}
	return body, nil
}

// send answers the status, the body of a 200, and the token it used.
func (d *Directory) send(ctx context.Context, rawURL string) (int, []byte, string, error) {
	bearer, err := d.c.Tokens.Token(ctx)
	if err != nil {
		return 0, nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := stream.Do(d.c.Client, req, d.limits)
	if err != nil {
		return 0, nil, "", fmt.Errorf("%s did not answer: %w", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, bearer, nil
	}
	var body bytes.Buffer
	n, err := io.Copy(&body, io.LimitReader(resp.Body, d.maxAnswer+1))
	if err != nil {
		return 0, nil, "", fmt.Errorf("the answer of %s broke off: %w", rawURL, err)
	}
	if n > d.maxAnswer {
		return 0, nil, "", fmt.Errorf("%s answered more than %d bytes", rawURL, d.maxAnswer)
	}
	return resp.StatusCode, body.Bytes(), bearer, nil
}

func (d *Directory) warn(format string, args ...any) { d.c.Log.Warn(fmt.Sprintf(format, args...)) }

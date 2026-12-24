package platform

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Repo is one repository the listing names. The mirror of it lives at
// RelativePath below the data directory. Make one with NewRepo: ProjectID and
// Name come from a network answer and become a path on disk.
type Repo struct {
	ID        string // the githost's storage id
	ProjectID string // the project's id, not its slug
	Name      string
}

// segment is one plain path segment. It never leads with a dot, so it is never
// "." or "..", and never the hidden name of an unfinished clone.
var segment = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,199}$`)

// IsSegment says whether s can be a project's or a repository's directory name.
func IsSegment(s string) bool { return segment.MatchString(s) }

// NewRepo refuses a blank id and anything but plain path segments. The error's
// text is part of a log line.
func NewRepo(id, projectID, name string) (Repo, error) {
	if strings.TrimSpace(id) == "" {
		return Repo{}, errors.New("a repository without an id")
	}
	if !IsSegment(projectID) {
		return Repo{}, fmt.Errorf("not a project segment: %s", projectID)
	}
	if !IsSegment(name) || strings.HasSuffix(name, ".git") {
		return Repo{}, fmt.Errorf("not a repository name: %s", name)
	}
	return Repo{ID: id, ProjectID: projectID, Name: name}, nil
}

// RelativePath is the mirror's directory below the data directory.
func (r Repo) RelativePath() string { return r.ProjectID + "/" + r.Name + ".git" }

// Label is how a log line names the repository.
func (r Repo) Label() string { return r.ProjectID + "/" + r.Name }

package events

import (
	"encoding/json"
	"slices"
	"strings"
)

// names are the events the stream is asked for, in the query's order. The first
// four are pushes, the rest say that a repository's name changed or that it is
// gone. A restore sends RepositoryArchived too.
var names = []string{
	"SCMPublishCommit", "SCMPublishTag", "SCMDeleteBranch", "SCMDeleteTag",
	"RepositoryArchived", "RepositoryUnarchived", "RepositoryRenamed", "RepositoryDeleted",
}

const pushes = 4

// RepoEvent is an event of the githost, as far as the mirror cares. A field the
// event does not carry is "".
type RepoEvent struct {
	Name   string
	RepoID string
	// Project is whatever the pusher's URL named: the project's id or its slug.
	Project  string
	RepoName string // the new name when the event is about a name
}

// ParseRepoEvent reads one frame of the stream. It is false for anything the
// mirror does not follow: another event, a payload that is no JSON object, or a
// push that names no repository. A lifecycle event may carry an empty payload,
// because all it does is have the listing read again.
func ParseRepoEvent(data string) (RepoEvent, bool) {
	envelope, ok := object([]byte(data))
	if !ok {
		return RepoEvent{}, false
	}
	e := RepoEvent{Name: text(envelope, "name")}
	if !slices.Contains(names, e.Name) {
		return RepoEvent{}, false
	}
	// The payload is JSON inside a JSON string; an object is taken as it is.
	payload, ok := object(envelope["payload"])
	if !ok {
		payload, ok = object([]byte(text(envelope, "payload")))
	}
	if !ok {
		return RepoEvent{}, false
	}
	e.Project = text(payload, "projectId")
	if e.Lifecycle() {
		e.RepoID = text(payload, "repositoryId")
		if e.RepoName = text(payload, "newName"); e.RepoName == "" {
			e.RepoName = text(payload, "name")
		}
		return e, true
	}
	e.RepoID, e.RepoName = text(payload, "repoId"), text(payload, "repoName")
	if e.RepoID == "" && (e.Project == "" || e.RepoName == "") {
		return RepoEvent{}, false
	}
	return e, true
}

// Lifecycle tells an event about a repository's name or end from a push.
func (e RepoEvent) Lifecycle() bool { return slices.Contains(names[pushes:], e.Name) }

// Label is how a log line names the repository.
func (e RepoEvent) Label() string {
	switch {
	case e.Project != "" && e.RepoName != "":
		return e.Project + "/" + e.RepoName
	case e.RepoID != "":
		return "id " + e.RepoID
	}
	return "an unnamed repository"
}

// object is false for anything but one JSON object, null included.
func object(raw []byte) (map[string]json.RawMessage, bool) {
	var o map[string]json.RawMessage
	err := json.Unmarshal(raw, &o)
	return o, err == nil && o != nil
}

// text is a field that is a string and not blank, else "".
func text(o map[string]json.RawMessage, field string) string {
	var s string
	if json.Unmarshal(o[field], &s) != nil || strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

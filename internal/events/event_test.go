package events

import (
	"encoding/json"
	"testing"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
)

// RepoResolutionTest: from a frame to the repository it is about. Its case about
// repository names is in internal/platform, catalog_test.go.

const project = "8273c743-e0bb-4d93-90d4-391aa10d9151"

var (
	ci      = platform.Repo{ID: "repo-ci", ProjectID: project, Name: "qits-ci-service"}
	landing = platform.Repo{ID: "repo-landing", ProjectID: project, Name: "qits-landing-app"}
	other   = platform.Repo{ID: "repo-other", ProjectID: "other-project", Name: "qits-ci-service"}
	catalog = platform.NewCatalog([]platform.Repo{ci, landing, other},
		map[string]string{"qits": project, "other": "other-project"}, nil, false)
)

type fields map[string]any

func encode(f fields) string {
	b, err := json.Marshal(f)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// orNull is null for "", which is how the githost sends what it does not know.
func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func envelope(name string, payload fields) string {
	return encode(fields{"id": "01a2", "name": name, "occurredAt": "2026-12-02T10:00:00Z",
		"payload": encode(payload), "publisher": "qits-githost"})
}

func push(name, repoID, projectID, repoName string) string {
	return envelope(name, fields{"eventId": "e-1", "repoId": orNull(repoID), "projectId": orNull(projectID),
		"repoName": orNull(repoName), "branch": "main", "sha": "0123456789abcdef0123456789abcdef01234567"})
}

func lifecycle(name, repositoryID, projectID, newName string) string {
	return envelope(name, fields{"projectId": projectID, "repositoryId": repositoryID, "oldName": "foo",
		"newName": newName, "archivedAt": "2026-12-21T10:00:00Z"})
}

func wantResolved(t *testing.T, data string, want platform.Repo) {
	t.Helper()
	e, ok := ParseRepoEvent(data)
	if !ok {
		t.Fatalf("not read: %s", data)
	}
	if got, _ := catalog.Resolve(e.RepoID, e.Project, e.RepoName); got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func wantIgnored(t *testing.T, data string) {
	t.Helper()
	if e, ok := ParseRepoEvent(data); ok {
		t.Errorf("read as %+v: %s", e, data)
	}
}

// Java: aPushToTheProjectScopedUrlResolvesToItsRepository
func TestAPushToTheProjectScopedURLResolvesToItsRepository(t *testing.T) {
	wantResolved(t, push("SCMPublishCommit", "repo-ci", project, "qits-ci-service"), ci)
}

// Java: aPushToTheIdAddressedUrlResolvesByRepoIdAlone
func TestAPushToTheIDAddressedURLResolvesByRepoIDAlone(t *testing.T) {
	wantResolved(t, push("SCMPublishTag", "repo-landing", "", ""), landing)
}

// Java: theRepoIdWinsOverAnAddressThatNamesAnotherRepository
func TestTheRepoIDWinsOverAnAddressThatNamesAnotherRepository(t *testing.T) {
	wantResolved(t, push("SCMDeleteBranch", "repo-landing", project, "qits-ci-service"), landing)
}

// Java: anUnknownRepoIdFallsBackToTheAddressAndTheSlugNamesTheProject
func TestAnUnknownRepoIDFallsBackToTheAddressAndTheSlugNamesTheProject(t *testing.T) {
	wantResolved(t, push("SCMDeleteTag", "unknown", "qits", "qits-ci-service"), ci)
	wantResolved(t, push("SCMDeleteTag", "unknown", "other", "qits-ci-service"), other)
}

// Java: aRepositoryTheListingDoesNotNameResolvesToNothing
func TestARepositoryTheListingDoesNotNameResolvesToNothing(t *testing.T) {
	wantResolved(t, push("SCMPublishCommit", "new-repo", "", ""), platform.Repo{})
}

// Java: otherEventsAndUnreadableFramesAreNotRepositoryEvents
func TestOtherEventsAndUnreadableFramesAreNotRepositoryEvents(t *testing.T) {
	wantIgnored(t, push("SCMRelease", "repo-ci", project, "qits-ci-service"))
	wantIgnored(t, "not json")
	wantIgnored(t, `{"name":"SCMPublishCommit","payload":"not json"}`)
	wantIgnored(t, push("SCMPublishCommit", "", "", ""))
	// New.
	wantIgnored(t, push("SCMPublishCommit", "", project, ""))
	wantIgnored(t, push("SCMPublishCommit", " ", "", "qits-ci-service"))
	for _, data := range []string{"", " ", "null", "[]", `"x"`, "{}", `{"name":null}`, `{"name":7}`,
		`{"name":"SCMPublishCommit"}`, `{"name":"SCMPublishCommit","payload":null}`,
		`{"name":"SCMPublishCommit","payload":""}`, `{"name":"SCMPublishCommit","payload":"null"}`,
		`{"name":"SCMPublishCommit","payload":[]}`, `{"name":"SCMPublishCommit","payload":{"repoId":7}}`,
		`{"Name":"SCMPublishCommit","payload":{"repoId":"repo-ci"}}`,
		`{"name":"SCMPublishCommit","payload":{"repoid":"repo-ci"}}`,
		`{"name":"SCMPublishCommit","payload":{"repoId":"repo-ci"}} x`} {
		wantIgnored(t, data)
	}
}

// Java: anObjectPayloadIsReadAsItIs
func TestAnObjectPayloadIsReadAsItIs(t *testing.T) {
	wantResolved(t, encode(fields{"name": "SCMPublishCommit", "payload": fields{"repoId": "repo-ci"}}), ci)
}

// Java: aUrlAddressesARepositoryByProjectIdOrSlugWithOrWithoutTheGitSuffix
func TestAURLAddressesARepositoryByProjectIDOrSlugWithOrWithoutTheGitSuffix(t *testing.T) {
	for _, c := range []struct {
		project, name string
		want          platform.Repo
	}{
		{project, "qits-ci-service", ci},
		{"qits", "qits-ci-service.git", ci},
		{"other-project", "qits-ci-service", other},
		{"qits", "qits-unknown", platform.Repo{}},
		{"nobody", "qits-ci-service", platform.Repo{}},
		// New: one suffix is dropped, not two, and nothing is not a name.
		{"qits", "qits-ci-service.git.git", platform.Repo{}},
		{"", "qits-ci-service", platform.Repo{}},
		{"qits", "", platform.Repo{}},
	} {
		if got, ok := catalog.ByAddress(c.project, c.name); got != c.want || ok != (c.want != platform.Repo{}) {
			t.Errorf("%s/%s is %v %v", c.project, c.name, got, ok)
		}
	}
}

// Java: everyLifecycleNameIsAcceptedAndFlagged
func TestEveryLifecycleNameIsAcceptedAndFlagged(t *testing.T) {
	for _, name := range []string{"RepositoryArchived", "RepositoryUnarchived", "RepositoryRenamed", "RepositoryDeleted"} {
		e, ok := ParseRepoEvent(lifecycle(name, "repo-ci", "qits", "archived_foo"))
		if !ok || !e.Lifecycle() || e != (RepoEvent{name, "repo-ci", "qits", "archived_foo"}) {
			t.Errorf("%s: %+v %v", name, e, ok)
		}
	}
	for _, name := range []string{"SCMPublishCommit", "SCMPublishTag", "SCMDeleteBranch", "SCMDeleteTag"} {
		if e, ok := ParseRepoEvent(push(name, "repo-ci", "", "")); !ok || e.Lifecycle() {
			t.Errorf("%s: %+v %v", name, e, ok)
		}
	}
}

// Java: aDeletionNamesTheRepositoryAsNameAndALeanLifecyclePayloadIsStillAccepted
func TestADeletionNamesTheRepositoryAsNameAndALeanLifecyclePayloadIsStillAccepted(t *testing.T) {
	e, ok := ParseRepoEvent(envelope("RepositoryDeleted", fields{"repositoryId": "r1", "name": "gone"}))
	if !ok || e.RepoName != "gone" {
		t.Error(e, ok)
	}
	if e, ok := ParseRepoEvent(`{"name":"RepositoryRenamed","payload":"{}"}`); !ok || !e.Lifecycle() {
		t.Error(e, ok)
	}
	wantIgnored(t, `{"name":"RepositoryRenamed","payload":"nope"}`)
	wantIgnored(t, `{"name":"RepositoryRenamed"}`)
}

// Java: anUnrelatedNameIsStillIgnored
func TestAnUnrelatedNameIsStillIgnored(t *testing.T) {
	wantIgnored(t, lifecycle("RepositoryCreated", "repo-ci", "qits", "foo"))
}

func TestALabelNamesWhatIsKnown(t *testing.T) {
	for want, e := range map[string]RepoEvent{
		"qits/a": {RepoID: "r", Project: "qits", RepoName: "a"}, "id r": {RepoID: "r", Project: "qits"},
		"an unnamed repository": {Project: "qits"},
	} {
		if e.Label() != want {
			t.Error(e.Label(), want)
		}
	}
}

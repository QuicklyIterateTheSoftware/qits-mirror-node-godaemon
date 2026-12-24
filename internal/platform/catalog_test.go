package platform

import (
	"strings"
	"testing"
)

func TestOfTwoRepositoriesWithOneIDTheLaterOneIsListedAndBothAreNamed(t *testing.T) {
	first, other, second := Repo{"r-1", "p", "a"}, Repo{"r-2", "p", "b"}, Repo{"r-1", "p", "c"}
	c := NewCatalog([]Repo{first, other, second}, nil, map[string]bool{"p": true}, true)
	wantRepos(t, c.All(), second, other)
	if got, ok := c.ByID("r-1"); !ok || got != second || c.Size() != 2 {
		t.Fatal(got, ok, c.Size())
	}
	wantAddress(t, c, "p", "a", first)
	wantRemovable(t, c, "p", "a", false)
	wantRemovable(t, c, "p", "c", false)
}

func TestACatalogThatKnowsNothingWholeRemovesNothing(t *testing.T) {
	c := NewCatalog(nil, nil, nil, false)
	wantRemovable(t, c, "p", "a", false)
	c = NewCatalog(nil, nil, map[string]bool{"p": false}, true)
	wantRemovable(t, c, "p", "a", false)
	wantRemovable(t, c, "q", "a", true)
}

func TestACatalogDoesNotChangeWithWhatItWasMadeOf(t *testing.T) {
	repos, slugs, whole := []Repo{{"r-1", "p", "a"}}, map[string]string{"s": "p"}, map[string]bool{"p": false}
	c := NewCatalog(repos, slugs, whole, false)
	repos[0], slugs["s"], whole["p"] = Repo{}, "q", true
	c.All()[0] = Repo{}
	wantAddress(t, c, "s", "a", Repo{"r-1", "p", "a"})
	wantRepos(t, c.All(), Repo{"r-1", "p", "a"})
	wantRemovable(t, c, "p", "b", false)
}

// Java: RepoResolutionTest.aRepositoryWhoseNameIsNotAPathSegmentIsRefused
func TestARepositoryWhoseNameIsNotAPathSegmentIsRefused(t *testing.T) {
	for _, name := range []string{"..", ".hidden", "a/b", "x.git", "", "a b", "a\n", "ä", strings.Repeat("a", 201)} {
		if r, err := NewRepo("id", "p", name); err == nil {
			t.Errorf("accepted %q as %v", name, r)
		}
		if name == "x.git" {
			continue
		}
		if r, err := NewRepo("id", name, "n"); err == nil {
			t.Errorf("accepted project %q as %v", name, r)
		}
	}
	if _, err := NewRepo("id", "p", strings.Repeat("a", 200)); err != nil {
		t.Error(err)
	}
}

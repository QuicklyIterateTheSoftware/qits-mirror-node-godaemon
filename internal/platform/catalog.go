package platform

import (
	"maps"
	"slices"
	"strings"
)

// Catalog is one reading of the listing: every repository the mirror is to hold.
// It never changes, so many goroutines may read one.
//
// The listing is the only signal that a mirror on disk is no longer wanted, so
// the catalog also knows which parts of it were read whole; see Removable.
type Catalog struct {
	repos           []Repo // one per id, in listing order
	byID            map[string]int
	byAddress       map[string]Repo
	projectIDBySlug map[string]string
	projectsWhole   map[string]bool
	listingWhole    bool
}

// NewCatalog takes every repository in listing order, each project's slug to its
// id, every project the projects listing named to whether its repositories were
// read whole, and whether the projects listing was. With nil and false for the
// last two nothing is removable.
//
// Of two repositories with one id, or with one address, the later one counts.
func NewCatalog(repos []Repo, projectIDBySlug map[string]string, projectsWhole map[string]bool, listingWhole bool) *Catalog {
	c := &Catalog{
		byID:            map[string]int{},
		byAddress:       map[string]Repo{},
		projectIDBySlug: maps.Clone(projectIDBySlug),
		projectsWhole:   maps.Clone(projectsWhole),
		listingWhole:    listingWhole,
	}
	for _, r := range repos {
		if at, again := c.byID[r.ID]; again {
			c.repos[at] = r
		} else {
			c.byID[r.ID] = len(c.repos)
			c.repos = append(c.repos, r)
		}
		c.byAddress[r.Label()] = r
	}
	return c
}

// All is every repository, in listing order.
func (c *Catalog) All() []Repo { return slices.Clone(c.repos) }

// Size is how many repositories All has.
func (c *Catalog) Size() int { return len(c.repos) }

// ByID finds a repository by the githost's storage id.
func (c *Catalog) ByID(id string) (Repo, bool) {
	at, ok := c.byID[id]
	if !ok {
		return Repo{}, false
	}
	return c.repos[at], true
}

// ByAddress finds the repository that a URL's two segments name: the project's
// id or slug, and the name with or without ".git".
func (c *Catalog) ByAddress(project, name string) (Repo, bool) {
	name = strings.TrimSuffix(name, ".git")
	if r, ok := c.byAddress[project+"/"+name]; ok {
		return r, true
	}
	id, ok := c.projectIDBySlug[project]
	if !ok {
		return Repo{}, false
	}
	r, ok := c.byAddress[id+"/"+name]
	return r, ok
}

// Resolve finds the repository an event is about: by its id, and by its address
// only when the id is unknown here. What the event does not say is "".
func (c *Catalog) Resolve(id, project, name string) (Repo, bool) {
	if r, ok := c.ByID(id); ok {
		return r, true
	}
	return c.ByAddress(project, name)
}

// Removable says whether the mirror <projectID>/<name>.git on disk may be
// deleted: the listing does not name it, and the part of the listing that would
// was read whole. That part is the project's own repository listing or, for a
// project that the projects listing does not name, the projects listing.
func (c *Catalog) Removable(projectID, name string) bool {
	if _, named := c.byAddress[projectID+"/"+name]; named {
		return false
	}
	if whole, named := c.projectsWhole[projectID]; named {
		return whole
	}
	return c.listingWhole
}

package store

import (
	"context"
	"strings"
)

// ProjectSlugs is the slug of each project a scan has heard of, by the key the
// rows of this service hold it under: its UUID when a scan before qits-4959
// heard of it first, else the slug itself.
type ProjectSlugs map[string]string

// Of is the slug of the project key names; nil when no scan has heard of it.
func (p ProjectSlugs) Of(key string) *string {
	if slug, ok := p[strings.TrimSpace(key)]; ok {
		return &slug
	}
	return nil
}

// Key is the key of the project slug names; "" when no scan has heard of it. A
// version before qits-4959, rolled back to, stores a second one for a project
// kept under its slug: the slug stays the key.
func (p ProjectSlugs) Key(slug string) string {
	if p[slug] == slug {
		return slug
	}
	found := ""
	for key, s := range p {
		if s == slug && (found == "" || key < found) {
			found = key
		}
	}
	return found
}

// GitProject is how the git host is asked for the project key names: by its
// slug, or as given while no scan has heard of one.
func (q *Queries) GitProject(ctx context.Context, key string) (string, error) {
	slugs, err := q.ProjectSlugs(ctx)
	if err != nil {
		return "", err
	}
	if slug := slugs.Of(key); slug != nil {
		return *slug, nil
	}
	return key, nil
}

// ProjectSlugs reads every project's slug in one query.
func (q *Queries) ProjectSlugs(ctx context.Context) (ProjectSlugs, error) {
	rows, err := q.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	out := make(ProjectSlugs, len(rows))
	for _, r := range rows {
		out[r.ID] = r.Slug
	}
	return out, nil
}

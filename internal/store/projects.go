package store

import (
	"context"
	"strings"
)

// ProjectSlugs is the slug of each project a scan has heard of, by its UUID.
type ProjectSlugs map[string]string

// Of is the slug of the project id names; nil when no scan has heard of it.
func (p ProjectSlugs) Of(id string) *string {
	if slug, ok := p[strings.TrimSpace(id)]; ok {
		return &slug
	}
	return nil
}

// ID is the UUID of the project slug names; "" when no scan has heard of it, or
// when it is stored for several.
func (p ProjectSlugs) ID(slug string) string {
	found := ""
	for id, s := range p {
		if s != slug {
			continue
		}
		if found != "" {
			return ""
		}
		found = id
	}
	return found
}

// GitProject is how the git host is asked for the project id names: by its
// slug, or as given while no scan has heard of one.
func (q *Queries) GitProject(ctx context.Context, id string) (string, error) {
	slugs, err := q.ProjectSlugs(ctx)
	if err != nil {
		return "", err
	}
	if slug := slugs.Of(id); slug != nil {
		return *slug, nil
	}
	return id, nil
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

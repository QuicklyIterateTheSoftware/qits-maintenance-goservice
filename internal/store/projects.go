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

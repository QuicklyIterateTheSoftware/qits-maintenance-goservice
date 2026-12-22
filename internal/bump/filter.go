package bump

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrProjectsUnreadable means a project's slug or name could not be looked up.
var ErrProjectsUnreadable = errors.New("the projects could not be read from qits-projects")

// ProjectReader finds the projects whose id, slug or name is wanted.
type ProjectReader interface {
	ProjectIDs(ctx context.Context, wanted string) ([]string, error)
}

// StandingFilter narrows the owed set to one project, one repository, or both.
// An empty field does not filter.
type StandingFilter struct {
	Project    string // id, slug or name
	Repository string // name or catalog id
}

// StandingOf is Standing with only the repositories f names. What the
// dispatcher decides is computed for the platform first, so the outcome, the
// summary, the capacity and what a bump waits on do not depend on f. Owed and
// Held count the listed rows. A name nobody knows lists nothing.
func (d *Dispatcher) StandingOf(ctx context.Context, f StandingFilter) (StandingDTO, error) {
	f.Project, f.Repository = strings.TrimSpace(f.Project), strings.TrimSpace(f.Repository)
	if f.Project == "" && f.Repository == "" {
		return d.Standing(ctx)
	}
	wanted, err := d.repositoriesOf(ctx, f)
	if err != nil {
		return StandingDTO{}, err
	}
	all, err := d.Standing(ctx)
	if err != nil {
		return StandingDTO{}, err
	}
	out := all
	out.Owed, out.Held = 0, 0
	out.Picks, out.Standing, out.Refused = []StandingPickDTO{}, []StandingEntryDTO{}, []string{}
	for _, p := range all.Picks {
		if wanted[p.Repository] {
			out.Picks = append(out.Picks, p)
		}
	}
	for _, e := range all.Standing {
		if !wanted[e.Repository] {
			continue
		}
		out.Standing = append(out.Standing, e)
		out.Owed++
		if e.Reason == "HELD" {
			out.Held++
		}
	}
	for _, r := range all.Refused {
		if wanted[r] {
			out.Refused = append(out.Refused, r)
		}
	}
	return out, nil
}

// repositoriesOf names the inventory's repositories f selects.
func (d *Dispatcher) repositoriesOf(ctx context.Context, f StandingFilter) (map[string]bool, error) {
	repos, err := d.Q.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	name := ""
	if f.Repository != "" {
		// Also finds a repository by its catalog id and by a former name.
		row, err := d.Q.ResolveCanonicalRepository(ctx, f.Repository)
		if err != nil {
			return nil, err
		}
		name = row.Repository
	}
	projects := map[string]bool{}
	if f.Project != "" {
		projects[f.Project] = true
		known := false
		for _, r := range repos {
			known = known || (r.Project != nil && *r.Project == f.Project)
		}
		// The inventory keeps the project's id. Anything else is looked up.
		if !known {
			if d.Projects == nil {
				return nil, fmt.Errorf("%w: qits-projects is not configured", ErrProjectsUnreadable)
			}
			ids, err := d.Projects.ProjectIDs(ctx, f.Project)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrProjectsUnreadable, err)
			}
			for _, id := range ids {
				projects[id] = true
			}
		}
	}
	out := map[string]bool{}
	for _, r := range repos {
		if f.Repository != "" && r.Name != name {
			continue
		}
		if f.Project != "" && (r.Project == nil || !projects[*r.Project]) {
			continue
		}
		out[r.Name] = true
	}
	return out, nil
}

package bump

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrProjectsUnreadable means a project's slug or name could not be looked up.
var ErrProjectsUnreadable = errors.New("the projects could not be read from qits-projects")

// ProjectReader finds the slugs of the projects whose slug or name is wanted.
type ProjectReader interface {
	ProjectSlugs(ctx context.Context, wanted string) ([]string, error)
}

// StandingFilter narrows the owed set to one project, one repository, or both.
// An empty field does not filter.
type StandingFilter struct {
	Project    string // slug or name, or the key its rows hold
	Repository string // name or catalog id
}

// StandingOf is Standing with only the repositories f names. What the
// dispatcher decides is computed for the platform first, so the outcome, the
// summary, the capacity and what a bump waits on do not depend on f. Owed and
// Held count the listed rows that are owed. A name nobody knows lists nothing.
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
		if e.Reason != "NEXT_RELEASE" {
			out.Owed++
		}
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
	projects := map[string]bool{} // by the key the rows hold
	if f.Project != "" {
		stored, err := d.Q.ProjectSlugs(ctx)
		if err != nil {
			return nil, err
		}
		wanted := []string{f.Project}
		if stored.Of(f.Project) == nil && stored.Key(f.Project) == "" {
			if d.Projects == nil {
				return nil, fmt.Errorf("%w: qits-projects is not configured", ErrProjectsUnreadable)
			}
			if wanted, err = d.Projects.ProjectSlugs(ctx, f.Project); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrProjectsUnreadable, err)
			}
		}
		for key, slug := range stored {
			projects[key] = slices.Contains(wanted, slug) || slices.Contains(wanted, key)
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

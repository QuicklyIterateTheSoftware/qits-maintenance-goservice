package server

import (
	"cmp"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

var (
	uuidForm = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	// A project's name may hold spaces.
	projectForm = regexp.MustCompile(`^[\pL\pN][\pL\pN ._-]{0,99}$`)
)

// projectKey is the key the inventory holds the project ref names under, by its
// slug or name. A UUID the inventory holds one under passes as it is and costs
// no call; qits-landing-app still sends it. When ref leads nowhere, the status
// of the refusal and why.
func (a *api) projectKey(ctx context.Context, ref string) (key string, status int, why string, err error) {
	key, _, status, why, err = a.projectRef(ctx, ref)
	return key, status, why, err
}

// projectRef resolves ref to both the inventory key and the project's slug.
func (a *api) projectRef(ctx context.Context, ref string) (key, slug string, status int, why string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", 0, "", nil
	}
	if !projectForm.MatchString(ref) {
		return "", "", http.StatusNotFound, "no such project", nil
	}
	isKey := uuidForm.MatchString(ref)
	var slugs []string
	if !isKey {
		if a.d.Projects == nil {
			return "", "", http.StatusServiceUnavailable, "qits-projects is not configured", nil
		}
		slugs, err = a.d.Projects.ProjectSlugs(ctx, ref)
		switch {
		case err != nil:
			logError(ctx, a.d.Log, "a project could not be looked up", err)
			return "", "", http.StatusServiceUnavailable, "qits-projects could not be asked for the project " + ref + "; try again shortly", nil
		case len(slugs) == 0:
			return "", "", http.StatusNotFound, "no project " + ref, nil
		case len(slugs) > 1:
			return "", "", http.StatusConflict, "several projects are named " + ref + "; give one of these slugs: " + strings.Join(slugs, ", "), nil
		}
	}
	stored, err := a.d.Inventory.Q.ProjectSlugs(ctx)
	switch {
	case err != nil:
		return "", "", 0, "", err
	case !isKey:
		return cmp.Or(stored.Key(slugs[0]), slugs[0]), slugs[0], 0, "", nil
	case stored.Of(ref) == nil:
		return "", "", http.StatusNotFound, "no project " + ref + " is known here; give its slug", nil
	}
	return ref, *stored.Of(ref), 0, "", nil
}

// artifactsOf keeps the artifacts a repository releases. It finds the
// repository by its name, a former name or its id; one nobody knows releases
// nothing.
func artifactsOf(ctx context.Context, q *store.Queries, all []graph.Artifact, repository string) ([]graph.Artifact, error) {
	repository = strings.TrimSpace(repository)
	if repository == "" {
		return all, nil
	}
	row, err := q.ResolveCanonicalRepository(ctx, repository)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(a graph.Artifact) bool {
		return a.Repository == nil || *a.Repository != row.Repository && *a.Repository != repository
	}), nil
}

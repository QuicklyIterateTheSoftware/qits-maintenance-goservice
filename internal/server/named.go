package server

import (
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

// projectID is the id of the project ref names, by its slug, name or id. An id
// passes as it is and costs no call. When ref leads nowhere, the status of the
// refusal and why.
func (a *api) projectID(ctx context.Context, ref string) (id string, status int, why string) {
	ref = strings.TrimSpace(ref)
	if ref == "" || uuidForm.MatchString(ref) {
		return ref, 0, ""
	}
	if !projectForm.MatchString(ref) {
		return "", http.StatusNotFound, "no such project"
	}
	if a.d.Projects == nil {
		return "", http.StatusServiceUnavailable, "qits-projects is not configured; give the project's id"
	}
	ids, err := a.d.Projects.ProjectIDs(ctx, ref)
	switch {
	case err != nil:
		logError(ctx, a.d.Log, "a project could not be looked up", err)
		return "", http.StatusServiceUnavailable, "qits-projects could not be asked for the project " + ref + "; try again shortly"
	case len(ids) == 0:
		return "", http.StatusNotFound, "no project " + ref
	case len(ids) > 1:
		return "", http.StatusConflict, "several projects are named " + ref + "; give a slug, or one of these ids: " + strings.Join(ids, ", ")
	}
	return ids[0], 0, ""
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

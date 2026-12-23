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
// passes as it is and costs no call. When ref leads nowhere, the refusal is
// written.
func projectID(w http.ResponseWriter, r *http.Request, d Deps, ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" || uuidForm.MatchString(ref) {
		return ref, true
	}
	if !projectForm.MatchString(ref) {
		writeError(w, http.StatusNotFound, "no such project")
		return "", false
	}
	if d.Projects == nil {
		writeError(w, http.StatusServiceUnavailable, "qits-projects is not configured; give the project's id")
		return "", false
	}
	ids, err := d.Projects.ProjectIDs(r.Context(), ref)
	switch {
	case err != nil:
		logError(r, d.Log, "a project could not be looked up", err)
		writeError(w, http.StatusServiceUnavailable, "qits-projects could not be asked for the project "+ref+"; try again shortly")
	case len(ids) == 0:
		writeError(w, http.StatusNotFound, "no project "+ref)
	case len(ids) > 1:
		writeError(w, http.StatusConflict, "several projects are named "+ref+"; give a slug, or one of these ids: "+strings.Join(ids, ", "))
	default:
		return ids[0], true
	}
	return "", false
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

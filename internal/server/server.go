// Package server wires the HTTP mux for qits-maintenance-goservice:
// health probes, OpenAPI docs, role-checked API routes, and the toggle-gated
// cutover proxy to legacy Java qits-maintenance.
package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-maintenance-goservice/docs"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/upstream"
)

var reFullSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

const maxDependencyChangeSHAs = 50

// Roles matching qits-maintenance-service's @RolesAllowed sets.
var (
	ReadRoles = []string{
		"qits:admin",
		"qits:admin-agent",
		"qits:desk-admin",
		"qits:desk",
		"qits:system",
		"qits:agent",
	}
	WriteRoles = []string{
		"qits:admin",
		"qits:admin-agent",
		"qits:desk-admin",
		"qits:desk",
		"qits:system",
	}
)

// Deps are the dependencies injected into the HTTP server.
type Deps struct {
	Auth   *auth.Validator
	Graph  graph.Service
	Reads  reads.Service
	Proxy  *upstream.Proxy
	Probes *health.Registry
	Log    *slog.Logger
}

// Mux is the subset of *http.ServeMux needed to register routes (compatible with contracts.Mux).
type Mux interface {
	Handle(pattern string, handler http.Handler)
}

// New builds the HTTP handler with httpx middleware and all /maintenance routes.
func New(d Deps) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d)
	return httpx.Middleware(mux)
}

// Register registers every route of the service on mux.
func Register(mux Mux, d Deps) {
	q := http.NewServeMux()
	if d.Probes != nil {
		d.Probes.Register(q)
	}
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, health.Response{Status: health.Up, Checks: []health.CheckResult{}})
	})
	mux.Handle("/maintenance/q/", http.StripPrefix("/maintenance", q))

	protect := func(roles []string, h http.Handler) http.Handler {
		if d.Auth != nil {
			h = d.Auth.Middleware(roles...)(h)
		}
		return h
	}
	gate := func(roles []string, goHandler http.HandlerFunc) http.Handler {
		var h http.Handler = goHandler
		if d.Proxy != nil {
			h = d.Proxy.Gate(h)
		}
		return protect(roles, h)
	}
	fallback := func(roles []string) http.Handler {
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if d.Proxy != nil && d.Proxy.Enabled() {
				d.Proxy.Forward(w, r)
				return
			}
			writeError(w, http.StatusNotImplemented, "not implemented yet in qits-maintenance-goservice")
		})
		return protect(roles, h)
	}

	// Graph & artifact endpoints implemented natively in PostgreSQL.
	mux.Handle("GET /maintenance/api/repositories/{name}/downstream", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		closure, err := d.Graph.Downstream(r.Context(), name)
		if err != nil {
			logError(d.Log, "downstream failed", err)
			writeError(w, http.StatusInternalServerError, "failed to compute downstream closure")
			return
		}
		writeJSON(w, http.StatusOK, closure)
	}))

	mux.Handle("GET /maintenance/api/dependencies/dependents", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		eco := strings.TrimSpace(r.URL.Query().Get("ecosystem"))
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if eco == "" || name == "" {
			writeError(w, http.StatusBadRequest, "ecosystem and name query parameters are required")
			return
		}
		all := strings.EqualFold(r.URL.Query().Get("all"), "true")
		resp, err := d.Graph.Dependents(r.Context(), eco, name, all)
		if err != nil {
			logError(d.Log, "dependents failed", err)
			writeError(w, http.StatusInternalServerError, "failed to query dependents")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/artifacts", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		items, err := d.Graph.Artifacts(r.Context())
		if err != nil {
			logError(d.Log, "list artifacts failed", err)
			writeError(w, http.StatusInternalServerError, "failed to list artifacts")
			return
		}
		writeJSON(w, http.StatusOK, items)
	}))

	mux.Handle("GET /maintenance/api/artifacts/versions", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		typ := strings.TrimSpace(r.URL.Query().Get("type"))
		if typ == "" {
			typ = strings.TrimSpace(r.URL.Query().Get("ecosystem"))
		}
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if typ == "" || name == "" {
			writeError(w, http.StatusBadRequest, "type and name query parameters are required")
			return
		}
		items, err := d.Graph.ArtifactVersions(r.Context(), typ, name)
		if err != nil {
			logError(d.Log, "list artifact versions failed", err)
			writeError(w, http.StatusInternalServerError, "failed to list artifact versions")
			return
		}
		writeJSON(w, http.StatusOK, items)
	}))

	mux.Handle("GET /maintenance/api/repositories/{name}/dependents", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		resp, err := d.Graph.RepositoryDependents(r.Context(), name)
		if err != nil {
			logError(d.Log, "repository dependents failed", err)
			writeError(w, http.StatusInternalServerError, "failed to query repository dependents")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/repositories/{name}/archive-blockers", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		resp, err := d.Graph.ArchiveBlockers(r.Context(), name)
		if err != nil {
			logError(d.Log, "archive blockers failed", err)
			writeError(w, http.StatusInternalServerError, "failed to compute archive blockers")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/dependency-changes", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		shas := r.URL.Query()["sha"]
		if len(shas) == 0 {
			writeError(w, http.StatusBadRequest, "name at least one commit: ?sha=<40-hex sha>")
			return
		}
		if len(shas) > maxDependencyChangeSHAs {
			writeError(w, http.StatusBadRequest, "at most 50 commits per call")
			return
		}
		for _, sha := range shas {
			if !reFullSHA.MatchString(sha) {
				writeError(w, http.StatusBadRequest, "not a full 40-hex commit sha: "+sha)
				return
			}
		}
		resp, err := d.Reads.DependencyChanges(r.Context(), shas)
		if err != nil {
			logError(d.Log, "dependency changes failed", err)
			writeError(w, http.StatusInternalServerError, "failed to read dependency changes")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/scans/{id}", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		resp, err := d.Reads.GetScan(r.Context(), id)
		if errors.Is(err, reads.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no such scan: "+id)
			return
		}
		if err != nil {
			logError(d.Log, "get scan failed", err)
			writeError(w, http.StatusInternalServerError, "failed to read scan")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/sbom-check", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		raw, err := d.Reads.LatestSbomCheckReport(r.Context())
		if errors.Is(err, reads.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no sbom check has run yet")
			return
		}
		if err != nil {
			logError(d.Log, "get sbom check failed", err)
			writeError(w, http.StatusInternalServerError, "failed to read sbom check report")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))

	// Remaining OpenAPI routes — wired for OpenAPI parity and toggle-gated proxy fallback
	// until each domain package lands in Go.
	mux.Handle("GET /maintenance/api/adoption/by-release", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/adoption/latest", fallback(ReadRoles))
	mux.Handle("POST /maintenance/api/artifacts/ingest", fallback(WriteRoles))
	mux.Handle("GET /maintenance/api/bumps", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/bumps/pending", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/bumps/standing", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/bumps/{id}", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/dependencies", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/deployed-pacts", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/deployed-pacts/interactions", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/pins", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/pins/images", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/repositories", fallback(ReadRoles))
	mux.Handle("GET /maintenance/api/repositories/{name}", fallback(ReadRoles))
	mux.Handle("POST /maintenance/api/sbom-check/runs", fallback(WriteRoles))
	mux.Handle("POST /maintenance/api/scans", fallback(WriteRoles))
	mux.Handle("GET /maintenance/api/userflows/traces", fallback(ReadRoles))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func logError(log *slog.Logger, msg string, err error) {
	if log != nil {
		log.Error(msg, "error", err)
	}
}

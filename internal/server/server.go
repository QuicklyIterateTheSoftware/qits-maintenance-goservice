// Package server wires the HTTP mux for qits-maintenance-goservice:
// health probes, OpenAPI docs, and role-checked API routes.
package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-maintenance-goservice/docs"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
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
	ReadWithCIRoles = []string{
		"qits:admin",
		"qits:admin-agent",
		"qits:desk-admin",
		"qits:desk",
		"qits:system",
		"qits:agent",
		"qits:ci-run",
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
	Auth          *auth.Validator
	Graph         graph.Service
	Reads         reads.Service
	Adoption      adoption.Service
	Inventory     inventory.Service
	DeployedPacts *deployedpacts.Service
	Sbom          sbom.Service
	SbomCheck     *sbomcheck.Service
	Scan          scan.Service
	Bumps         *bump.Dispatcher
	MemoryLimits  memlimit.Service
	Probes        *health.Registry
	Log           *slog.Logger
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
		return protect(roles, goHandler)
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
		if !knownDependencyEcosystem(eco) {
			writeError(w, http.StatusBadRequest, "unknown ecosystem '"+eco+"'")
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
		if !sbom.Addressable(typ) {
			writeError(w, http.StatusBadRequest, "unknown ecosystem '"+typ+"'")
			return
		}
		// A Go module is listed by its module path or by its declared name, as an ingest names it.
		name = d.Sbom.ArtifactName(strings.ToLower(typ), name)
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

	// Adoption endpoints (PostgreSQL recursive closure + SQL adoption matching + mt_latest_adoption).
	mux.Handle("GET /maintenance/api/adoption/by-release", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		repo := strings.TrimSpace(r.URL.Query().Get("repository"))
		ver := strings.TrimSpace(r.URL.Query().Get("version"))
		if repo == "" || ver == "" {
			writeError(w, http.StatusBadRequest, "a by-release lookup names both a repository and a version")
			return
		}
		resp, err := d.Adoption.ByRelease(r.Context(), repo, ver)
		if err != nil {
			logError(d.Log, "adoption by-release failed", err)
			writeError(w, http.StatusInternalServerError, "failed to compute release adoption")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/adoption/latest", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		project := strings.TrimSpace(r.URL.Query().Get("project"))
		resp, err := d.Adoption.Latest(r.Context(), project)
		if err != nil {
			logError(d.Log, "adoption latest failed", err)
			writeError(w, http.StatusInternalServerError, "failed to compute latest adoption")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	// Inventory, dependency, keep-set, and bump read endpoints.
	mux.Handle("GET /maintenance/api/repositories", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		resp, err := d.Inventory.Repositories(r.Context())
		if err != nil {
			logError(d.Log, "list repositories failed", err)
			writeError(w, http.StatusInternalServerError, "failed to list repositories")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/repositories/{name}", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		resp, err := d.Inventory.Repository(r.Context(), name)
		if err != nil {
			writeInventoryError(w, d.Log, "get repository failed", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/dependencies", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		nameGlob := r.URL.Query().Get("name")
		if strings.TrimSpace(nameGlob) == "" {
			nameGlob = "*"
		}
		kindRaw := strings.TrimSpace(r.URL.Query().Get("kind"))
		kind := ""
		if kindRaw != "" {
			upper := strings.ToUpper(kindRaw)
			if upper != pending.KindInternal && upper != pending.KindExternal {
				writeError(w, http.StatusBadRequest, "kind must be INTERNAL or EXTERNAL, not '"+kindRaw+"'")
				return
			}
			kind = upper
		}
		resp, err := d.Inventory.Dependencies(r.Context(), nameGlob, kind)
		if err != nil {
			logError(d.Log, "list dependencies failed", err)
			writeError(w, http.StatusInternalServerError, "failed to list dependencies")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/pins", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		resp, err := d.Inventory.Pins(r.Context())
		if err != nil {
			writeInventoryError(w, d.Log, "list dependency pins failed", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/pins/images", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		resp, err := d.Inventory.Images(r.Context())
		if err != nil {
			writeInventoryError(w, d.Log, "list image pins failed", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/bumps", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		repo := strings.TrimSpace(r.URL.Query().Get("repository"))
		limit := parseLimit(r.URL.Query().Get("limit"), 50)
		resp, err := d.Inventory.Bumps(r.Context(), repo, limit)
		if err != nil {
			logError(d.Log, "list bumps failed", err)
			writeError(w, http.StatusInternalServerError, "failed to list bumps")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/bumps/pending", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		limit := parseLimit(r.URL.Query().Get("limit"), 50)
		resp, err := d.Inventory.PendingBumps(r.Context(), limit)
		if err != nil {
			logError(d.Log, "list pending bumps failed", err)
			writeError(w, http.StatusInternalServerError, "failed to list pending bumps")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/bumps/{id}", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		resp, err := d.Inventory.Bump(r.Context(), id)
		if err != nil {
			writeInventoryError(w, d.Log, "get bump failed", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("POST /maintenance/api/artifacts/ingest", gate(WriteRoles, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
			Version   string `json:"version"`
		}
		if r.Body == nil || json.NewDecoder(r.Body).Decode(&req) != nil {
			writeError(w, http.StatusBadRequest, "an ingest names an ecosystem, a name and a version")
			return
		}
		if !sbom.Addressable(req.Ecosystem) {
			writeError(w, http.StatusBadRequest, "unknown ecosystem '"+req.Ecosystem+"'")
			return
		}
		typ := strings.ToLower(strings.TrimSpace(req.Ecosystem))
		name := strings.TrimSpace(req.Name)
		ver := strings.TrimSpace(req.Version)
		if name == "" || ver == "" {
			writeError(w, http.StatusBadRequest, "an ingest names both a name and a version")
			return
		}
		name = d.Sbom.ArtifactName(typ, name)
		id, err := d.Sbom.Requeue(r.Context(), typ, name, ver, nil)
		if err != nil {
			logError(d.Log, "ingest artifact sbom failed", err)
			writeError(w, http.StatusInternalServerError, "failed to queue sbom ingest")
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
	}))

	mux.Handle("GET /maintenance/api/deployed-pacts", gate(ReadWithCIRoles, func(w http.ResponseWriter, r *http.Request) {
		provider := r.URL.Query().Get("provider")
		resp, err := d.DeployedPacts.Of(r.Context(), provider)
		if err != nil {
			writeDeployedPactsError(w, d.Log, "list deployed pacts failed", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/deployed-pacts/interactions", gate(ReadWithCIRoles, func(w http.ResponseWriter, r *http.Request) {
		provider := r.URL.Query().Get("provider")
		resp, err := d.DeployedPacts.Interactions(r.Context(), provider)
		if err != nil {
			writeDeployedPactsError(w, d.Log, "list deployed pact interactions failed", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/userflows/traces", gate(ReadWithCIRoles, func(w http.ResponseWriter, r *http.Request) {
		consumer := r.URL.Query().Get("consumer")
		interaction := r.URL.Query().Get("interaction")
		resp, err := d.DeployedPacts.Traces(r.Context(), consumer, interaction)
		if err != nil {
			writeDeployedPactsError(w, d.Log, "list userflow traces failed", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("POST /maintenance/api/sbom-check/runs", gate(WriteRoles, func(w http.ResponseWriter, r *http.Request) {
		report, err := d.SbomCheck.Run(r.Context())
		if err != nil {
			if errors.Is(err, sbomcheck.ErrFailed) {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
			logError(d.Log, "run sbom check failed", err)
			writeError(w, http.StatusInternalServerError, "failed to run sbom check")
			return
		}
		writeJSON(w, http.StatusAccepted, report)
	}))

	mux.Handle("POST /maintenance/api/scans", gate(WriteRoles, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Scope      string `json:"scope"`
			Repository string `json:"repository"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&req)
		}
		scope := strings.ToUpper(strings.TrimSpace(req.Scope))
		if scope == "" {
			scope = "ALL"
		}
		if scope != "INTERNAL" && scope != "EXTERNAL" && scope != "ALL" {
			writeError(w, http.StatusBadRequest, "scope must be INTERNAL, EXTERNAL or ALL, not '"+req.Scope+"'")
			return
		}
		id, err := d.Scan.Request(r.Context(), scope, strings.TrimSpace(req.Repository), "MANUAL")
		if errors.Is(err, scan.ErrQueueFull) {
			writeError(w, http.StatusServiceUnavailable, "the work queue is full; scan "+id+" was closed FAILED")
			return
		}
		if err != nil {
			logError(d.Log, "request scan failed", err)
			writeError(w, http.StatusInternalServerError, "failed to queue scan")
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
	}))

	// The memory-limit decisions (qits-3831): a dry run, read-only.
	mux.Handle("GET /maintenance/api/memory-limits", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		if d.MemoryLimits.Files == nil || d.MemoryLimits.Reports == nil {
			writeError(w, http.StatusServiceUnavailable, "memory-limit decisions are not configured")
			return
		}
		resp, err := d.MemoryLimits.Decisions(r.Context(), r.URL.Query().Get("repository"))
		if err != nil {
			logError(d.Log, "memory-limit decisions failed", err)
			writeError(w, http.StatusServiceUnavailable, "memory-limit decisions could not be made: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.Handle("GET /maintenance/api/bumps/standing", gate(ReadRoles, func(w http.ResponseWriter, r *http.Request) {
		resp, err := d.Bumps.Standing(r.Context())
		if err != nil {
			logError(d.Log, "get bump standing failed", err)
			writeError(w, http.StatusInternalServerError, "failed to compute bump standing")
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))
}

// knownDependencyEcosystem reports whether eco names an ecosystem a dependency
// can be asked about: every SBOM-addressable artifact type plus gitlink.
func knownDependencyEcosystem(eco string) bool {
	return sbom.Addressable(eco) || strings.EqualFold(strings.TrimSpace(eco), version.EcosystemGitlink)
}

func writeDeployedPactsError(w http.ResponseWriter, log *slog.Logger, msg string, err error) {
	switch {
	case errors.Is(err, deployedpacts.ErrBadRequest):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, deployedpacts.ErrPactJarUnreadable):
		writeError(w, http.StatusBadGateway, err.Error())
	case errors.Is(err, deployedpacts.ErrDeploymentsDown):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		logError(log, msg, err)
		writeError(w, http.StatusInternalServerError, msg)
	}
}

func parseLimit(raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func writeInventoryError(w http.ResponseWriter, log *slog.Logger, msg string, err error) {
	switch {
	case errors.Is(err, inventory.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, inventory.ErrEmptyInventory),
		errors.Is(err, inventory.ErrEmptyImageKeepSet),
		errors.Is(err, inventory.ErrDeploymentsUnanswered),
		errors.Is(err, inventory.ErrUnrecordedDeployment):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		logError(log, msg, err)
		writeError(w, http.StatusInternalServerError, msg)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}

func logError(log *slog.Logger, msg string, err error) {
	if log != nil {
		log.Error(msg, "error", err)
	}
}

// Package server wires the HTTP mux for qits-maintenance-goservice:
// health probes, OpenAPI docs, and role-checked API routes.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-maintenance-goservice/docs"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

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
	Projects      bump.ProjectReader // nil without qits-projects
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

	require := func(...string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler { return next }
	}
	if d.Auth != nil {
		require = d.Auth.Middleware
	}
	a, gate := &api{d}, apicall.Roles(require, roles)
	apigen.RegisterAdoptionController(mux, a, gate, a.failed, wire)
	apigen.RegisterArtifactController(mux, a, gate, a.failed, wire)
	apigen.RegisterBumpController(mux, a, gate, a.failed, wire)
	apigen.RegisterDependencyController(mux, a, gate, a.failed, wire)
	apigen.RegisterDeployedPactsController(mux, a, gate, a.failed, wire)
	apigen.RegisterMemoryLimitController(mux, a, gate, a.failed, wire)
	apigen.RegisterPinsController(mux, a, gate, a.failed, wire)
	apigen.RegisterRepositoryController(mux, a, gate, a.failed, wire)
	apigen.RegisterSbomCheckController(mux, a, gate, a.failed, wire)
	apigen.RegisterScanController(mux, a, gate, a.failed, wire)
	apigen.RegisterUserflowTracesController(mux, a, gate, a.failed, wire)
}

// wire is how callers know this service: text after a body's JSON is left unread.
var wire = apicall.Options{TextAfterBody: true}

var roles = map[apicall.Operation][]string{
	apigen.OpGetAdoptionByRelease:         ReadRoles,
	apigen.OpListLatestAdoption:           ReadRoles,
	apigen.OpListArtifacts:                ReadRoles,
	apigen.OpListArtifactVersions:         ReadRoles,
	apigen.OpIngestArtifactSbom:           WriteRoles,
	apigen.OpGetBumpStanding:              ReadRoles,
	apigen.OpListDependencies:             ReadRoles,
	apigen.OpListDependencyDependents:     ReadRoles,
	apigen.OpListDeployedPacts:            ReadWithCIRoles,
	apigen.OpListDeployedPactInteractions: ReadWithCIRoles,
	apigen.OpListPactEdges:                ReadRoles,
	apigen.OpListUserflowTraces:           ReadWithCIRoles,
	apigen.OpGetMemoryLimits:              ReadRoles,
	apigen.OpListDependencyPins:           ReadRoles,
	apigen.OpListImagePins:                ReadRoles,
	apigen.OpListRepositories:             ReadRoles,
	apigen.OpGetRepository:                ReadRoles,
	apigen.OpGetRepositoryArchiveBlockers: ReadRoles,
	apigen.OpListRepositoryDependents:     ReadRoles,
	apigen.OpGetRepositoryDownstream:      ReadRoles,
	apigen.OpGetSbomCheckReport:           ReadRoles,
	apigen.OpRunSbomCheck:                 WriteRoles,
	apigen.OpRequestScan:                  WriteRoles,
	apigen.OpGetScan:                      ReadRoles,
}

// knownDependencyEcosystem reports whether eco names an ecosystem a dependency
// can be asked about: every SBOM-addressable artifact type plus gitlink.
func knownDependencyEcosystem(eco string) bool {
	return sbom.Addressable(eco) || strings.EqualFold(strings.TrimSpace(eco), version.EcosystemGitlink)
}

// failure is why an operation answers 500: what is logged, and what the caller reads.
type failure struct {
	log, text string
	err       error
}

func (f *failure) Error() string { return f.log + ": " + f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

// failed is the body of a 500.
func (a *api) failed(r *http.Request, err error) any {
	f := &failure{"request failed", "internal server error", err}
	errors.As(err, &f)
	logError(r.Context(), a.d.Log, f.log, f.err)
	return said(f.text)
}

func said(text string) apigen.Message { return apigen.Message{Message: text} }

// pactsStatus is the status of a refusal of the deployed pacts, 0 for any other error.
func pactsStatus(err error) int {
	switch {
	case errors.Is(err, deployedpacts.ErrBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, deployedpacts.ErrPactJarUnreadable):
		return http.StatusBadGateway
	case errors.Is(err, deployedpacts.ErrDeploymentsDown), errors.Is(err, deployedpacts.ErrSystemDown):
		return http.StatusServiceUnavailable
	}
	return 0
}

// inventoryStatus is the status of a refusal of the inventory, 0 for any other error.
func inventoryStatus(err error) int {
	switch {
	case errors.Is(err, inventory.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, inventory.ErrEmptyInventory),
		errors.Is(err, inventory.ErrEmptyImageKeepSet),
		errors.Is(err, inventory.ErrDeploymentsUnanswered),
		errors.Is(err, deployedpacts.ErrSystemDown), // the keep-set names the deployed pacts
		errors.Is(err, inventory.ErrUnrecordedDeployment),
		errors.Is(err, inventory.ErrReleaseUnanswered),
		errors.Is(err, inventory.ErrFoldUnread):
		return http.StatusServiceUnavailable
	}
	return 0
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// logError logs why a door failed the request of ctx. When its caller went away and err is
// that cancellation, nothing is broken, so it is logged at debug (qits-4743).
// A call beneath that was cancelled or timed out while the caller waits stays
// an error.
func logError(ctx context.Context, log *slog.Logger, msg string, err error) {
	if log == nil {
		return
	}
	if errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Canceled) {
		log.Debug(msg, "error", err)
		return
	}
	log.Error(msg, "error", err)
}

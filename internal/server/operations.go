package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
)

// maxBody bounds the bodies this service reads, which are a few fields.
const maxBody = 1 << 20

// api answers the operations of docs/openapi.yml.
type api struct{ d Deps }

func (a *api) GetRepositoryDownstream(ctx context.Context, call apigen.GetRepositoryDownstreamCall) (none apigen.GetRepositoryDownstreamAnswer, _ error) {
	closure, err := a.d.Graph.Downstream(ctx, call.Name())
	if err != nil {
		return none, &failure{"downstream failed", "failed to compute downstream closure", err}
	}
	return apigen.GetRepositoryDownstream200(downstreamOf(closure)), nil
}

func downstreamOf(c graph.DownstreamClosure) apigen.DownstreamDto {
	out := apigen.DownstreamDto{Repository: c.Repository, Downstream: c.Downstream}
	if c.Truncated {
		out.Truncated = &c.Truncated
	}
	return out
}

func (a *api) ListDependencyDependents(ctx context.Context, call apigen.ListDependencyDependentsCall) (none apigen.ListDependencyDependentsAnswer, _ error) {
	eco, name := strings.TrimSpace(call.Ecosystem()), strings.TrimSpace(call.Name())
	if eco == "" || name == "" {
		return apigen.ListDependencyDependents400(said("ecosystem and name query parameters are required")), nil
	}
	if !knownDependencyEcosystem(eco) {
		return apigen.ListDependencyDependents400(said("unknown ecosystem '" + eco + "'")), nil
	}
	resp, err := a.d.Graph.Dependents(ctx, eco, name, isTrue(call.All()))
	if err != nil {
		return none, &failure{"dependents failed", "failed to query dependents", err}
	}
	return apigen.ListDependencyDependents200(resp), nil
}

// isTrue reads a flag: true in any case. What is no boolean counts as false.
func isTrue(v *bool, err error) bool {
	var wrong *apicall.ParameterError
	return v != nil && *v || errors.As(err, &wrong) && strings.EqualFold(wrong.Value, "true")
}

func (a *api) ListArtifacts(ctx context.Context, call apigen.ListArtifactsCall) (none apigen.ListArtifactsAnswer, _ error) {
	items, err := a.d.Graph.Artifacts(ctx)
	if err == nil {
		items, err = artifactsOf(ctx, a.d.Inventory.Q, items, call.Repository())
	}
	if err != nil {
		return none, &failure{"list artifacts failed", "failed to list artifacts", err}
	}
	return apigen.ListArtifacts200(items), nil
}

func (a *api) ListArtifactVersions(ctx context.Context, call apigen.ListArtifactVersionsCall) (none apigen.ListArtifactVersionsAnswer, _ error) {
	typ := strings.TrimSpace(call.Type())
	if typ == "" {
		typ = strings.TrimSpace(call.Ecosystem())
	}
	name := strings.TrimSpace(call.Name())
	if typ == "" || name == "" {
		return apigen.ListArtifactVersions400(said("type and name query parameters are required")), nil
	}
	if !sbom.Addressable(typ) {
		return apigen.ListArtifactVersions400(said("unknown ecosystem '" + typ + "'")), nil
	}
	// A Go module is listed by its module path or by its declared name, as an ingest names it.
	name = a.d.Sbom.ArtifactName(strings.ToLower(typ), name)
	items, err := a.d.Graph.ArtifactVersions(ctx, typ, name)
	if err != nil {
		return none, &failure{"list artifact versions failed", "failed to list artifact versions", err}
	}
	return apigen.ListArtifactVersions200(items), nil
}

func (a *api) ListRepositoryDependents(ctx context.Context, call apigen.ListRepositoryDependentsCall) (none apigen.ListRepositoryDependentsAnswer, _ error) {
	resp, err := a.d.Graph.RepositoryDependents(ctx, call.Name())
	if err != nil {
		return none, &failure{"repository dependents failed", "failed to query repository dependents", err}
	}
	return apigen.ListRepositoryDependents200(resp), nil
}

func (a *api) GetRepositoryArchiveBlockers(ctx context.Context, call apigen.GetRepositoryArchiveBlockersCall) (none apigen.GetRepositoryArchiveBlockersAnswer, _ error) {
	resp, err := a.d.Graph.ArchiveBlockers(ctx, call.Name())
	if err != nil {
		return none, &failure{"archive blockers failed", "failed to compute archive blockers", err}
	}
	return apigen.GetRepositoryArchiveBlockers200(resp), nil
}

func (a *api) GetScan(ctx context.Context, call apigen.GetScanCall) (none apigen.GetScanAnswer, _ error) {
	resp, err := a.d.Reads.GetScan(ctx, call.ID())
	if errors.Is(err, reads.ErrNotFound) {
		return apigen.GetScan404(said("no such scan: " + call.ID())), nil
	}
	if err != nil {
		return none, &failure{"get scan failed", "failed to read scan", err}
	}
	return apigen.GetScan200(resp), nil
}

func (a *api) GetSbomCheckReport(ctx context.Context, _ apigen.GetSbomCheckReportCall) (none apigen.GetSbomCheckReportAnswer, _ error) {
	report, err := a.d.Reads.LatestSbomCheckReport(ctx)
	if errors.Is(err, reads.ErrNotFound) {
		return apigen.GetSbomCheckReport404(said("no sbom check has run yet")), nil
	}
	if err != nil {
		return none, &failure{"get sbom check failed", "failed to read sbom check report", err}
	}
	return apigen.GetSbomCheckReport200(report), nil
}

func (a *api) GetAdoptionByRelease(ctx context.Context, call apigen.GetAdoptionByReleaseCall) (none apigen.GetAdoptionByReleaseAnswer, _ error) {
	repo, ver := strings.TrimSpace(call.Repository()), strings.TrimSpace(call.Version())
	if repo == "" || ver == "" {
		return apigen.GetAdoptionByRelease400(said("a by-release lookup names both a repository and a version")), nil
	}
	resp, err := a.d.Adoption.ByRelease(ctx, repo, ver)
	if err != nil {
		return none, &failure{"adoption by-release failed", "failed to compute release adoption", err}
	}
	return apigen.GetAdoptionByRelease200(journeyOf(resp)), nil
}

func journeyOf(j adoption.JourneyDTO) apigen.AdoptionJourneyDto {
	return apigen.AdoptionJourneyDto{Repository: j.Repository, Version: j.Version, Packages: j.Packages, Adopters: j.Adopters}
}

func (a *api) ListLatestAdoption(ctx context.Context, call apigen.ListLatestAdoptionCall) (none apigen.ListLatestAdoptionAnswer, _ error) {
	project, status, why, err := a.projectKey(ctx, call.Project())
	if err != nil {
		return none, &failure{"adoption latest failed", "failed to compute latest adoption", err}
	}
	switch status {
	case http.StatusNotFound:
		return apigen.ListLatestAdoption404(said(why)), nil
	case http.StatusConflict:
		return apigen.ListLatestAdoption409(said(why)), nil
	case http.StatusServiceUnavailable:
		return apigen.ListLatestAdoption503(said(why)), nil
	}
	resp, err := a.d.Adoption.Latest(ctx, project)
	if err != nil {
		return none, &failure{"adoption latest failed", "failed to compute latest adoption", err}
	}
	return apigen.ListLatestAdoption200(resp), nil
}

func (a *api) ListRepositories(ctx context.Context, _ apigen.ListRepositoriesCall) (none apigen.ListRepositoriesAnswer, _ error) {
	resp, err := a.d.Inventory.Repositories(ctx)
	if err != nil {
		return none, &failure{"list repositories failed", "failed to list repositories", err}
	}
	return apigen.ListRepositories200(resp), nil
}

func (a *api) GetRepository(ctx context.Context, call apigen.GetRepositoryCall) (none apigen.GetRepositoryAnswer, _ error) {
	resp, err := a.d.Inventory.Repository(ctx, call.Name())
	if err == nil {
		return apigen.GetRepository200(resp), nil
	}
	switch inventoryStatus(err) {
	case 404:
		return apigen.GetRepository404(said(err.Error())), nil
	}
	return none, &failure{"get repository failed", "get repository failed", err}
}

func (a *api) ListDependencies(ctx context.Context, call apigen.ListDependenciesCall) (none apigen.ListDependenciesAnswer, _ error) {
	nameGlob := call.Name()
	if strings.TrimSpace(nameGlob) == "" {
		nameGlob = "*"
	}
	kind := strings.TrimSpace(call.Kind())
	upper := strings.ToUpper(kind)
	if kind != "" && upper != pending.KindInternal && upper != pending.KindExternal {
		return apigen.ListDependencies400(said("kind must be INTERNAL or EXTERNAL, not '" + kind + "'")), nil
	}
	resp, err := a.d.Inventory.Dependencies(ctx, nameGlob, upper)
	if err != nil {
		return none, &failure{"list dependencies failed", "failed to list dependencies", err}
	}
	return apigen.ListDependencies200(resp), nil
}

func (a *api) ListDependencyPins(ctx context.Context, _ apigen.ListDependencyPinsCall) (none apigen.ListDependencyPinsAnswer, _ error) {
	resp, err := a.d.Inventory.Pins(ctx)
	if err == nil {
		return apigen.ListDependencyPins200(resp), nil
	}
	switch inventoryStatus(err) {
	case 503:
		return apigen.ListDependencyPins503(said(err.Error())), nil
	}
	return none, &failure{"list dependency pins failed", "list dependency pins failed", err}
}

func (a *api) ListImagePins(ctx context.Context, _ apigen.ListImagePinsCall) (none apigen.ListImagePinsAnswer, _ error) {
	resp, err := a.d.Inventory.Images(ctx)
	if err == nil {
		return apigen.ListImagePins200(resp), nil
	}
	switch inventoryStatus(err) {
	case 503:
		return apigen.ListImagePins503(said(err.Error())), nil
	}
	return none, &failure{"list image pins failed", "list image pins failed", err}
}

func (a *api) IngestArtifactSbom(ctx context.Context, call apigen.IngestArtifactSbomCall) (none apigen.IngestArtifactSbomAnswer, _ error) {
	req, err := call.Body(maxBody)
	var ecosystem string
	if err == nil && len(req.Ecosystem) > 0 {
		err = json.Unmarshal(req.Ecosystem, &ecosystem)
	}
	if err != nil {
		return apigen.IngestArtifactSbom400(said("an ingest names an ecosystem, a name and a version")), nil
	}
	if !sbom.Addressable(ecosystem) {
		return apigen.IngestArtifactSbom400(said("unknown ecosystem '" + ecosystem + "'")), nil
	}
	typ := strings.ToLower(strings.TrimSpace(ecosystem))
	name, ver := strings.TrimSpace(req.Name), strings.TrimSpace(req.Version)
	if name == "" || ver == "" {
		return apigen.IngestArtifactSbom400(said("an ingest names both a name and a version")), nil
	}
	name = a.d.Sbom.ArtifactName(typ, name)
	id, err := a.d.Sbom.Requeue(ctx, typ, name, ver, nil)
	if err != nil {
		return none, &failure{"ingest artifact sbom failed", "failed to queue sbom ingest", err}
	}
	return apigen.IngestArtifactSbom202(apigen.QueuedDto{ID: id}), nil
}

func (a *api) ListDeployedPacts(ctx context.Context, call apigen.ListDeployedPactsCall) (none apigen.ListDeployedPactsAnswer, _ error) {
	resp, err := a.d.DeployedPacts.Of(ctx, call.Provider())
	if err == nil {
		return apigen.ListDeployedPacts200(resp), nil
	}
	switch pactsStatus(err) {
	case 400:
		return apigen.ListDeployedPacts400(said(err.Error())), nil
	case 503:
		return apigen.ListDeployedPacts503(said(err.Error())), nil
	}
	return none, &failure{"list deployed pacts failed", "list deployed pacts failed", err}
}

func (a *api) ListDeployedPactInteractions(ctx context.Context, call apigen.ListDeployedPactInteractionsCall) (none apigen.ListDeployedPactInteractionsAnswer, _ error) {
	resp, err := a.d.DeployedPacts.Interactions(ctx, call.Provider())
	if err == nil {
		return apigen.ListDeployedPactInteractions200(resp), nil
	}
	switch pactsStatus(err) {
	case 400:
		return apigen.ListDeployedPactInteractions400(said(err.Error())), nil
	case 502:
		return apigen.ListDeployedPactInteractions502(said(err.Error())), nil
	case 503:
		return apigen.ListDeployedPactInteractions503(said(err.Error())), nil
	}
	return none, &failure{"list deployed pact interactions failed", "list deployed pact interactions failed", err}
}

func (a *api) ListPactEdges(ctx context.Context, call apigen.ListPactEdgesCall) (none apigen.ListPactEdgesAnswer, _ error) {
	projectKey, projectSlug, status, why, err := a.projectRef(ctx, call.Project())
	if err != nil {
		return none, &failure{"list pact edges failed", "failed to list pact edges", err}
	}
	switch status {
	case http.StatusNotFound:
		return apigen.ListPactEdges404(said(why)), nil
	case http.StatusConflict:
		return apigen.ListPactEdges409(said(why)), nil
	case http.StatusServiceUnavailable:
		return apigen.ListPactEdges503(said(why)), nil
	}
	resp, err := a.d.Reads.ListPactEdges(ctx, projectKey, projectSlug)
	if err != nil {
		return none, &failure{"list pact edges failed", "failed to list pact edges", err}
	}
	return apigen.ListPactEdges200(resp), nil
}

func (a *api) ListUserflowTraces(ctx context.Context, call apigen.ListUserflowTracesCall) (none apigen.ListUserflowTracesAnswer, _ error) {
	resp, err := a.d.DeployedPacts.Traces(ctx, call.Consumer(), call.Interaction())
	if err == nil {
		return apigen.ListUserflowTraces200(resp), nil
	}
	switch pactsStatus(err) {
	case 400:
		return apigen.ListUserflowTraces400(said(err.Error())), nil
	case 503:
		return apigen.ListUserflowTraces503(said(err.Error())), nil
	}
	return none, &failure{"list userflow traces failed", "list userflow traces failed", err}
}

func (a *api) RunSbomCheck(ctx context.Context, _ apigen.RunSbomCheckCall) (none apigen.RunSbomCheckAnswer, _ error) {
	report, err := a.d.SbomCheck.Run(ctx)
	if errors.Is(err, sbomcheck.ErrFailed) {
		return apigen.RunSbomCheck502(said(err.Error())), nil
	}
	if err != nil {
		return none, &failure{"run sbom check failed", "failed to run sbom check", err}
	}
	return apigen.RunSbomCheck202(report), nil
}

func (a *api) RequestScan(ctx context.Context, call apigen.RequestScanCall) (none apigen.RequestScanAnswer, _ error) {
	// A body that cannot be read asks for what none asks for: everything.
	var asked, repository string
	if req, err := call.Body(maxBody); err == nil && req != nil {
		_ = json.Unmarshal(req.Scope, &asked)
		_ = json.Unmarshal(req.Repository, &repository)
	}
	scope := strings.ToUpper(strings.TrimSpace(asked))
	if scope == "" {
		scope = "ALL"
	}
	if scope != "INTERNAL" && scope != "EXTERNAL" && scope != "ALL" {
		return apigen.RequestScan400(said("scope must be INTERNAL, EXTERNAL or ALL, not '" + asked + "'")), nil
	}
	id, err := a.d.Scan.Request(ctx, scope, strings.TrimSpace(repository), "MANUAL")
	if errors.Is(err, scan.ErrQueueFull) {
		return apigen.RequestScan503(said("the work queue is full; scan " + id + " was closed FAILED")), nil
	}
	if err != nil {
		return none, &failure{"request scan failed", "failed to queue scan", err}
	}
	return apigen.RequestScan202(apigen.QueuedDto{ID: id}), nil
}

// GetMemoryLimits is the memory-limit decisions (qits-3831): a dry run, read-only.
func (a *api) GetMemoryLimits(ctx context.Context, call apigen.GetMemoryLimitsCall) (none apigen.GetMemoryLimitsAnswer, _ error) {
	if a.d.MemoryLimits.Files == nil || a.d.MemoryLimits.Reports == nil {
		return apigen.GetMemoryLimits503(said("memory-limit decisions are not configured")), nil
	}
	decided, err := a.d.MemoryLimits.DecisionsOf(ctx, call.Repository(), call.Application())
	if err != nil {
		logError(ctx, a.d.Log, "memory-limit decisions failed", err)
		return apigen.GetMemoryLimits503(said("memory-limit decisions could not be made: " + err.Error())), nil
	}
	resp, err := memoryLimitsOf(decided)
	if err != nil {
		return none, &failure{"memory-limit decisions failed", "memory-limit decisions could not be written", err}
	}
	return apigen.GetMemoryLimits200(resp), nil
}

func memoryLimitsOf(a memlimit.Answer) (out apigen.MemoryLimitsDto, err error) {
	at, err := time.Parse(time.RFC3339, a.EvaluatedAt)
	if err != nil {
		return out, err
	}
	out = apigen.MemoryLimitsDto{
		EvaluatedAt: at,
		Window:      apigen.MemoryLimitWindowDto(a.Window),
		Budget: apigen.MemoryLimitBudgetDto{
			NodeBytes: a.Budget.NodeBytes, Percent: int32(a.Budget.Percent), BudgetBytes: a.Budget.Bytes, MaxLimitBytes: a.Budget.MaxLimit,
			DeclaredBytes: a.Budget.DeclaredBytes, AfterRaisesBytes: a.Budget.AfterRaisesBytes,
		},
		Decisions: make([]apigen.MemoryLimitDecisionDto, 0, len(a.Decisions)),
		Unclaimed: make([]apigen.MemoryLimitUnclaimedDto, 0, len(a.Unclaimed)),
	}
	for _, d := range a.Decisions {
		dto, err := decisionOf(d)
		if err != nil {
			return out, err
		}
		out.Decisions = append(out.Decisions, dto)
	}
	for _, u := range a.Unclaimed {
		out.Unclaimed = append(out.Unclaimed, apigen.MemoryLimitUnclaimedDto(u))
	}
	return out, nil
}

func decisionOf(d memlimit.Decision) (none apigen.MemoryLimitDecisionDto, _ error) {
	seen, err := timeOf(d.VersionFirstSeenAt)
	if err != nil {
		return none, err
	}
	opens, err := timeOf(d.GateOpensAt)
	if err != nil {
		return none, err
	}
	return apigen.MemoryLimitDecisionDto{
		Repository: d.Repository, File: d.File, Application: d.Application,
		Current: d.Current, CurrentBytes: d.CurrentBytes, Proposed: d.Proposed, ProposedBytes: d.ProposedBytes,
		Step: d.Step, Reason: d.Reason, HeldBecause: d.HeldBecause, Explanation: d.Explanation,
		PeakBytes: d.PeakBytes, WorkingSetPeakBytes: d.WorkingSetPeakBytes, EffectivePeakBytes: d.EffectivePeakBytes, HeadroomBytes: d.HeadroomBytes,
		OomKills: d.OOMKills, LimitHits: d.LimitHits, SqueezedDays: int32(d.SqueezedDays), Window: apigen.MemoryLimitWindowDto(d.Window),
		Version: d.Version, VersionFirstSeenAt: seen, FirstSeenEstimated: d.FirstSeenEstimated, GateOpensAt: opens,
		Floor: d.Floor, Problem: d.Problem,
	}, nil
}

func timeOf(text *string) (*time.Time, error) {
	if text == nil {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, *text)
	return &t, err
}

func (a *api) GetBumpStanding(ctx context.Context, call apigen.GetBumpStandingCall) (none apigen.GetBumpStandingAnswer, _ error) {
	resp, err := a.d.Bumps.StandingOf(ctx, bump.StandingFilter{Project: call.Project(), Repository: call.Repository()})
	if errors.Is(err, bump.ErrProjectsUnreadable) {
		logError(ctx, a.d.Log, "get bump standing failed", err)
		return apigen.GetBumpStanding503(said(bump.ErrProjectsUnreadable.Error())), nil
	}
	if err != nil {
		return none, &failure{"get bump standing failed", "failed to compute bump standing", err}
	}
	return apigen.GetBumpStanding200(resp), nil
}

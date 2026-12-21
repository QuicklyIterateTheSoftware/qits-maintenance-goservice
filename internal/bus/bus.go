// Package bus wires the durable eventstream consumers of qits-maintenance
// (preserving the exact consumer IDs of qits-maintenance-service), the release
// ledger's own consumers (qits-4316) and the certificate-reload listener.
package bus

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// Exact consumer IDs matching qits-maintenance-service.
const (
	ConsumerInternalLatest      = "maintenance-internal-latest"
	ConsumerBranchTracking      = "maintenance-branch-tracking"
	ConsumerReleaseFinalized    = "maintenance-release-finalized"
	ConsumerReleaseReleased     = "maintenance-release-released"
	ConsumerRepositoryLifecycle = "maintenance-repository-lifecycle"
	ConsumerCertificates        = "maintenance-certificates"
	// ConsumerMemoryLimit hears every deploy, so the memory-limit check
	// runs after it (qits-3831).
	ConsumerMemoryLimit = "maintenance-memory-limit"
)

// Deps are the services the eventstream listeners write through.
type Deps struct {
	Q              *store.Queries
	Graph          graph.Service
	Sbom           sbom.Service
	Scan           scan.Service
	Certificate    *tlscert.Holder
	GoModulePrefix string
	// OnDeploy hands a DeploymentActive to the memory-limit trigger
	// (qits-3831). It must not block: the check calls other services.
	OnDeploy func(application string, finishedAt time.Time)
	// Backfill, when set, adds the one-off release-ledger backfill consumer
	// (qits-4316). TODO(qits-4326): remove with it.
	Backfill *LedgerBackfill
	Log      *slog.Logger
}

// Listeners returns all durable eventstream listeners for qits-maintenance-goservice.
func Listeners(d Deps) []eventstream.Listener {
	list := []eventstream.Listener{
		{
			ConsumerID: ConsumerInternalLatest,
			Names:      []string{"SoftwareRelease"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return handleSoftwareRelease(ctx, d, f)
			},
		},
		{
			ConsumerID: ConsumerBranchTracking,
			Names:      []string{"SCMPush", "SCMBranchCreated", "SCMBranchDeleted", "SCMRelease"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return handleScmEvent(ctx, d, f)
			},
		},
		{
			ConsumerID: ConsumerReleaseLedger,
			Names:      []string{"SCMRelease"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return handleReleaseLedger(ctx, d, f)
			},
		},
		{
			ConsumerID: ConsumerReleaseFinalized,
			Names:      []string{"ReleaseRequestStateChanged"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return handleReleaseFinalized(ctx, d, f)
			},
		},
		{
			ConsumerID: ConsumerReleaseReleased,
			Names:      []string{"ReleaseRequestStateChanged"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				// Preserves the durable watermark after release trains retired.
				return nil
			},
		},
		{
			ConsumerID: ConsumerRepositoryLifecycle,
			Names:      []string{"RepositoryArchived", "RepositoryRenamed", "RepositoryDeleted"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return handleRepositoryLifecycle(ctx, d, f)
			},
		},
		{
			ConsumerID: ConsumerMemoryLimit,
			Names:      []string{"DeploymentActive"},
			Handle: func(_ context.Context, _ pgx.Tx, f eventstream.Frame) error {
				handleDeploymentActive(d, f)
				return nil
			},
		},
	}
	if d.Backfill != nil {
		list = append(list, eventstream.Listener{
			ConsumerID:      ConsumerReleaseLedgerBackfill,
			Names:           []string{"SCMRelease"},
			ReplayFromEpoch: true,
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return d.Backfill.handle(ctx, f)
			},
		})
	}
	if d.Certificate != nil {
		list = append(list, eventstream.Listener{
			ConsumerID: ConsumerCertificates,
			Names:      []string{tlscert.EventIssued, tlscert.EventExpiring},
			Handle: func(_ context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return d.Certificate.HandleEvent(f.Name, []byte(f.Payload))
			},
		})
	}
	return list
}

// handleDeploymentActive reads qits-deployments' DeploymentActive: the
// application deployed and, when the payload carries it, when the deploy
// finished (else when the event occurred).
func handleDeploymentActive(d Deps, f eventstream.Frame) {
	if d.OnDeploy == nil {
		return
	}
	var p struct {
		ApplicationName string `json:"applicationName"`
		FinishedAt      string `json:"finishedAt"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return
	}
	app := strings.TrimSpace(p.ApplicationName)
	if app == "" {
		return
	}
	at := f.OccurredAt
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(p.FinishedAt)); err == nil {
		at = t
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	d.OnDeploy(app, at.UTC())
}

func handleSoftwareRelease(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		PackageType string `json:"packageType"`
		PackageName string `json:"packageName"`
		Version     string `json:"version"`
		Repository  string `json:"repository"`
		ProjectID   string `json:"projectId"`
		Section     string `json:"section"`
		RunID       string `json:"runId"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil // Malformed payload is logged & settled, matching Java policy.
	}
	typ := strings.ToLower(strings.TrimSpace(p.PackageType))
	name := strings.TrimSpace(p.PackageName)
	ver := strings.TrimSpace(p.Version)
	repoRaw := strings.TrimSpace(p.Repository)
	if typ == "" || name == "" || ver == "" {
		return nil
	}
	if typ == version.EcosystemGo && d.GoModulePrefix != "" && !strings.HasPrefix(name, d.GoModulePrefix+"/") {
		name = d.GoModulePrefix + "/" + name
	}

	now := time.Now().UTC()
	occurred := f.OccurredAt
	if occurred.IsZero() {
		occurred = now
	}

	// Resolve canonical repo name for mt_artifact when known.
	canonicalRepo := repoRaw
	if repoRaw != "" {
		if resolved, err := d.Q.ResolveCanonicalRepository(ctx, repoRaw); err == nil && resolved.Repository != "" {
			canonicalRepo = resolved.Repository
		}
	}

	origin := sbom.ReleaseOrigin{
		ProjectID: optStr(p.ProjectID),
		Section:   optStr(p.Section),
		RunID:     optUUID(p.RunID),
	}
	if sbom.Addressable(typ) {
		_, _ = d.Sbom.Announced(ctx, typ, name, ver, optStr(canonicalRepo), occurred, origin)
	}

	// Record published artifact for finalization adoption gate (non-daemon ecosystems).
	if eco, ok := pending.KnownEcosystem(typ); ok && eco != version.EcosystemGitlink && repoRaw != "" {
		var adoptedAt *time.Time
		if hasFin, err := d.Q.HasFinalizedRelease(ctx, store.HasFinalizedReleaseParams{Repository: repoRaw, Version: ver}); err == nil && hasFin {
			adoptedAt = &now
			advanceLatestForward(ctx, d, eco, name, ver, "event:"+f.ID, now)
		}
		_ = d.Q.UpsertPublishedArtifact(ctx, store.UpsertPublishedArtifactParams{
			ID:          uuid.NewString(),
			Repository:  repoRaw,
			Ecosystem:   eco,
			Name:        name,
			Version:     ver,
			PublishedAt: occurred,
			AdoptedAt:   adoptedAt,
		})
	}
	_, _ = d.Q.BumpAdoptionGeneration(ctx)
	return nil
}

func handleReleaseFinalized(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		State    string `json:"state"`
		RepoID   string `json:"repoId"`
		RepoName string `json:"repoName"`
		Version  string `json:"version"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(p.State), "FINALIZED") {
		return nil
	}
	// A finalize is what moves main: the release tag is merged into it then,
	// and qits-githost publishes no SCMPush for that merge. Rescan the
	// repository so its main pins (and the GC keeps read from them) follow.
	if name := strings.TrimSpace(p.RepoName); name != "" {
		_, _ = d.Scan.Request(ctx, "INTERNAL", name, "EVENT")
	}
	repoID := strings.TrimSpace(p.RepoID)
	ver := strings.TrimSpace(p.Version)
	if repoID == "" || ver == "" {
		return nil
	}
	now := time.Now().UTC()
	_ = d.Q.UpsertFinalizedRelease(ctx, store.UpsertFinalizedReleaseParams{
		ID:          uuid.NewString(),
		Repository:  repoID,
		Version:     ver,
		FinalizedAt: now,
	})
	rows, err := d.Q.ListUnadoptedPublishedByRelease(ctx, store.ListUnadoptedPublishedByReleaseParams{
		Repository: repoID,
		Version:    ver,
	})
	if err == nil {
		for _, r := range rows {
			advanceLatestForward(ctx, d, r.Ecosystem, r.Name, r.Version, "event:"+f.ID, now)
			_ = d.Q.MarkPublishedArtifactAdopted(ctx, store.MarkPublishedArtifactAdoptedParams{
				ID:        r.ID,
				AdoptedAt: &now,
			})
		}
	}
	_, _ = d.Q.BumpAdoptionGeneration(ctx)
	return nil
}

// handleScmEvent rescans a repository a release or a push to main changed. The
// release's ledger row and pins are maintenance-release-ledger's to record
// (handleReleaseLedger), never a bare row here: a row without its pins is
// what blinds the heal (qits-4316).
func handleScmEvent(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		RepositoryName string `json:"repositoryName"`
		Branch         string `json:"branch"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil
	}
	repo := strings.TrimSpace(p.RepositoryName)
	if repo == "" {
		return nil
	}
	switch f.Name {
	case "SCMRelease":
		_, _ = d.Scan.Request(ctx, "INTERNAL", repo, "EVENT")
	case "SCMPush":
		if strings.TrimSpace(p.Branch) == "main" {
			_, _ = d.Scan.Request(ctx, "INTERNAL", repo, "EVENT")
		}
	}
	return nil
}

// handleRepositoryLifecycle reads qits-githost's payloads: RepositoryArchived
// and RepositoryRenamed carry oldName and newName, RepositoryDeleted carries
// repositoryId and, when the row had one, name.
func handleRepositoryLifecycle(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		RepositoryID string `json:"repositoryId"`
		Name         string `json:"name"`
		NewName      string `json:"newName"`
		OldName      string `json:"oldName"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil
	}
	switch f.Name {
	case "RepositoryArchived":
		if old := strings.TrimSpace(p.OldName); old != "" {
			retire(ctx, d, []string{old}, "ARCHIVED")
		}
		if nw := strings.TrimSpace(p.NewName); nw != "" {
			_, _ = d.Scan.Request(ctx, "INTERNAL", nw, "EVENT")
		}
	case "RepositoryDeleted":
		var names []string
		if name := strings.TrimSpace(p.Name); name != "" {
			names = []string{name}
		} else if id := strings.TrimSpace(p.RepositoryID); id != "" {
			names, _ = d.Q.ListRepositoryNamesByCatalogID(ctx, id)
		}
		if len(names) > 0 {
			retire(ctx, d, names, "ABSENT")
		}
	case "RepositoryRenamed":
		if old := strings.TrimSpace(p.OldName); old != "" {
			_ = d.Q.SetRepositoryStatus(ctx, store.SetRepositoryStatusParams{Name: old, Status: "ABSENT"})
		}
		if nw := strings.TrimSpace(p.NewName); nw != "" {
			_, _ = d.Scan.Request(ctx, "INTERNAL", nw, "EVENT")
		}
	}
	return nil
}

// retire gives each row the status and drops its pins and groups, as the
// scan does for an archived or undeclared repository.
func retire(ctx context.Context, d Deps, names []string, status string) {
	for _, name := range names {
		_ = d.Q.SetRepositoryStatus(ctx, store.SetRepositoryStatusParams{Name: name, Status: status})
		_ = d.Q.DeletePinsByRepository(ctx, name)
		_ = d.Q.DeleteGroupsByRepository(ctx, name)
		_ = d.Q.DeleteDeploymentFilesByRepository(ctx, name)
		_ = d.Q.DeleteMemoryLimitStateByRepository(ctx, name)
	}
	_ = d.Graph.RefreshEdges(ctx)
	_, _ = d.Q.BumpAdoptionGeneration(ctx)
}

func advanceLatestForward(ctx context.Context, d Deps, eco, name, newVer, sourceURL string, now time.Time) {
	existing, err := d.Q.GetLatest(ctx, store.GetLatestParams{Lower: eco, Name: name})
	if err == nil && existing.Latest != nil && !version.Newer(eco, *existing.Latest, newVer) {
		return
	}
	_ = d.Q.UpsertLatest(ctx, store.UpsertLatestParams{
		ID:        uuid.NewString(),
		Ecosystem: eco,
		Name:      name,
		Latest:    &newVer,
		CheckedAt: now,
		SourceUrl: optStr(sourceURL),
		Error:     nil,
	})
}

// optUUID keeps a run id only when it is a UUID: mt_artifact.run_id is a uuid
// column, and a run id that is not one would fail the whole insert and lose
// the artifact row with it. The id is dropped, the release is still recorded.
func optUUID(s string) *string {
	t := optStr(s)
	if t == nil {
		return nil
	}
	if _, err := uuid.Parse(*t); err != nil {
		return nil
	}
	return t
}

func optStr(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

package sbom

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// Outcome classifies an SBOM fetch from qits-artifacts.
type Outcome int

const (
	OutcomeFound Outcome = iota
	OutcomeMissing
	OutcomeFailed
	OutcomeUnreachable
)

// FetchAnswer is the result of fetching one SBOM document.
type FetchAnswer struct {
	Outcome Outcome
	Body    []byte
	URL     string
	Reason  string
}

// Fetcher reads raw CycloneDX SBOM JSON from qits-artifacts.
type Fetcher interface {
	FetchSbom(ctx context.Context, artifactType, name, ver string) FetchAnswer
}

// AddressableTypes are the 5 SBOM-addressable artifact types.
var AddressableTypes = []string{
	version.EcosystemMaven,
	version.EcosystemNPM,
	version.EcosystemDocker,
	version.EcosystemGo,
	"daemon",
}

// Addressable reports whether typ is an SBOM-addressable artifact type.
func Addressable(typ string) bool {
	t := strings.ToLower(strings.TrimSpace(typ))
	for _, allowed := range AddressableTypes {
		if t == allowed {
			return true
		}
	}
	return false
}

// ReleaseOrigin holds optional provenance attached to an announced artifact.
type ReleaseOrigin struct {
	ProjectID *string
	Section   *string
	RunID     *string
}

// Service manages SBOM ingestion and derived graph refreshes.
type Service struct {
	Q               *store.Queries
	Graph           graph.Service
	Fetcher         Fetcher
	Submit          func(label string, fn func(context.Context))
	GoModulePrefix  string
	Clock           func() time.Time
	Log             *slog.Logger
}

func (s Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// ArtifactName applies the Go module prefix to bare go artifact names (qits-3180).
func (s Service) ArtifactName(typ, name string) string {
	if strings.ToLower(strings.TrimSpace(typ)) != version.EcosystemGo {
		return name
	}
	prefix := strings.TrimSpace(s.GoModulePrefix)
	if prefix == "" || strings.HasPrefix(name, prefix+"/") {
		return name
	}
	return prefix + "/" + name
}

// Announced records a PENDING mt_artifact row and submits async ingestion.
func (s Service) Announced(ctx context.Context, typ, name, ver string, repo *string, occurredAt time.Time, origin ReleaseOrigin) (string, error) {
	id, err := s.Q.UpsertArtifact(ctx, store.UpsertArtifactParams{
		ID:         uuid.NewString(),
		Ecosystem:  strings.ToLower(strings.TrimSpace(typ)),
		Name:       name,
		Version:    ver,
		Repository: repo,
		ProjectID:  origin.ProjectID,
		Section:    origin.Section,
		RunID:      origin.RunID,
		OccurredAt: occurredAt.UTC(),
	})
	if err != nil {
		return "", err
	}
	s.enqueue("ingest the sbom of "+name+" "+ver, func(bgCtx context.Context) {
		_ = s.Ingest(bgCtx, id)
	})
	return id, nil
}

// Requeue creates or resets an mt_artifact row to PENDING and submits async ingestion.
func (s Service) Requeue(ctx context.Context, typ, name, ver string, repo *string) (string, error) {
	id, err := s.Q.RequeueArtifact(ctx, store.RequeueArtifactParams{
		ID:         uuid.NewString(),
		Ecosystem:  strings.ToLower(strings.TrimSpace(typ)),
		Name:       name,
		Version:    ver,
		Repository: repo,
		OccurredAt: s.now(),
	})
	if err != nil {
		return "", err
	}
	s.enqueue("re-ingest the sbom of "+name+" "+ver, func(bgCtx context.Context) {
		_ = s.Ingest(bgCtx, id)
	})
	return id, nil
}

func (s Service) enqueue(label string, fn func(context.Context)) {
	if s.Submit != nil {
		s.Submit(label, fn)
	}
}

// Ingest fetches, parses, and stores the SBOM for one PENDING mt_artifact row,
// then refreshes mt_dependency_edge, mt_artifact_dependent_summary, and mt_adoption_generation.
func (s Service) Ingest(ctx context.Context, artifactID string) error {
	row, err := s.Q.GetArtifact(ctx, artifactID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(row.SbomStatus, "PENDING") {
		return nil
	}
	if !Addressable(row.Ecosystem) {
		msg := fmt.Sprintf("'%s' is not an ecosystem this build can address", row.Ecosystem)
		return s.Q.MarkArtifactFailed(ctx, store.MarkArtifactFailedParams{ID: artifactID, SbomError: &msg})
	}
	if s.Fetcher == nil {
		msg := "no sbom fetcher configured"
		return s.Q.MarkArtifactFailed(ctx, store.MarkArtifactFailedParams{ID: artifactID, SbomError: &msg})
	}
	ans := s.Fetcher.FetchSbom(ctx, row.Ecosystem, row.Name, row.Version)
	switch ans.Outcome {
	case OutcomeMissing:
		return s.Q.MarkArtifactMissing(ctx, artifactID)
	case OutcomeFailed, OutcomeUnreachable:
		reason := ans.Reason
		return s.Q.MarkArtifactFailed(ctx, store.MarkArtifactFailedParams{ID: artifactID, SbomError: &reason})
	case OutcomeFound:
		return s.storeParsed(ctx, row, ans.Body)
	default:
		return nil
	}
}

// Recheck re-fetches a MISSING or FAILED artifact synchronously (used by SbomCheck).
// Returns a non-empty warning when qits-artifacts was unreachable (leaving row untouched).
func (s Service) Recheck(ctx context.Context, row *store.MtArtifact) (string, error) {
	status := strings.ToUpper(row.SbomStatus)
	if status != "MISSING" && status != "FAILED" {
		return "", nil
	}
	if s.Fetcher == nil {
		return "no sbom fetcher configured", nil
	}
	ans := s.Fetcher.FetchSbom(ctx, row.Ecosystem, row.Name, row.Version)
	switch ans.Outcome {
	case OutcomeUnreachable:
		return ans.Reason, nil
	case OutcomeMissing:
		if status != "MISSING" {
			if err := s.Q.MarkArtifactMissing(ctx, row.ID); err != nil {
				return "", err
			}
		}
		row.SbomStatus = "MISSING"
		row.SbomError = nil
		return "", nil
	case OutcomeFailed:
		r := ans.Reason
		if err := s.Q.MarkArtifactFailed(ctx, store.MarkArtifactFailedParams{ID: row.ID, SbomError: &r}); err != nil {
			return "", err
		}
		row.SbomStatus = "FAILED"
		row.SbomError = &r
		return "", nil
	case OutcomeFound:
		if err := s.storeParsed(ctx, *row, ans.Body); err != nil {
			return "", err
		}
		row.SbomStatus = "INGESTED"
		row.SbomError = nil
		return "", nil
	default:
		return "", nil
	}
}

// SweepPending re-queues up to limit PENDING artifacts for ingestion.
func (s Service) SweepPending(ctx context.Context, limit int32) error {
	rows, err := s.Q.ListPendingArtifacts(ctx, limit)
	if err != nil {
		return err
	}
	for _, r := range rows {
		id := r.ID
		s.enqueue("sweep pending sbom "+r.Name+" "+r.Version, func(bgCtx context.Context) {
			_ = s.Ingest(bgCtx, id)
		})
	}
	return nil
}

func (s Service) storeParsed(ctx context.Context, row store.MtArtifact, body []byte) error {
	parsed := ParseCycloneDX(body)
	if err := s.Q.DeleteArtifactEdges(ctx, row.ID); err != nil {
		return err
	}
	if err := s.Q.DeleteArtifactGraph(ctx, row.ID); err != nil {
		return err
	}
	compIDs := make([]string, len(parsed.Components))
	for i, c := range parsed.Components {
		cid := uuid.NewString()
		compIDs[i] = cid
		name := c.Name
		if err := s.Q.InsertArtifactComponent(ctx, store.InsertArtifactComponentParams{
			ID:         cid,
			ArtifactID: row.ID,
			BomRef:     c.BomRef,
			Purl:       c.Purl,
			Ecosystem:  c.Ecosystem,
			Name:       &name,
			Version:    c.Version,
			Direct:     c.Direct,
		}); err != nil {
			return err
		}
	}
	for _, e := range parsed.Edges {
		if e.Child < 0 || e.Child >= len(compIDs) {
			continue
		}
		var parentID *string
		if e.Parent >= 0 && e.Parent < len(compIDs) {
			p := compIDs[e.Parent]
			parentID = &p
		}
		if err := s.Q.InsertArtifactEdge(ctx, store.InsertArtifactEdgeParams{
			ID:                uuid.NewString(),
			ArtifactID:        row.ID,
			ParentComponentID: parentID,
			ChildComponentID:  compIDs[e.Child],
		}); err != nil {
			return err
		}
	}
	if err := s.Q.MarkArtifactIngested(ctx, store.MarkArtifactIngestedParams{
		ID:         row.ID,
		IngestedAt: ptrTime(s.now()),
	}); err != nil {
		return err
	}
	// Refresh PostgreSQL-backed derived tables on write (qits-4039 AC #5).
	_ = s.Graph.RefreshEdges(ctx)
	_ = s.Graph.RefreshSummary(ctx)
	_, _ = s.Q.BumpAdoptionGeneration(ctx)
	if len(parsed.Problems) > 0 && s.Log != nil {
		s.Log.Debug("sbom parsed with warnings", "artifact", row.Name, "version", row.Version, "problems", parsed.Problems)
	}
	return nil
}

func ptrTime(t time.Time) *time.Time { return &t }

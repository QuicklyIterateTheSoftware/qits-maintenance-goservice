// Package graph implements the PostgreSQL-backed dependency graph operations:
// recursive downstream closure, dependents, transitives (via/behind), and
// released artifact listings with stored dependent/behind counts (qits-4039).
package graph

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

const (
	// MaxRepositories bounds how many downstream repositories one closure returns. The
	// walk has no depth bound: it enters a repository once, so it ends with cycles too.
	MaxRepositories = 500
)

// The answers, as docs/openapi.yml has them.
type (
	DownstreamEntry              = apigen.EntryDto1
	Dependent                    = apigen.DependentDto
	DependentsResponse           = apigen.DependentsDto
	Transitive                   = apigen.TransitiveDto
	Artifact                     = apigen.ArtifactDto
	ArtifactVersion              = apigen.ArtifactVersionDto
	RepositoryArtifactDependents = apigen.ArtifactDependentsDto
	RepositoryDependentsResponse = apigen.RepositoryDependentsDto
	ArchiveBlocker               = apigen.BlockerDto
	ArchiveBlockersResponse      = apigen.ArchiveBlockersDto
)

// DownstreamClosure is everything downstream of one repository.
type DownstreamClosure struct {
	Repository string
	CatalogID  *string // for the adoption summary
	Downstream []DownstreamEntry
	// Truncated says that the repository bound cut the closure: farther repositories
	// are missing from Downstream. Left out of the answer when it is complete.
	Truncated bool
}

// Service serves dependency graph reads and refreshes derived graph tables in PostgreSQL.
type Service struct {
	Q   *store.Queries
	Log *slog.Logger
}

func (s Service) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// RefreshEdges updates the stored mt_dependency_edge table from pins, SBOMs, and repositories.
func (s Service) RefreshEdges(ctx context.Context) error {
	return s.Q.RefreshDependencyEdges(ctx)
}

// RefreshSummary updates the stored mt_artifact_dependent_summary table.
func (s Service) RefreshSummary(ctx context.Context) error {
	return s.Q.RefreshArtifactDependentSummary(ctx)
}

// Downstream answers everything downstream of spelling (catalog name, catalog id, or retired name)
// using a single WITH RECURSIVE SQL query over mt_dependency_edge.
func (s Service) Downstream(ctx context.Context, spelling string) (DownstreamClosure, error) {
	return s.DownstreamBounded(ctx, spelling, MaxRepositories)
}

// DownstreamBounded allows tests to exercise the repository limit explicitly.
func (s Service) DownstreamBounded(ctx context.Context, spelling string, maxRepos int) (DownstreamClosure, error) {
	trimmed := strings.TrimSpace(spelling)
	if trimmed == "" {
		return DownstreamClosure{Repository: spelling, Downstream: []DownstreamEntry{}}, nil
	}
	resolved, err := s.Q.ResolveCanonicalRepository(ctx, trimmed)
	if err != nil {
		return DownstreamClosure{}, err
	}
	root := resolved.Repository
	if strings.TrimSpace(root) == "" {
		return DownstreamClosure{Repository: spelling, Downstream: []DownstreamEntry{}}, nil
	}

	rows, err := s.Q.DownstreamClosure(ctx, store.DownstreamClosureParams{
		Root:    root,
		MaxRows: int32(maxRepos + 1),
	})
	if err != nil {
		return DownstreamClosure{}, err
	}

	truncated := false
	if len(rows) > maxRepos {
		rows = rows[:maxRepos]
		truncated = true
	}

	entries := make([]DownstreamEntry, 0, len(rows))
	for _, r := range rows {
		via := r.Via
		if via == nil {
			via = []string{}
		}
		entries = append(entries, DownstreamEntry{
			Repository: r.Repository,
			Archetype:  r.Archetype,
			Depth:      r.Depth,
			Via:        via,
		})
	}

	if truncated {
		s.logger().Warn("The downstream closure reached the repository bound and was truncated.",
			"repository", root, "maxRepositories", maxRepos)
	}

	return DownstreamClosure{
		Repository: root,
		CatalogID:  resolved.CatalogID,
		Downstream: entries,
		Truncated:  truncated,
	}, nil
}

// Dependents answers GET /maintenance/api/dependencies/dependents directly from PostgreSQL.
func (s Service) Dependents(ctx context.Context, ecosystem, name string, all bool) (DependentsResponse, error) {
	eco := strings.ToLower(strings.TrimSpace(ecosystem))
	var latest *string
	lrow, err := s.Q.GetLatest(ctx, store.GetLatestParams{Lower: eco, Name: name})
	if err == nil {
		latest = lrow.Latest
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return DependentsResponse{}, err
	}

	dependents := []Dependent{}
	if all {
		rows, err := s.Q.ArtifactDependentsAll(ctx, store.ArtifactDependentsAllParams{
			Ecosystem: eco,
			Name:      name,
		})
		if err != nil {
			return DependentsResponse{}, err
		}
		for _, r := range rows {
			dependents = append(dependents, Dependent{
				ArtifactEcosystem: r.Ecosystem,
				ArtifactName:      r.Name,
				ArtifactVersion:   r.Version,
				Repository:        nullableText(r.Repository),
				EmbeddedVersion:   r.EmbeddedVersion,
				Direct:            r.Direct,
				OccurredAt:        r.OccurredAt.UTC(),
				SbomStatus:        r.SbomStatus,
			})
		}
	} else {
		rows, err := s.Q.ArtifactDependentsNewest(ctx, store.ArtifactDependentsNewestParams{
			Ecosystem: eco,
			Name:      name,
		})
		if err != nil {
			return DependentsResponse{}, err
		}
		for _, r := range rows {
			dependents = append(dependents, Dependent{
				ArtifactEcosystem: r.Ecosystem,
				ArtifactName:      r.Name,
				ArtifactVersion:   r.Version,
				Repository:        nullableText(r.Repository),
				EmbeddedVersion:   r.EmbeddedVersion,
				Direct:            r.Direct,
				OccurredAt:        r.OccurredAt.UTC(),
				SbomStatus:        r.SbomStatus,
			})
		}
	}

	return DependentsResponse{
		Ecosystem:  eco,
		Name:       name,
		Latest:     latest,
		Dependents: dependents,
	}, nil
}

// Transitives computes transitive dependencies with via and behind in PostgreSQL.
func (s Service) Transitives(ctx context.Context, repository string) ([]Transitive, error) {
	rows, err := s.Q.ArtifactTransitivesForRepository(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Transitive, 0, len(rows))
	for _, r := range rows {
		out = append(out, Transitive{
			Ecosystem: r.Ecosystem,
			Name:      r.Name,
			Version:   r.Version,
			Via:       nullableText(r.Via),
			Behind:    r.Behind,
		})
	}
	return out, nil
}

// Artifacts answers GET /maintenance/api/artifacts from PostgreSQL using the stored summary table.
func (s Service) Artifacts(ctx context.Context) ([]Artifact, error) {
	rows, err := s.Q.ListArtifactsWithSummary(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Artifact, 0, len(rows))
	for _, r := range rows {
		out = append(out, Artifact{
			Ecosystem:      r.Ecosystem,
			Name:           r.Name,
			Repository:     nullableText(r.Repository),
			Latest:         r.Latest,
			Version:        r.LatestReleasedVersion,
			OccurredAt:     r.OccurredAt.UTC(),
			SbomStatus:     r.SbomStatus,
			DependentCount: r.DependentCount,
			BehindCount:    r.BehindCount,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Ecosystem < out[j].Ecosystem
	})
	return out, nil
}

// ArtifactVersions answers GET /maintenance/api/artifacts/versions from PostgreSQL.
func (s Service) ArtifactVersions(ctx context.Context, ecosystem, name string) ([]ArtifactVersion, error) {
	rows, err := s.Q.ListArtifactVersions(ctx, store.ListArtifactVersionsParams{
		Ecosystem: strings.ToLower(strings.TrimSpace(ecosystem)),
		Name:      name,
	})
	if err != nil {
		return nil, err
	}
	out := make([]ArtifactVersion, 0, len(rows))
	for _, r := range rows {
		var ingested *time.Time
		if r.IngestedAt != nil {
			t := r.IngestedAt.UTC()
			ingested = &t
		}
		out = append(out, ArtifactVersion{
			Version:    r.Version,
			Repository: nullableText(r.Repository),
			OccurredAt: r.OccurredAt.UTC(),
			SbomStatus: r.SbomStatus,
			SbomError:  r.SbomError,
			IngestedAt: ingested,
		})
	}
	return out, nil
}

func nullableText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// RepositoryDependents answers GET /maintenance/api/repositories/{name}/dependents from PostgreSQL.
func (s Service) RepositoryDependents(ctx context.Context, repository string) (RepositoryDependentsResponse, error) {
	arts, err := s.Q.RepositoryNewestArtifacts(ctx, repository)
	if err != nil {
		return RepositoryDependentsResponse{}, err
	}
	items := make([]RepositoryArtifactDependents, 0, len(arts))
	for _, a := range arts {
		deps, err := s.Dependents(ctx, a.Ecosystem, a.Name, false)
		if err != nil {
			return RepositoryDependentsResponse{}, err
		}
		items = append(items, RepositoryArtifactDependents{
			Ecosystem:  a.Ecosystem,
			Name:       a.Name,
			Latest:     a.Latest,
			Dependents: deps.Dependents,
		})
	}
	return RepositoryDependentsResponse{
		Repository: repository,
		Artifacts:  items,
	}, nil
}

// ArchiveBlockers answers GET /maintenance/api/repositories/{name}/archive-blockers in PostgreSQL.
func (s Service) ArchiveBlockers(ctx context.Context, spelling string) (ArchiveBlockersResponse, error) {
	trimmed := strings.TrimSpace(spelling)
	if trimmed == "" {
		return ArchiveBlockersResponse{Repository: "", Blocked: false, Blockers: []ArchiveBlocker{}}, nil
	}
	resolved, err := s.Q.ResolveCanonicalRepository(ctx, trimmed)
	if err != nil {
		return ArchiveBlockersResponse{}, err
	}
	rows, err := s.Q.ArchiveBlockersForRepository(ctx, trimmed)
	if err != nil {
		return ArchiveBlockersResponse{}, err
	}
	blockers := make([]ArchiveBlocker, 0, len(rows))
	for _, r := range rows {
		pins := r.Pins
		if pins == nil {
			pins = []string{}
		}
		blockers = append(blockers, ArchiveBlocker{
			Repository: r.Repository,
			Pacts:      r.Pacts,
			Pins:       pins,
		})
	}
	return ArchiveBlockersResponse{
		Repository: resolved.Repository,
		Blocked:    len(blockers) > 0,
		Blockers:   blockers,
	}, nil
}

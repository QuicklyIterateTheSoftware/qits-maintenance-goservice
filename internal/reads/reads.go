// Package reads serves read-only operational endpoints backed directly by PostgreSQL:
// scans, SBOM check reports, and bump dependency-change provenance.
package reads

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// ErrNotFound signals a 404 entity lookup miss.
var ErrNotFound = errors.New("not found")

// ScanDTO matches GET /maintenance/api/scans/{id}.
type ScanDTO struct {
	ID         string     `json:"id"`
	Scope      string     `json:"scope"`
	Repository *string    `json:"repository"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	Message    *string    `json:"message"`
}

// DependencyVersionDTO is one upstream release entry inside DependencyChangeDTO.
type DependencyVersionDTO struct {
	Version                   string   `json:"version"`
	ReleaseRequestQualifiedID *string  `json:"releaseRequestQualifiedId"`
	Tickets                   []string `json:"tickets"`
	TicketsRead               bool     `json:"ticketsRead"`
}

// DependencyChangeDTO is one moved pin inside DependencyCommitDTO.
type DependencyChangeDTO struct {
	Ecosystem          string                 `json:"ecosystem"`
	ManifestPath       string                 `json:"manifestPath"`
	Name               string                 `json:"name"`
	From               *string                `json:"from"`
	To                 string                 `json:"to"`
	UpstreamRepository *string                `json:"upstreamRepository"`
	Versions           []DependencyVersionDTO `json:"versions"`
}

// DependencyCommitDTO is one commit entry inside DependencyChangesDTO.
type DependencyCommitDTO struct {
	SHA          string                `json:"sha"`
	BumpID       string                `json:"bumpId"`
	Repository   string                `json:"repository"`
	Branch       string                `json:"branch"`
	Dependencies []DependencyChangeDTO `json:"dependencies"`
}

// DependencyChangesDTO matches GET /maintenance/api/dependency-changes.
type DependencyChangesDTO struct {
	Commits []DependencyCommitDTO `json:"commits"`
}

// Service serves PostgreSQL operational reads.
type Service struct {
	Q *store.Queries
}

// GetScan returns one scan row by UUID (or ErrNotFound for unknown/malformed ids).
func (s Service) GetScan(ctx context.Context, id string) (ScanDTO, error) {
	if _, err := uuid.Parse(id); err != nil {
		return ScanDTO{}, ErrNotFound
	}
	row, err := s.Q.GetScan(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScanDTO{}, ErrNotFound
	}
	if err != nil {
		return ScanDTO{}, err
	}
	var finished *time.Time
	if row.FinishedAt != nil {
		t := row.FinishedAt.UTC()
		finished = &t
	}
	return ScanDTO{
		ID:         row.ID,
		Scope:      row.Scope,
		Repository: row.Repository,
		Trigger:    row.Trigger,
		Status:     row.Status,
		StartedAt:  row.StartedAt.UTC(),
		FinishedAt: finished,
		Message:    row.Message,
	}, nil
}

// LatestSbomCheckReport returns the raw JSON report stored by the latest SBOM check run
// (or ErrNotFound when no check has run yet).
func (s Service) LatestSbomCheckReport(ctx context.Context) (json.RawMessage, error) {
	row, err := s.Q.GetLatestSbomCheckRun(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return json.RawMessage(row.Report), nil
}

// DependencyChanges returns the recorded bump dependency provenance for the requested commit shas,
// preserving the caller's sha order and choosing the newest finished bump per sha.
func (s Service) DependencyChanges(ctx context.Context, shas []string) (DependencyChangesDTO, error) {
	normalized := make([]string, 0, len(shas))
	seen := make(map[string]struct{}, len(shas))
	for _, sha := range shas {
		low := strings.ToLower(strings.TrimSpace(sha))
		if _, ok := seen[low]; !ok {
			seen[low] = struct{}{}
			normalized = append(normalized, low)
		}
	}
	bumps, err := s.Q.ListBumpsByResultShas(ctx, normalized)
	if err != nil {
		return DependencyChangesDTO{}, err
	}

	// Pick newest bump per result_sha (ListBumpsByResultShas is ordered started_at DESC,
	// preferring bumps with finished_at set and newest finished_at).
	bySHA := make(map[string]store.MtBump, len(bumps))
	for _, b := range bumps {
		if b.ResultSha == nil {
			continue
		}
		key := strings.ToLower(*b.ResultSha)
		prev, exists := bySHA[key]
		if !exists || bumpNewer(b, prev) {
			bySHA[key] = b
		}
	}

	commits := make([]DependencyCommitDTO, 0, len(bySHA))
	for _, sha := range normalized {
		b, ok := bySHA[sha]
		if !ok {
			continue
		}
		deps, err := s.Q.ListBumpDependenciesByBump(ctx, b.ID)
		if err != nil {
			return DependencyChangesDTO{}, err
		}
		depDTOs := make([]DependencyChangeDTO, 0, len(deps))
		for _, dep := range deps {
			versions := []DependencyVersionDTO{}
			if strings.TrimSpace(dep.Versions) != "" {
				_ = json.Unmarshal([]byte(dep.Versions), &versions)
				for i := range versions {
					if versions[i].Tickets == nil {
						versions[i].Tickets = []string{}
					}
				}
			}
			depDTOs = append(depDTOs, DependencyChangeDTO{
				Ecosystem:          dep.Ecosystem,
				ManifestPath:       dep.ManifestPath,
				Name:               dep.Name,
				From:               dep.FromVersion,
				To:                 dep.ToVersion,
				UpstreamRepository: dep.UpstreamRepository,
				Versions:           versions,
			})
		}
		commits = append(commits, DependencyCommitDTO{
			SHA:          sha,
			BumpID:       b.ID,
			Repository:   b.Repository,
			Branch:       b.Branch,
			Dependencies: depDTOs,
		})
	}

	return DependencyChangesDTO{Commits: commits}, nil
}

func bumpNewer(a, b store.MtBump) bool {
	if a.FinishedAt != nil && b.FinishedAt != nil {
		if !a.FinishedAt.Equal(*b.FinishedAt) {
			return a.FinishedAt.After(*b.FinishedAt)
		}
	} else if a.FinishedAt != nil {
		return true
	} else if b.FinishedAt != nil {
		return false
	}
	return a.StartedAt.After(b.StartedAt)
}

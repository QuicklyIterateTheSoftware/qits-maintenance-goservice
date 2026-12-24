// Package reads serves read-only operational endpoints backed directly by PostgreSQL:
// scans and SBOM check reports.
package reads

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// ErrNotFound signals a 404 entity lookup miss.
var ErrNotFound = errors.New("not found")

// The answers, as docs/openapi.yml has them.
type (
	ScanDTO = apigen.ScanDto
)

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

// LatestSbomCheckReport returns the report of the latest SBOM check run, with
// the project slugs known by now
// (or ErrNotFound when no check has run yet).
func (s Service) LatestSbomCheckReport(ctx context.Context) (sbomcheck.ReportDTO, error) {
	row, err := s.Q.GetLatestSbomCheckRun(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return sbomcheck.ReportDTO{}, ErrNotFound
	}
	if err != nil {
		return sbomcheck.ReportDTO{}, err
	}
	var report sbomcheck.StoredReport
	if err := json.Unmarshal([]byte(row.Report), &report); err != nil {
		return sbomcheck.ReportDTO{}, err
	}
	slugs, err := s.Q.ProjectSlugs(ctx)
	if err != nil {
		return sbomcheck.ReportDTO{}, err
	}
	return report.Answer(slugs), nil
}

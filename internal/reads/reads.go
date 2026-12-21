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

// Package reads serves read-only operational endpoints backed directly by PostgreSQL:
// scans and SBOM check reports.
package reads

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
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

// LatestSbomCheckReport returns the JSON report stored by the latest SBOM check run,
// with the project slugs known by now
// (or ErrNotFound when no check has run yet).
func (s Service) LatestSbomCheckReport(ctx context.Context) (json.RawMessage, error) {
	row, err := s.Q.GetLatestSbomCheckRun(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.withProjectSlugs(ctx, json.RawMessage(row.Report))
}

// withProjectSlugs names the projects a stored report left without a slug: it
// was stored before the slugs were (qits-4888), or before a scan heard of the
// project. A report that names all of them is handed on as it is.
func (s Service) withProjectSlugs(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var report apigen.SbomCheckReportDto
	if err := json.Unmarshal(raw, &report); err != nil {
		return raw, nil // not a report this version reads: as stored
	}
	if !slices.ContainsFunc(report.Entries, func(e apigen.EntryDto2) bool { return e.ProjectSlug == nil }) &&
		!slices.ContainsFunc(report.Tickets, func(t apigen.TicketDto) bool { return t.ProjectSlug == nil }) {
		return raw, nil
	}
	slugs, err := s.Q.ProjectSlugs(ctx)
	if err != nil {
		return nil, err
	}
	for i := range report.Entries {
		if e := &report.Entries[i]; e.ProjectSlug == nil {
			e.ProjectSlug = slugs.Of(e.Project)
		}
	}
	for i := range report.Tickets {
		if t := &report.Tickets[i]; t.ProjectSlug == nil {
			t.ProjectSlug = slugs.Of(t.Project)
		}
	}
	return json.Marshal(report)
}

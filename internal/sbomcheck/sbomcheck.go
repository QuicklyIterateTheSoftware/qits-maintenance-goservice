// Package sbomcheck implements GET /maintenance/api/sbom-check and
// POST /maintenance/api/sbom-check/runs matching Java SbomCheckService.
package sbomcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

var (
	ErrNoRun  = errors.New("no sbom check has run yet")
	ErrFailed = errors.New("sbom check failed")
)

type DomainError struct {
	Kind    error
	Message string
}

func (e *DomainError) Error() string { return e.Message }
func (e *DomainError) Unwrap() error { return e.Kind }

// PresenceChecker reports which versions of (ecosystem, name) are still present in qits-artifacts.
type PresenceChecker interface {
	PresentVersions(ctx context.Context, ecosystem, name string) (map[string]bool, error)
}

// TicketInfo describes an existing ticket in qits-projects.
type TicketInfo struct {
	QualifiedID string // qits-123; only Create fills it
	Status      string
	TicketType  string
	Exists      bool
}

// TicketClient files, comments on, and closes SBOM tickets in qits-projects. A ticketID is what
// mt_sbom_ticket.ticket_id holds: a qualified id, or the UUID of a ticket filed before qits-4933.
type TicketClient interface {
	Get(ctx context.Context, ticketID string) (TicketInfo, error)
	// Create files a MAINTENANCE ticket. The projects service refuses a ticket without an impetus.
	Create(ctx context.Context, project, title, impetus, description string) (TicketInfo, error)
	Comment(ctx context.Context, ticketID, body string) error
	Drop(ctx context.Context, ticketID string) error
}

// The answers, as docs/openapi.yml has them.
type (
	EntryDTO  = apigen.EntryDto2
	TicketDTO = apigen.TicketDto
	ReportDTO = apigen.SbomCheckReportDto
)

// StoredReport is a report as mt_sbom_check_run keeps it: the answer, and the
// key of the project of each finding and ticket (store.ProjectSlugs), which leads
// to a slug that a scan hears of only later.
type StoredReport struct {
	RanAt    time.Time      `json:"ranAt"`
	Filed    bool           `json:"filed"`
	Entries  []StoredEntry  `json:"entries"`
	Warnings []string       `json:"warnings"`
	Tickets  []StoredTicket `json:"tickets"`
}

// StoredEntry is a finding and its project's key.
type StoredEntry struct {
	Project string `json:"project"`
	EntryDTO
}

// StoredTicket is an open ticket and its project's key.
type StoredTicket struct {
	Project string `json:"project"`
	TicketDTO
}

// Answer is the report without the projects' keys. A project stored without a
// slug has the one slugs knows.
func (r StoredReport) Answer(slugs store.ProjectSlugs) ReportDTO {
	entries := make([]EntryDTO, 0, len(r.Entries))
	for _, e := range r.Entries {
		if e.ProjectSlug == nil {
			e.ProjectSlug = slugs.Of(e.Project)
		}
		entries = append(entries, e.EntryDTO)
	}
	tickets := make([]TicketDTO, 0, len(r.Tickets))
	for _, t := range r.Tickets {
		if t.ProjectSlug == nil {
			t.ProjectSlug = slugs.Of(t.Project)
		}
		tickets = append(tickets, t.TicketDTO)
	}
	return ReportDTO{RanAt: r.RanAt, Filed: r.Filed, Entries: entries, Warnings: append([]string{}, r.Warnings...), Tickets: tickets}
}

type countedFinding struct {
	row    store.MtArtifact
	proj   string
	reason string
}

// Service runs and serves the SBOM check.
type Service struct {
	Q            *store.Queries
	Ingest       sbom.Service
	Presence     PresenceChecker
	Tickets      TicketClient
	PendingGrace time.Duration
	FileTickets  bool
	Clock        func() time.Time
	Log          *slog.Logger

	mu sync.Mutex
}

func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// LastReport returns the latest stored SBOM check report.
func (s *Service) LastReport(ctx context.Context) (json.RawMessage, error) {
	run, err := s.Q.GetLatestSbomCheckRun(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &DomainError{Kind: ErrNoRun, Message: "no sbom check has run yet"}
	}
	if err != nil {
		return nil, err
	}
	return json.RawMessage(run.Report), nil
}

// Run executes one SBOM check under a mutex and persists the report in mt_sbom_check_run.
func (s *Service) Run(ctx context.Context) (ReportDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	candidates, err := s.Q.ListSbomCheckCandidates(ctx, sbom.AddressableTypes)
	if err != nil {
		return ReportDTO{}, err
	}
	slugs, err := s.Q.ProjectSlugs(ctx)
	if err != nil {
		return ReportDTO{}, err
	}
	var openBefore []store.MtSbomTicket
	if s.FileTickets {
		openBefore, err = s.Q.ListOpenSbomTickets(ctx)
		if err != nil {
			return ReportDTO{}, err
		}
	}

	// Probe presence up front so a failing qits-artifacts probe fails cleanly before any writes.
	present := make(map[string]map[string]bool)
	probe := func(eco, name string) error {
		k := strings.ToLower(eco) + " " + name
		if _, ok := present[k]; ok {
			return nil
		}
		if s.Presence == nil {
			present[k] = map[string]bool{}
			return nil
		}
		vers, err := s.Presence.PresentVersions(ctx, eco, name)
		if err != nil {
			return &DomainError{Kind: ErrFailed, Message: fmt.Sprintf("could not check presence of %s %s: %v", eco, name, err)}
		}
		present[k] = vers
		return nil
	}
	for i := range candidates {
		if s.reason(&candidates[i], now) != "" {
			if err := probe(candidates[i].Ecosystem, candidates[i].Name); err != nil {
				return ReportDTO{}, err
			}
		}
	}
	for _, t := range openBefore {
		if err := probe(t.Ecosystem, t.Name); err != nil {
			return ReportDTO{}, err
		}
	}

	// Re-check MISSING/FAILED rows that are still present in qits-artifacts.
	var warnings []string
	for i := range candidates {
		r := s.reason(&candidates[i], now)
		k := strings.ToLower(candidates[i].Ecosystem) + " " + candidates[i].Name
		if (r == "MISSING" || r == "FAILED") && present[k][candidates[i].Version] {
			warn, err := s.Ingest.Recheck(ctx, &candidates[i])
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("recheck %s %s %s failed: %v", candidates[i].Ecosystem, candidates[i].Name, candidates[i].Version, err))
			} else if warn != "" {
				warnings = append(warnings, fmt.Sprintf("could not recheck %s %s %s: %s", candidates[i].Ecosystem, candidates[i].Name, candidates[i].Version, warn))
			}
		}
	}

	// Resolve missing projects from mt_repository where possible.
	repoProject := make(map[string]string)
	if repos, err := s.Q.ListRepositories(ctx); err == nil {
		for _, r := range repos {
			if r.Project != nil && strings.TrimSpace(*r.Project) != "" {
				repoProject[r.Name] = strings.TrimSpace(*r.Project)
			}
		}
	}

	var findings []countedFinding
	for i := range candidates {
		row := candidates[i]
		r := s.reason(&row, now)
		k := strings.ToLower(row.Ecosystem) + " " + row.Name
		if r == "" || !present[k][row.Version] {
			continue
		}
		proj := ""
		if row.ProjectID != nil {
			proj = strings.TrimSpace(*row.ProjectID)
		}
		if proj == "" && row.Repository != nil {
			if resolved, ok := repoProject[*row.Repository]; ok {
				proj = resolved
				_ = s.Q.SetArtifactProject(ctx, store.SetArtifactProjectParams{ID: row.ID, ProjectID: &proj})
			}
		}
		if proj == "" {
			repoLabel := ""
			if row.Repository != nil {
				repoLabel = *row.Repository
			}
			warnings = append(warnings, fmt.Sprintf("WARN %s %s %s (%s) names no project and its repository '%s' could not be resolved, so no ticket is filed for it",
				row.Ecosystem, row.Name, row.Version, r, repoLabel))
			continue
		}
		findings = append(findings, countedFinding{row: row, proj: proj, reason: r})
	}

	// File and close tickets when FileTickets is enabled.
	if s.FileTickets && s.Tickets != nil {
		groups := make(map[string][]countedFinding)
		var groupOrder []string
		for _, f := range findings {
			gk := f.proj + "\x00" + f.row.Ecosystem + "\x00" + f.row.Name
			if _, ok := groups[gk]; !ok {
				groupOrder = append(groupOrder, gk)
			}
			groups[gk] = append(groups[gk], f)
		}
		for _, gk := range groupOrder {
			grp := groups[gk]
			if err := s.fileGroup(ctx, grp[0].proj, named(slugs, grp[0].proj), grp[0].row.Ecosystem, grp[0].row.Name, grp, now); err != nil {
				warnings = append(warnings, fmt.Sprintf("could not ticket %s %s in project %s: %v",
					grp[0].row.Ecosystem, grp[0].row.Name, named(slugs, grp[0].proj), err))
			}
		}
		// By slug: a project may be stored under two keys, and a ticket under the
		// one is not settled while the other has a finding.
		reported := make(map[string]bool, len(findings))
		for _, f := range findings {
			reported[named(slugs, f.proj)+"\x00"+f.row.Ecosystem+"\x00"+f.row.Name] = true
		}
		// A version still PENDING (requeued, or inside the grace) is neither ingested
		// nor collected yet, so a ticket that reported it stays open.
		inFlight := make(map[string]bool)
		for i := range candidates {
			c := candidates[i]
			k := strings.ToLower(c.Ecosystem) + " " + c.Name
			if strings.EqualFold(c.SbomStatus, "PENDING") && present[k][c.Version] {
				inFlight[k+" "+c.Version] = true
			}
		}
		for _, tk := range openBefore {
			if reported[named(slugs, tk.ProjectID)+"\x00"+tk.Ecosystem+"\x00"+tk.Name] {
				continue
			}
			if s.reportsInFlight(ctx, tk, inFlight) {
				continue
			}
			if err := s.closeTicket(ctx, tk, now); err != nil {
				warnings = append(warnings, fmt.Sprintf("could not close ticket %s of %s %s: %v", tk.TicketID, tk.Ecosystem, tk.Name, err))
			}
		}
	}

	entries := make([]StoredEntry, 0, len(findings))
	for _, f := range findings {
		entries = append(entries, StoredEntry{Project: f.proj, EntryDTO: EntryDTO{
			ProjectSlug: slugs.Of(f.proj),
			Repository:  f.row.Repository,
			Ecosystem:   f.row.Ecosystem,
			Name:        f.row.Name,
			Version:     f.row.Version,
			Reason:      f.reason,
		}})
	}
	if warnings == nil {
		warnings = []string{}
	}
	tickets, err := s.openTickets(ctx, slugs)
	if err != nil {
		return ReportDTO{}, err
	}
	report := StoredReport{
		RanAt:    now,
		Filed:    s.FileTickets,
		Entries:  entries,
		Warnings: warnings,
		Tickets:  tickets,
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return ReportDTO{}, err
	}
	if err := s.Q.InsertSbomCheckRun(ctx, store.InsertSbomCheckRunParams{
		ID:     uuid.NewString(),
		RanAt:  now,
		Filed:  s.FileTickets,
		Report: string(raw),
	}); err != nil {
		return ReportDTO{}, err
	}
	return report.Answer(slugs), nil
}

// named is how qits-projects is asked for the project key names: by its slug, or
// as given while no scan has heard of one.
func named(slugs store.ProjectSlugs, key string) string {
	if slug := slugs.Of(key); slug != nil {
		return *slug
	}
	return key
}

func (s *Service) reason(row *store.MtArtifact, now time.Time) string {
	switch strings.ToUpper(row.SbomStatus) {
	case "MISSING":
		return "MISSING"
	case "FAILED":
		return "FAILED"
	case "PENDING":
		grace := s.PendingGrace
		if grace <= 0 {
			grace = 24 * time.Hour
		}
		if now.Sub(row.OccurredAt) >= grace {
			return "PENDING"
		}
		return ""
	default:
		return ""
	}
}

func (s *Service) fileGroup(ctx context.Context, proj, slug, eco, name string, grp []countedFinding, now time.Time) error {
	existing, err := s.Q.GetSbomTicketByCoordinate(ctx, store.GetSbomTicketByCoordinateParams{
		ProjectID: proj, Ecosystem: eco, Name: name,
	})
	hasExisting := err == nil && existing.ClosedAt == nil
	if hasExisting {
		info, gErr := s.Tickets.Get(ctx, existing.TicketID)
		if gErr == nil && info.Exists && info.Status != "DONE" && info.Status != "DROPPED" {
			reportedRows, _ := s.Q.ListSbomTicketVersions(ctx, existing.ID)
			reported := make(map[string]bool, len(reportedRows))
			for _, rv := range reportedRows {
				reported[rv.Version] = true
			}
			for _, item := range grp {
				if reported[item.row.Version] {
					continue
				}
				body := fmt.Sprintf("Release %s %s %s has no usable SBOM (%s).", eco, name, item.row.Version, item.reason)
				if err := s.Tickets.Comment(ctx, existing.TicketID, body); err != nil {
					return err
				}
				_ = s.Q.InsertSbomTicketVersion(ctx, store.InsertSbomTicketVersionParams{
					TicketRow:  existing.ID,
					Version:    item.row.Version,
					Reason:     item.reason,
					ReportedAt: now,
				})
			}
			return nil
		}
		_ = s.Q.DeleteSbomTicketVersions(ctx, existing.ID)
	}

	first := grp[0]
	title := fmt.Sprintf("Missing SBOM for %s %s", eco, name)
	desc := fmt.Sprintf("Release %s %s %s has no usable SBOM (%s).", eco, name, first.row.Version, first.reason)
	created, err := s.Tickets.Create(ctx, slug, title, ticketImpetus(name, first.row.Version, first.reason), desc)
	if err != nil {
		return err
	}
	rowID := uuid.NewString()
	if err := s.Q.UpsertSbomTicket(ctx, store.UpsertSbomTicketParams{
		ID:         rowID,
		ProjectID:  proj,
		Ecosystem:  eco,
		Name:       name,
		TicketID:   created.QualifiedID,
		TicketSlug: &created.QualifiedID,
		OpenedAt:   now,
	}); err != nil {
		return err
	}
	_ = s.Q.InsertSbomTicketVersion(ctx, store.InsertSbomTicketVersionParams{
		TicketRow:  rowID,
		Version:    first.row.Version,
		Reason:     first.reason,
		ReportedAt: now,
	})
	for _, item := range grp[1:] {
		body := fmt.Sprintf("Release %s %s %s has no usable SBOM (%s).", eco, name, item.row.Version, item.reason)
		_ = s.Tickets.Comment(ctx, created.QualifiedID, body)
		_ = s.Q.InsertSbomTicketVersion(ctx, store.InsertSbomTicketVersionParams{
			TicketRow:  rowID,
			Version:    item.row.Version,
			Reason:     item.reason,
			ReportedAt: now,
		})
	}
	return nil
}

// reportsInFlight reports whether one of the versions tk was told about is still in flight.
func (s *Service) reportsInFlight(ctx context.Context, tk store.MtSbomTicket, inFlight map[string]bool) bool {
	if len(inFlight) == 0 {
		return false
	}
	vers, err := s.Q.ListSbomTicketVersions(ctx, tk.ID)
	if err != nil {
		return false
	}
	k := strings.ToLower(tk.Ecosystem) + " " + tk.Name
	for _, v := range vers {
		if inFlight[k+" "+v.Version] {
			return true
		}
	}
	return false
}

func (s *Service) closeTicket(ctx context.Context, tk store.MtSbomTicket, now time.Time) error {
	info, err := s.Tickets.Get(ctx, tk.TicketID)
	if err != nil {
		return err
	}
	if info.Exists && info.Status != "DONE" && info.Status != "DROPPED" {
		if strings.EqualFold(info.TicketType, "MAINTENANCE") {
			if err := s.Tickets.Drop(ctx, tk.TicketID); err != nil {
				return err
			}
			_ = s.Tickets.Comment(ctx, tk.TicketID, fmt.Sprintf("All versions of %s %s now have an ingested SBOM or have been collected.", tk.Ecosystem, tk.Name))
		} else {
			_ = s.Tickets.Comment(ctx, tk.TicketID, fmt.Sprintf("All versions of %s %s now have an ingested SBOM or have been collected (leaving open since ticket was retyped).", tk.Ecosystem, tk.Name))
		}
	}
	return s.Q.CloseSbomTicket(ctx, store.CloseSbomTicketParams{ID: tk.ID, ClosedAt: &now})
}

func (s *Service) openTickets(ctx context.Context, slugs store.ProjectSlugs) ([]StoredTicket, error) {
	rows, err := s.Q.ListOpenSbomTickets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]StoredTicket, 0, len(rows))
	for _, tk := range rows {
		verRows, _ := s.Q.ListSbomTicketVersions(ctx, tk.ID)
		vers := make([]string, 0, len(verRows))
		for _, vr := range verRows {
			vers = append(vers, vr.Version)
		}
		sort.Strings(vers)
		out = append(out, StoredTicket{Project: tk.ProjectID, TicketDTO: TicketDTO{
			ProjectSlug: slugs.Of(tk.ProjectID),
			Ecosystem:   tk.Ecosystem,
			Name:        tk.Name,
			TicketSlug:  tk.TicketSlug,
			OpenedAt:    tk.OpenedAt.UTC(),
			Versions:    vers,
		}})
	}
	return out, nil
}

// ticketImpetus is why a new SBOM ticket is filed: the text the Java qits-maintenance sent.
func ticketImpetus(name, version, reason string) string {
	return fmt.Sprintf("%s %s is in qits-artifacts with no usable SBOM (%s).", name, version, reason)
}

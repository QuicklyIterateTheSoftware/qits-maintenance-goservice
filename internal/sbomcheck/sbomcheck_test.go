package sbomcheck_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var now = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func tid(n int) string { return fmt.Sprintf("qits-%d", n) }

func sp(s string) *string { return &s }

// fakePresence answers PresentVersions from a map keyed "<ecosystem> <name>".
type fakePresence struct {
	mu      sync.Mutex
	present map[string][]string
	err     map[string]error
	asked   []string
}

func (f *fakePresence) PresentVersions(_ context.Context, eco, name string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := eco + " " + name
	f.asked = append(f.asked, k)
	if err := f.err[k]; err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, v := range f.present[k] {
		out[v] = true
	}
	return out, nil
}

// fakeTickets is an in-memory qits-projects.
type fakeTickets struct {
	mu         sync.Mutex
	tickets    map[string]*sbomcheck.TicketInfo
	projects   []string // the project of each create
	creates    []string // titles
	impetuses  []string
	descs      []string
	comments   map[string][]string
	drops      []string
	getErr     error
	createErr  error
	commentErr error
	dropErr    error
	ticketTyp  string
	seq        int
}

func newTickets() *fakeTickets {
	return &fakeTickets{tickets: map[string]*sbomcheck.TicketInfo{}, comments: map[string][]string{}, ticketTyp: "MAINTENANCE"}
}

func (f *fakeTickets) Get(_ context.Context, id string) (sbomcheck.TicketInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return sbomcheck.TicketInfo{}, f.getErr
	}
	if t, ok := f.tickets[id]; ok {
		return *t, nil
	}
	return sbomcheck.TicketInfo{}, nil
}

func (f *fakeTickets) Create(_ context.Context, project, title, impetus, desc string) (sbomcheck.TicketInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return sbomcheck.TicketInfo{}, f.createErr
	}
	f.seq++
	n := f.seq
	info := sbomcheck.TicketInfo{QualifiedID: tid(n), Status: "OPEN", TicketType: f.ticketTyp, Exists: true}
	f.tickets[info.QualifiedID] = &info
	f.projects = append(f.projects, project)
	f.creates = append(f.creates, title)
	f.impetuses = append(f.impetuses, impetus)
	f.descs = append(f.descs, desc)
	return info, nil
}

func (f *fakeTickets) Comment(_ context.Context, id, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commentErr != nil {
		return f.commentErr
	}
	f.comments[id] = append(f.comments[id], body)
	return nil
}

func (f *fakeTickets) Drop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dropErr != nil {
		return f.dropErr
	}
	f.drops = append(f.drops, id)
	return nil
}

// fakeFetcher answers the recheck's SBOM fetches.
type fakeFetcher struct {
	answers map[string]sbom.FetchAnswer
	hook    func()
}

func (f *fakeFetcher) FetchSbom(_ context.Context, typ, name, ver string) sbom.FetchAnswer {
	if f.hook != nil {
		f.hook()
	}
	if a, ok := f.answers[typ+" "+name+" "+ver]; ok {
		return a
	}
	// the zero Outcome is OutcomeFound, so an unscripted fetch must say so explicitly
	return sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}
}

type rig struct {
	t    *testing.T
	ctx  context.Context
	q    *store.Queries
	pool interface {
		Exec(context.Context, string, ...any) (any, error)
	}
	svc      *sbomcheck.Service
	presence *fakePresence
	tickets  *fakeTickets
	fetcher  *fakeFetcher
	exec     func(sql string, args ...any)
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	r := &rig{t: t, ctx: context.Background(), q: q, presence: &fakePresence{present: map[string][]string{}, err: map[string]error{}}, tickets: newTickets(), fetcher: &fakeFetcher{answers: map[string]sbom.FetchAnswer{}}}
	r.exec = func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	r.svc = &sbomcheck.Service{
		Q:            q,
		Ingest:       sbom.Service{Q: q, Graph: graph.Service{Q: q}, Fetcher: r.fetcher, Clock: func() time.Time { return now }},
		Presence:     r.presence,
		Tickets:      r.tickets,
		PendingGrace: 24 * time.Hour,
		FileTickets:  true,
		Clock:        func() time.Time { return now },
	}
	return r
}

type art struct {
	eco, name, ver string
	status         string
	age            time.Duration
	project, repo  *string
	section        *string
}

// seed inserts an artifact and returns its id.
func (r *rig) seed(a art) string {
	r.t.Helper()
	id := uuid.NewString()
	if a.age == 0 {
		a.age = 48 * time.Hour
	}
	if a.eco == "" {
		a.eco = "maven"
	}
	if a.name == "" {
		a.name = "g:a"
	}
	_, err := r.q.UpsertArtifact(r.ctx, store.UpsertArtifactParams{
		ID: id, Ecosystem: a.eco, Name: a.name, Version: a.ver,
		Repository: a.repo, ProjectID: a.project, Section: a.section,
		OccurredAt: now.Add(-a.age),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	switch strings.ToUpper(a.status) {
	case "MISSING":
		_ = r.q.MarkArtifactMissing(r.ctx, id)
	case "FAILED":
		_ = r.q.MarkArtifactFailed(r.ctx, store.MarkArtifactFailedParams{ID: id, SbomError: sp("boom")})
	case "INGESTED":
		_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
	}
	return id
}

func (r *rig) run() sbomcheck.ReportDTO {
	r.t.Helper()
	rep, err := r.svc.Run(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

// stored is the report as the last run stored it.
func (r *rig) stored() (rep sbomcheck.StoredReport) {
	r.t.Helper()
	raw, err := r.svc.LastReport(r.ctx)
	if err == nil {
		err = json.Unmarshal(raw, &rep)
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func hasWarning(rep sbomcheck.ReportDTO, frag string) bool {
	for _, w := range rep.Warnings {
		if strings.Contains(w, frag) {
			return true
		}
	}
	return false
}

func TestLastReportBeforeAnyRun(t *testing.T) {
	r := newRig(t)
	_, err := r.svc.LastReport(r.ctx)
	var de *sbomcheck.DomainError
	if !errors.As(err, &de) || !errors.Is(err, sbomcheck.ErrNoRun) || de.Error() != "no sbom check has run yet" {
		t.Fatalf("err = %v", err)
	}
}

func TestRunFilesOneTicketPerCoordinateAndStoresReport(t *testing.T) {
	r := newRig(t)
	r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits"), age: 72 * time.Hour})
	r.seed(art{ver: "1.1", status: "FAILED", project: sp("qits"), age: 48 * time.Hour})
	r.seed(art{name: "g:other", ver: "9", status: "PENDING", project: sp("qits"), age: 30 * time.Hour})
	// Never findings: ingested, still inside the grace, a contracts artifact, a type no SBOM is addressed by.
	r.seed(art{ver: "0.9", status: "INGESTED", project: sp("qits")})
	r.seed(art{name: "g:fresh", ver: "1", status: "PENDING", project: sp("qits"), age: time.Hour})
	r.seed(art{name: "g:pact", ver: "1", status: "MISSING", project: sp("qits"), section: sp("Contracts")})
	r.seed(art{eco: "gitlink", name: "repo", ver: "1", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1.0", "1.1", "0.9"}
	r.presence.present["maven g:other"] = []string{"9"}
	r.presence.present["maven g:fresh"] = []string{"1"}
	r.fetcher.answers["maven g:a 1.1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFailed, Reason: "corrupt"}

	rep := r.run()

	if !rep.Filed || !rep.RanAt.Equal(now) || len(rep.Warnings) != 0 || rep.Warnings == nil {
		t.Fatalf("report = %+v", rep)
	}
	type e struct{ name, ver, reason string }
	var got []e
	for _, en := range rep.Entries {
		got = append(got, e{en.Name, en.Version, en.Reason})
		if en.Ecosystem != "maven" {
			t.Errorf("entry = %+v", en)
		}
	}
	want := []e{{"g:a", "1.0", "MISSING"}, {"g:a", "1.1", "FAILED"}, {"g:other", "9", "PENDING"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	if len(r.tickets.creates) != 2 || r.tickets.creates[0] != "Missing SBOM for maven g:a" || r.tickets.creates[1] != "Missing SBOM for maven g:other" {
		t.Fatalf("creates = %v", r.tickets.creates)
	}
	if r.tickets.impetuses[0] != "g:a 1.0 is in qits-artifacts with no usable SBOM (MISSING)." {
		t.Errorf("impetus = %q", r.tickets.impetuses[0])
	}
	if r.tickets.descs[0] != "Release maven g:a 1.0 has no usable SBOM (MISSING)." {
		t.Errorf("description = %q", r.tickets.descs[0])
	}
	if c := r.tickets.comments[tid(1)]; len(c) != 1 || c[0] != "Release maven g:a 1.1 has no usable SBOM (FAILED)." {
		t.Errorf("comments = %v", c)
	}
	if len(rep.Tickets) != 2 {
		t.Fatalf("tickets = %+v", rep.Tickets)
	}
	tk := rep.Tickets[0]
	if tk.Name != "g:a" || tk.TicketSlug == nil || *tk.TicketSlug != "qits-1" || strings.Join(tk.Versions, ",") != "1.0,1.1" || !tk.OpenedAt.Equal(now) {
		t.Errorf("ticket dto = %+v", tk)
	}

	stored := r.stored()
	if len(stored.Entries) != 3 || stored.Entries[0].Project != "qits" || len(stored.Tickets) != 2 || stored.Tickets[0].Project != "qits" || !stored.Filed {
		t.Fatalf("stored = %+v", stored)
	}
}

func TestRunCommentsOnlyNewVersionsOfAnOpenTicket(t *testing.T) {
	r := newRig(t)
	r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits"), age: 72 * time.Hour})
	r.presence.present["maven g:a"] = []string{"1.0", "1.1"}
	r.run()

	r.seed(art{ver: "1.1", status: "MISSING", project: sp("qits"), age: 48 * time.Hour})
	rep := r.run()
	rep = r.run() // a third run reports nothing new

	if len(r.tickets.creates) != 1 {
		t.Fatalf("creates = %v", r.tickets.creates)
	}
	if c := r.tickets.comments[tid(1)]; len(c) != 1 || !strings.Contains(c[0], "1.1") {
		t.Fatalf("comments = %v", c)
	}
	if len(rep.Tickets) != 1 || strings.Join(rep.Tickets[0].Versions, ",") != "1.0,1.1" {
		t.Fatalf("tickets = %+v", rep.Tickets)
	}
}

func TestRunFilesANewTicketWhenTheOldOneIsGone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(r *rig)
	}{
		{"done", func(r *rig) { r.tickets.tickets[tid(1)].Status = "DONE" }},
		{"dropped", func(r *rig) { r.tickets.tickets[tid(1)].Status = "DROPPED" }},
		{"deleted", func(r *rig) { delete(r.tickets.tickets, tid(1)) }},
		{"lookup fails", func(r *rig) { r.tickets.getErr = errors.New("projects down") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
			r.presence.present["maven g:a"] = []string{"1.0"}
			r.run()
			tc.break_(r)
			r.tickets.creates = nil
			rep := r.run()
			if len(r.tickets.creates) != 1 {
				t.Fatalf("creates = %v", r.tickets.creates)
			}
			if len(rep.Tickets) != 1 || rep.Tickets[0].TicketSlug == nil || *rep.Tickets[0].TicketSlug != tid(2) || strings.Join(rep.Tickets[0].Versions, ",") != "1.0" {
				t.Fatalf("tickets = %+v", rep.Tickets)
			}
		})
	}
}

func TestRunClosesTicketsOnceResolved(t *testing.T) {
	for _, tc := range []struct {
		name       string
		typ        string
		status     string
		resolve    string // "ingested" or "collected"
		wantDrops  int
		wantNote   string
		wantClosed bool
	}{
		{name: "maintenance ticket is dropped", typ: "MAINTENANCE", resolve: "ingested", wantDrops: 1, wantNote: "now have an ingested SBOM or have been collected.", wantClosed: true},
		{name: "collected from the registry", typ: "MAINTENANCE", resolve: "collected", wantDrops: 1, wantNote: "now have an ingested SBOM", wantClosed: true},
		{name: "retyped ticket stays open", typ: "STORY", resolve: "ingested", wantDrops: 0, wantNote: "leaving open since ticket was retyped", wantClosed: true},
		{name: "already done", typ: "MAINTENANCE", status: "DONE", resolve: "ingested", wantDrops: 0, wantClosed: true},
		{name: "already dropped", typ: "MAINTENANCE", status: "DROPPED", resolve: "ingested", wantDrops: 0, wantClosed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			id := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
			r.presence.present["maven g:a"] = []string{"1.0"}
			r.tickets.ticketTyp = tc.typ
			r.run()
			if tc.status != "" {
				r.tickets.tickets[tid(1)].Status = tc.status
			}
			if tc.resolve == "ingested" {
				_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
			} else {
				r.presence.present["maven g:a"] = nil
			}
			rep := r.run()

			if len(rep.Entries) != 0 || len(rep.Tickets) != 0 || len(rep.Warnings) != 0 {
				t.Fatalf("report = %+v", rep)
			}
			if len(r.tickets.drops) != tc.wantDrops {
				t.Errorf("drops = %v", r.tickets.drops)
			}
			notes := r.tickets.comments[tid(1)]
			if tc.wantNote == "" && len(notes) != 0 || tc.wantNote != "" && (len(notes) != 1 || !strings.Contains(notes[0], tc.wantNote)) {
				t.Errorf("comments = %v, want one containing %q", notes, tc.wantNote)
			}
			if open, _ := r.q.ListOpenSbomTickets(r.ctx); len(open) != 0 {
				t.Errorf("open tickets = %+v", open)
			}
		})
	}
}

func TestRunWarnsWhenTicketsCannotBeTouched(t *testing.T) {
	t.Run("create fails", func(t *testing.T) {
		r := newRig(t)
		r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
		r.presence.present["maven g:a"] = []string{"1.0"}
		r.tickets.createErr = errors.New("403 from projects")
		rep := r.run()
		if !hasWarning(rep, "could not ticket maven g:a in project qits: 403 from projects") || len(rep.Entries) != 1 || len(rep.Tickets) != 0 {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("comment on an open ticket fails", func(t *testing.T) {
		r := newRig(t)
		r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
		r.presence.present["maven g:a"] = []string{"1.0", "1.1"}
		r.run()
		r.seed(art{ver: "1.1", status: "MISSING", project: sp("qits")})
		r.tickets.commentErr = errors.New("nope")
		rep := r.run()
		if !hasWarning(rep, "could not ticket maven g:a in project qits: nope") {
			t.Fatalf("warnings = %v", rep.Warnings)
		}
	})
	t.Run("close fails on lookup", func(t *testing.T) {
		r := newRig(t)
		id := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
		r.presence.present["maven g:a"] = []string{"1.0"}
		r.run()
		_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
		r.tickets.getErr = errors.New("projects down")
		rep := r.run()
		if !hasWarning(rep, "could not close ticket "+tid(1)+" of maven g:a: projects down") || len(rep.Tickets) != 1 {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("close fails on drop", func(t *testing.T) {
		r := newRig(t)
		id := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
		r.presence.present["maven g:a"] = []string{"1.0"}
		r.run()
		_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
		r.tickets.dropErr = errors.New("cannot drop")
		rep := r.run()
		if !hasWarning(rep, "cannot drop") || len(rep.Tickets) != 1 {
			t.Fatalf("report = %+v", rep)
		}
	})
}

func TestRunWithoutFilingTicketsOnlyReports(t *testing.T) {
	r := newRig(t)
	r.svc.FileTickets = false
	r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1.0"}
	rep := r.run()
	if rep.Filed || len(rep.Entries) != 1 || len(r.tickets.creates) != 0 || len(rep.Tickets) != 0 {
		t.Fatalf("report = %+v creates=%v", rep, r.tickets.creates)
	}
	raw, _ := r.svc.LastReport(r.ctx)
	if !strings.Contains(string(raw), `"filed":false`) {
		t.Errorf("stored = %s", raw)
	}
}

func TestRunWithoutTicketClientDoesNotFile(t *testing.T) {
	r := newRig(t)
	r.svc.Tickets = nil
	r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1.0"}
	if rep := r.run(); len(rep.Entries) != 1 || len(rep.Tickets) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestRunWithoutPresenceCheckerFindsNothing(t *testing.T) {
	r := newRig(t)
	r.svc.Presence = nil
	r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
	if rep := r.run(); len(rep.Entries) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestRunFailsCleanlyWhenPresenceCannotBeChecked(t *testing.T) {
	t.Run("candidate", func(t *testing.T) {
		r := newRig(t)
		r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
		r.presence.err["maven g:a"] = errors.New("registry 500")
		_, err := r.svc.Run(r.ctx)
		var de *sbomcheck.DomainError
		if !errors.As(err, &de) || !errors.Is(err, sbomcheck.ErrFailed) || !strings.Contains(err.Error(), "could not check presence of maven g:a: registry 500") {
			t.Fatalf("err = %v", err)
		}
		if _, err := r.svc.LastReport(r.ctx); !errors.Is(err, sbomcheck.ErrNoRun) {
			t.Fatalf("a failed run stored a report: %v", err)
		}
	})
	t.Run("open ticket", func(t *testing.T) {
		r := newRig(t)
		id := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
		r.presence.present["maven g:a"] = []string{"1.0"}
		r.run()
		_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
		r.presence.err["maven g:a"] = errors.New("registry 500")
		if _, err := r.svc.Run(r.ctx); !errors.Is(err, sbomcheck.ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		if open, _ := r.q.ListOpenSbomTickets(r.ctx); len(open) != 1 {
			t.Fatalf("a failed run closed a ticket: %+v", open)
		}
	})
}

func TestRunProbesEachCoordinateOnce(t *testing.T) {
	r := newRig(t)
	r.seed(art{ver: "1", status: "MISSING", project: sp("qits")})
	r.seed(art{ver: "2", status: "MISSING", project: sp("qits")})
	r.seed(art{eco: "NPM", name: "left-pad", ver: "2", status: "FAILED", project: sp("qits")})
	r.run()
	if len(r.presence.asked) != 2 {
		t.Fatalf("asked = %v", r.presence.asked)
	}
}

func TestRunResolvesTheProjectFromTheRepository(t *testing.T) {
	r := newRig(t)
	if err := r.q.UpsertRepository(r.ctx, store.UpsertRepositoryParams{Name: "svc-a", Project: sp(" qits "), Status: "ACTIVE"}); err != nil {
		t.Fatal(err)
	}
	if err := r.q.UpsertRepository(r.ctx, store.UpsertRepositoryParams{Name: "svc-blank", Project: sp("  "), Status: "ACTIVE"}); err != nil {
		t.Fatal(err)
	}
	id := r.seed(art{ver: "1.0", status: "MISSING", repo: sp("svc-a")})
	r.seed(art{name: "g:b", ver: "1.0", status: "MISSING", repo: sp("svc-blank")})
	r.seed(art{name: "g:c", ver: "1.0", status: "MISSING"})
	r.seed(art{name: "g:d", ver: "1.0", status: "MISSING", repo: sp("ghost")})
	for _, n := range []string{"g:a", "g:b", "g:c", "g:d"} {
		r.presence.present["maven "+n] = []string{"1.0"}
	}

	rep := r.run()

	if len(rep.Entries) != 1 || r.stored().Entries[0].Project != "qits" || rep.Entries[0].Repository == nil || *rep.Entries[0].Repository != "svc-a" {
		t.Fatalf("entries = %+v", rep.Entries)
	}
	if a, _ := r.q.GetArtifact(r.ctx, id); a.ProjectID == nil || *a.ProjectID != "qits" {
		t.Errorf("project was not written back: %+v", a.ProjectID)
	}
	if len(rep.Warnings) != 3 {
		t.Fatalf("warnings = %v", rep.Warnings)
	}
	for _, frag := range []string{
		"WARN maven g:b 1.0 (MISSING) names no project and its repository 'svc-blank' could not be resolved",
		"WARN maven g:c 1.0 (MISSING) names no project and its repository '' could not be resolved",
		"its repository 'ghost' could not be resolved, so no ticket is filed for it",
	} {
		if !hasWarning(rep, frag) {
			t.Errorf("no warning containing %q in %v", frag, rep.Warnings)
		}
	}
	if len(r.tickets.creates) != 1 {
		t.Errorf("creates = %v", r.tickets.creates)
	}
}

func TestRunPendingGrace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grace time.Duration
		age   time.Duration
		want  int
	}{
		{"older than the grace", time.Hour, 2 * time.Hour, 1},
		{"exactly at the grace", time.Hour, time.Hour, 1},
		{"inside the grace", time.Hour, 30 * time.Minute, 0},
		{"zero grace falls back to a day: inside", 0, 23 * time.Hour, 0},
		{"zero grace falls back to a day: past", 0, 25 * time.Hour, 1},
		{"negative grace falls back to a day", -time.Hour, 25 * time.Hour, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.svc.PendingGrace = tc.grace
			r.seed(art{ver: "1", status: "PENDING", project: sp("qits"), age: tc.age})
			r.presence.present["maven g:a"] = []string{"1"}
			rep := r.run()
			if len(rep.Entries) != tc.want {
				t.Fatalf("entries = %+v", rep.Entries)
			}
			if tc.want == 1 && rep.Entries[0].Reason != "PENDING" {
				t.Errorf("reason = %s", rep.Entries[0].Reason)
			}
		})
	}
}

func TestRunRechecksRowsStillInTheRegistry(t *testing.T) {
	r := newRig(t)
	good := r.seed(art{name: "g:good", ver: "1", status: "MISSING", project: sp("qits")})
	r.seed(art{name: "g:gone", ver: "1", status: "FAILED", project: sp("qits")})
	r.seed(art{name: "g:down", ver: "1", status: "MISSING", project: sp("qits")})
	r.seed(art{name: "g:absent", ver: "1", status: "MISSING", project: sp("qits")})
	for _, n := range []string{"g:good", "g:gone", "g:down"} {
		r.presence.present["maven "+n] = []string{"1"}
	}
	r.presence.present["maven g:absent"] = []string{"2"}
	r.fetcher.answers["maven g:good 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{"components":[{"name":"x","version":"1"}]}`)}
	r.fetcher.answers["maven g:gone 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}
	r.fetcher.answers["maven g:down 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeUnreachable, Reason: "HTTP 502"}

	rep := r.run()

	names := map[string]string{}
	for _, e := range rep.Entries {
		names[e.Name] = e.Reason
	}
	if len(names) != 2 || names["g:gone"] != "MISSING" || names["g:down"] != "MISSING" {
		t.Fatalf("entries = %+v", rep.Entries)
	}
	if a, _ := r.q.GetArtifact(r.ctx, good); a.SbomStatus != "INGESTED" {
		t.Errorf("recheck did not ingest: %s", a.SbomStatus)
	}
	if !hasWarning(rep, "could not recheck maven g:down 1: HTTP 502") || len(rep.Warnings) != 1 {
		t.Errorf("warnings = %v", rep.Warnings)
	}
}

func TestRunWarnsWhenARecheckCannotBeStored(t *testing.T) {
	r := newRig(t)
	r.seed(art{ver: "1", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1"}
	r.fetcher.answers["maven g:a 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{"components":[{"name":"x"}]}`)}
	r.fetcher.hook = func() { r.exec(`DROP TABLE mt_artifact_edge`) }
	rep := r.run()
	if !hasWarning(rep, "recheck maven g:a 1 failed") {
		t.Fatalf("warnings = %v", rep.Warnings)
	}
}

func TestRunSurfacesDatabaseErrors(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(r.ctx)
	cancel()
	if _, err := r.svc.Run(ctx); err == nil {
		t.Fatal("Run: want error")
	}
	if _, err := r.svc.LastReport(ctx); err == nil || errors.Is(err, sbomcheck.ErrNoRun) {
		t.Fatalf("LastReport: err = %v", err)
	}
}

func TestRunSurfacesFailuresAtEachStep(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ string
		seed   bool
	}{
		{"open tickets listing", "DROP TABLE mt_sbom_ticket CASCADE", false},
		{"report insert", "DROP TABLE mt_sbom_check_run", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.exec(tc.break_)
			if _, err := r.svc.Run(r.ctx); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestRunRepositoryListingFailureIsTolerated(t *testing.T) {
	r := newRig(t)
	r.svc.FileTickets = false
	r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1.0"}
	r.exec(`DROP TABLE mt_repository CASCADE`)
	if rep := r.run(); len(rep.Entries) != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestDomainErrorUnwrapsToItsKind(t *testing.T) {
	err := error(&sbomcheck.DomainError{Kind: sbomcheck.ErrFailed, Message: "x"})
	if !errors.Is(err, sbomcheck.ErrFailed) || errors.Is(err, sbomcheck.ErrNoRun) || err.Error() != "x" {
		t.Fatalf("err = %v", err)
	}
}

// A daemon released without an SBOM is reported and ticketed once qits-artifacts'
// browse listing says it still holds that version, and skipped once it does not
// (qits-4321: the presence probe used to answer nothing for daemons, so every daemon
// row was skipped).
func TestRunFilesAMissingDaemonVersionThatIsStillStored(t *testing.T) {
	r := newRig(t)
	r.seed(art{eco: "daemon", name: "qits-ci-daemon", ver: "2026.1220.1", status: "MISSING", project: sp("qits"), age: 72 * time.Hour})
	r.seed(art{eco: "daemon", name: "qits-ci-daemon", ver: "2026.1101.1", status: "MISSING", project: sp("qits"), age: 72 * time.Hour})
	r.presence.present["daemon qits-ci-daemon"] = []string{"2026.1220.1"}

	rep := r.run()

	if len(rep.Entries) != 1 || rep.Entries[0].Ecosystem != "daemon" || rep.Entries[0].Version != "2026.1220.1" || rep.Entries[0].Reason != "MISSING" {
		t.Fatalf("entries = %+v", rep.Entries)
	}
	if len(r.tickets.creates) != 1 || r.tickets.creates[0] != "Missing SBOM for daemon qits-ci-daemon" {
		t.Fatalf("creates = %v", r.tickets.creates)
	}
	if len(rep.Tickets) != 1 || strings.Join(rep.Tickets[0].Versions, ",") != "2026.1220.1" {
		t.Fatalf("tickets = %+v", rep.Tickets)
	}
}

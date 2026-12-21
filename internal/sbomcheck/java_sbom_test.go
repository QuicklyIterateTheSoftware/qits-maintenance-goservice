package sbomcheck_test

// Scenario parity with the retired Java SbomCheckServiceTest (qits-4301).

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// fJCountingTickets counts every call into qits-projects, reads included.
type fJCountingTickets struct {
	inner sbomcheck.TicketClient
	mu    sync.Mutex
	calls []string
}

func (c *fJCountingTickets) note(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, s)
}

func (c *fJCountingTickets) Get(ctx context.Context, id string) (sbomcheck.TicketInfo, error) {
	c.note("get " + id)
	return c.inner.Get(ctx, id)
}

func (c *fJCountingTickets) Create(ctx context.Context, p, title, impetus, desc string) (sbomcheck.TicketInfo, error) {
	c.note("create " + title)
	return c.inner.Create(ctx, p, title, impetus, desc)
}

func (c *fJCountingTickets) Comment(ctx context.Context, id, body string) error {
	c.note("comment " + id)
	return c.inner.Comment(ctx, id, body)
}

func (c *fJCountingTickets) Drop(ctx context.Context, id string) error {
	c.note("drop " + id)
	return c.inner.Drop(ctx, id)
}

func TestJavaSbomCheckService_ReportOnlyCallsNothingInQitsProjectsEvenWithOpenTicketRows(t *testing.T) {
	r := newRig(t)
	counting := &fJCountingTickets{inner: r.tickets}
	r.svc.Tickets = counting
	id := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
	r.seed(art{name: "g:b", ver: "1.0", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1.0", "1.1"}
	r.presence.present["maven g:b"] = []string{"1.0"}
	r.run()
	if open, _ := r.q.ListOpenSbomTickets(r.ctx); len(open) != 2 {
		t.Fatalf("open tickets = %+v", open)
	}

	// g:a is resolved, gains a new version; g:b stays: a report-only run touches none of it.
	_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
	r.seed(art{ver: "1.1", status: "MISSING", project: sp("qits")})
	r.svc.FileTickets = false
	counting.calls = nil
	rep := r.run()

	if len(counting.calls) != 0 {
		t.Fatalf("a report-only run called qits-projects: %v", counting.calls)
	}
	if rep.Filed || len(rep.Entries) != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if open, _ := r.q.ListOpenSbomTickets(r.ctx); len(open) != 2 {
		t.Fatalf("a report-only run closed a ticket: %+v", open)
	}
}

func TestJavaSbomCheckService_ARetypedTicketIsOnlyToldAndNeverCommentedOnAgain(t *testing.T) {
	r := newRig(t)
	r.tickets.ticketTyp = "STORY"
	id := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1.0"}
	r.run()
	_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
	r.run()
	r.run()
	if notes := r.tickets.comments[tid(1)]; len(notes) != 1 || !strings.Contains(notes[0], "leaving open since ticket was retyped") {
		t.Fatalf("comments = %v, want exactly one note", notes)
	}
	if len(r.tickets.drops) != 0 {
		t.Fatalf("a retyped ticket was dropped: %v", r.tickets.drops)
	}
}

func TestJavaSbomCheckService_ATicketWithAVersionStillInFlightStaysOpen(t *testing.T) {
	r := newRig(t)
	// Filed as MISSING two hours after release, well inside the PENDING grace.
	id := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits"), age: 2 * time.Hour})
	r.presence.present["maven g:a"] = []string{"1.0"}
	r.run()
	// Someone requeues it: the version is in flight again.
	r.svc.Ingest.Submit = nil
	if _, err := r.svc.Ingest.Requeue(r.ctx, "maven", "g:a", "1.0", nil); err != nil {
		t.Fatal(err)
	}
	if a, _ := r.q.GetArtifact(r.ctx, id); a.SbomStatus != "PENDING" {
		t.Fatalf("status = %s", a.SbomStatus)
	}
	rep := r.run()
	if len(r.tickets.drops) != 0 || len(r.tickets.comments[tid(1)]) != 0 {
		t.Fatalf("an in-flight ticket was closed: drops %v comments %v", r.tickets.drops, r.tickets.comments)
	}
	if open, _ := r.q.ListOpenSbomTickets(r.ctx); len(open) != 1 {
		t.Fatalf("open tickets = %+v", open)
	}
	if len(rep.Tickets) != 1 || strings.Join(rep.Tickets[0].Versions, ",") != "1.0" {
		t.Fatalf("report tickets = %+v", rep.Tickets)
	}
	// Once it is ingested the ticket goes.
	_ = r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now})
	r.run()
	if len(r.tickets.drops) != 1 {
		t.Fatalf("drops = %v", r.tickets.drops)
	}
}

func TestJavaSbomCheckService_ReReads(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     string
		present    bool
		ans        sbom.FetchAnswer
		wantFetch  bool
		wantStatus string
		wantError  string
		wantEntry  string // "" means not reported
	}{
		// aMissingRowWhoseDocumentIsThereNowIsIngestedAndNotFiled
		{"missing row now readable", "MISSING", true, sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{"components":[{"name":"x"}]}`)}, true, "INGESTED", "", ""},
		// aFailedRowWhoseDocumentReadsNowIsIngested
		{"failed row now readable", "FAILED", true, sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{"components":[{"name":"x"}]}`)}, true, "INGESTED", "", ""},
		// aMissingRowStillFourOhFourIsStillFiled
		{"missing row still 404", "MISSING", true, sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}, true, "MISSING", "", "MISSING"},
		// aMissingRowAnsweredWithSomethingUnreadableIsFailedWithTheSentence
		{"missing row now unreadable", "MISSING", true, sbom.FetchAnswer{Outcome: sbom.OutcomeFailed, Reason: "the sbom answer did not parse as json"}, true, "FAILED", "the sbom answer did not parse as json", "FAILED"},
		// aCollectedVersionIsNotReRead
		{"collected version", "MISSING", false, sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{}`)}, false, "MISSING", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			fetched := 0
			r.fetcher.hook = func() { fetched++ }
			id := r.seed(art{ver: "1", status: tc.status, project: sp("qits")})
			if tc.present {
				r.presence.present["maven g:a"] = []string{"1"}
			} else {
				r.presence.present["maven g:a"] = []string{"2"}
			}
			r.fetcher.answers["maven g:a 1"] = tc.ans
			rep := r.run()

			if (fetched > 0) != tc.wantFetch {
				t.Errorf("fetched %d times, want fetch=%v", fetched, tc.wantFetch)
			}
			a, _ := r.q.GetArtifact(r.ctx, id)
			if a.SbomStatus != tc.wantStatus {
				t.Errorf("status = %s, want %s", a.SbomStatus, tc.wantStatus)
			}
			if tc.wantError != "" && (a.SbomError == nil || *a.SbomError != tc.wantError) {
				t.Errorf("error = %v, want %q", a.SbomError, tc.wantError)
			}
			switch {
			case tc.wantEntry == "" && (len(rep.Entries) != 0 || len(r.tickets.creates) != 0):
				t.Errorf("reported %+v, filed %v", rep.Entries, r.tickets.creates)
			case tc.wantEntry != "" && (len(rep.Entries) != 1 || rep.Entries[0].Reason != tc.wantEntry || len(r.tickets.creates) != 1):
				t.Errorf("entries = %+v, filed %v; want one %s", rep.Entries, r.tickets.creates, tc.wantEntry)
			}
		})
	}
}

func TestJavaSbomCheckService_ATicketWhoseOnlyVersionIsBackfilledIsDroppedOnTheNextRun(t *testing.T) {
	r := newRig(t)
	id := r.seed(art{ver: "1", status: "MISSING", project: sp("qits")})
	r.presence.present["maven g:a"] = []string{"1"}
	r.fetcher.answers["maven g:a 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}
	r.run()
	if len(r.tickets.creates) != 1 {
		t.Fatalf("creates = %v", r.tickets.creates)
	}

	// The document is backfilled into qits-artifacts.
	r.fetcher.answers["maven g:a 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{"components":[{"name":"x"}]}`)}
	rep := r.run()
	if a, _ := r.q.GetArtifact(r.ctx, id); a.SbomStatus != "INGESTED" {
		t.Fatalf("status = %s", a.SbomStatus)
	}
	if len(r.tickets.drops) != 1 || r.tickets.drops[0] != tid(1) {
		t.Fatalf("drops = %v", r.tickets.drops)
	}
	if notes := r.tickets.comments[tid(1)]; len(notes) != 1 || !strings.Contains(notes[0], "now have an ingested SBOM") {
		t.Fatalf("comments = %v", notes)
	}
	if len(rep.Tickets) != 0 || len(rep.Entries) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

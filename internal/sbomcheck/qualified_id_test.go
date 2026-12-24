package sbomcheck_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// A row filed before qits-4933 holds the ticket's UUID, one filed since its
// qualified id (qits-4933). The check comments on and drops both by what the row holds.
func TestAnOpenTicketIsKeptAndDroppedByTheIDItsRowHolds(t *testing.T) {
	const old = "0f9d4a1c-1111-4c3e-9a55-0000000000aa"
	for _, tc := range []struct {
		name, ticketID string
		slug           *string
	}{
		{"old row with a UUID", old, sp("qits-7")},
		{"old row with a UUID and no slug", old, nil},
		{"new row", "qits-7", sp("qits-7")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.tickets.tickets[tc.ticketID] = &sbomcheck.TicketInfo{Status: "REPORTED", TicketType: "MAINTENANCE", Exists: true}
			row := uuid.NewString()
			if err := r.q.UpsertSbomTicket(r.ctx, store.UpsertSbomTicketParams{
				ID: row, ProjectID: "qits", Ecosystem: "maven", Name: "g:a", TicketID: tc.ticketID, TicketSlug: tc.slug, OpenedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.q.InsertSbomTicketVersion(r.ctx, store.InsertSbomTicketVersionParams{TicketRow: row, Version: "1.0", Reason: "MISSING", ReportedAt: now}); err != nil {
				t.Fatal(err)
			}
			r.presence.present["maven g:a"] = []string{"1.0", "1.1"}
			first := r.seed(art{ver: "1.0", status: "MISSING", project: sp("qits")})
			second := r.seed(art{ver: "1.1", status: "MISSING", project: sp("qits")})

			rep := r.run()
			if len(r.tickets.creates) != 0 {
				t.Fatalf("filed %v beside the open ticket", r.tickets.creates)
			}
			if c := r.tickets.comments[tc.ticketID]; len(c) != 1 || !strings.Contains(c[0], "1.1") {
				t.Fatalf("comments = %v", r.tickets.comments)
			}
			if len(rep.Tickets) != 1 || (rep.Tickets[0].TicketSlug == nil) != (tc.slug == nil) || tc.slug != nil && *rep.Tickets[0].TicketSlug != *tc.slug {
				t.Fatalf("tickets = %+v", rep.Tickets)
			}

			for _, id := range []string{first, second} {
				if err := r.q.MarkArtifactIngested(r.ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: &now}); err != nil {
					t.Fatal(err)
				}
			}
			if rep := r.run(); len(rep.Tickets) != 0 || len(rep.Warnings) != 0 {
				t.Fatalf("after the fix: %+v", rep)
			}
			if d := r.tickets.drops; len(d) != 1 || d[0] != tc.ticketID {
				t.Fatalf("drops = %v", d)
			}
		})
	}
}

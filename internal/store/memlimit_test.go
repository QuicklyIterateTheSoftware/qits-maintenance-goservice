package store_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestMemoryLimitAsks(t *testing.T) {
	ctx, _, q := open(t)

	if _, err := q.GetMemoryLimitAsk(ctx, "svc"); err != pgx.ErrNoRows {
		t.Fatalf("missing ask: %v", err)
	}
	ok(t, q.UpsertMemoryLimitAsk(ctx, store.UpsertMemoryLimitAskParams{
		Repository: "svc-b", RequestID: "r1", Proposals: `[{"a":1}]`, Opened: true,
		AskedAt: tp(t0), Attempts: 2, LastError: sp("boom"), CreatedAt: t0,
	}))
	ok(t, q.UpsertMemoryLimitAsk(ctx, store.UpsertMemoryLimitAskParams{
		Repository: "svc-a", RequestID: "r0", Proposals: `[]`, CreatedAt: t0,
	}))
	// Conflict: created_at stays, everything else follows the new row.
	ok(t, q.UpsertMemoryLimitAsk(ctx, store.UpsertMemoryLimitAskParams{
		Repository: "svc-b", RequestID: "r2", Proposals: `[{"a":2}]`, Opened: false,
		Attempts: 3, CreatedAt: t0.Add(time.Hour),
	}))

	ask, err := q.GetMemoryLimitAsk(ctx, "svc-b")
	ok(t, err)
	eq(t, "request", ask.RequestID, "r2")
	eq(t, "proposals", ask.Proposals, `[{"a":2}]`)
	eq(t, "opened", ask.Opened, false)
	eq(t, "attempts", ask.Attempts, int32(3))
	if ask.AskedAt != nil || ask.LastError != nil {
		t.Fatalf("asked_at/last_error not cleared: %+v", ask)
	}
	eqTime(t, "created", ask.CreatedAt, t0)
	eqTime(t, "updated", ask.UpdatedAt, t0.Add(time.Hour))

	asks, err := q.ListMemoryLimitAsks(ctx)
	ok(t, err)
	if len(asks) != 2 || asks[0].Repository != "svc-a" || asks[1].Repository != "svc-b" {
		t.Fatalf("asks = %+v", asks)
	}

	ok(t, q.DeleteMemoryLimitAsk(ctx, "svc-a"))
	asks, err = q.ListMemoryLimitAsks(ctx)
	ok(t, err)
	eq(t, "asks left", len(asks), 1)
}

func TestMemoryLimitRechecks(t *testing.T) {
	ctx, _, q := open(t)
	ok(t, q.BookMemoryLimitRecheck(ctx, store.BookMemoryLimitRecheckParams{Repository: "a", DueAt: t0, Reason: "deploy"}))
	ok(t, q.BookMemoryLimitRecheck(ctx, store.BookMemoryLimitRecheckParams{Repository: "b", DueAt: t0.Add(time.Hour), Reason: "deploy"}))
	// A newer deploy moves the booking.
	ok(t, q.BookMemoryLimitRecheck(ctx, store.BookMemoryLimitRecheckParams{Repository: "a", DueAt: t0.Add(2 * time.Hour), Reason: "redeploy"}))

	due, err := q.ListDueMemoryLimitRechecks(ctx, t0.Add(90*time.Minute))
	ok(t, err)
	if len(due) != 1 || due[0].Repository != "b" {
		t.Fatalf("due = %+v", due)
	}
	due, err = q.ListDueMemoryLimitRechecks(ctx, t0.Add(3*time.Hour))
	ok(t, err)
	if len(due) != 2 || due[0].Repository != "b" || due[1].Repository != "a" || due[1].Reason != "redeploy" {
		t.Fatalf("due = %+v", due)
	}
	eqTime(t, "due_at", due[1].DueAt, t0.Add(2*time.Hour))

	// Deleting with a stale due_at keeps the moved booking.
	ok(t, q.DeleteMemoryLimitRecheck(ctx, store.DeleteMemoryLimitRecheckParams{Repository: "a", DueAt: t0}))
	due, _ = q.ListDueMemoryLimitRechecks(ctx, t0.Add(3*time.Hour))
	eq(t, "still booked", len(due), 2)
	ok(t, q.DeleteMemoryLimitRecheck(ctx, store.DeleteMemoryLimitRecheckParams{Repository: "a", DueAt: t0.Add(2 * time.Hour)}))
	due, _ = q.ListDueMemoryLimitRechecks(ctx, t0.Add(3*time.Hour))
	eq(t, "after delete", len(due), 1)

	ok(t, q.UpsertMemoryLimitAsk(ctx, store.UpsertMemoryLimitAskParams{Repository: "b", RequestID: "r", Proposals: "[]", CreatedAt: t0}))
	ok(t, q.DeleteMemoryLimitStateByRepository(ctx, "b"))
	due, _ = q.ListDueMemoryLimitRechecks(ctx, t0.Add(3*time.Hour))
	eq(t, "rechecks after state delete", len(due), 0)
	asks, _ := q.ListMemoryLimitAsks(ctx)
	eq(t, "asks after state delete", len(asks), 0)
}

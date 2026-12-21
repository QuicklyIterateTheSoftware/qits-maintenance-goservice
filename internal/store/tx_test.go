package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestInTxCommitsOrRollsEverythingBack(t *testing.T) {
	ctx, pool, q := open(t)
	release := func(q *store.Queries, ver string) error {
		_, err := q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "qits-tx", Version: ver, Sha: "s", OccurredAt: t0})
		return err
	}
	ok(t, q.InTx(ctx, func(q *store.Queries) error { return release(q, "1") }))
	boom := errors.New("boom")
	if err := q.InTx(ctx, func(q *store.Queries) error {
		ok(t, release(q, "2"))
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	var n int
	ok(t, pool.QueryRow(ctx, `SELECT count(*) FROM mt_release WHERE repository = 'qits-tx'`).Scan(&n))
	eq(t, "rows", n, 1)

	// Inside a transaction, InTx nests as a savepoint.
	tx, err := pool.Begin(ctx)
	ok(t, err)
	ok(t, q.WithTx(tx).InTx(ctx, func(q *store.Queries) error { return release(q, "3") }))
	ok(t, tx.Rollback(ctx))

	// A closed pool cannot begin.
	pool.Close()
	if err := q.InTx(ctx, func(*store.Queries) error { return nil }); err == nil {
		t.Error("a closed pool began a transaction")
	}
}

// noTx is a handle that cannot open a transaction.
type noTx struct{}

func (noTx) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (noTx) Query(context.Context, string, ...interface{}) (pgx.Rows, error) { return nil, nil }
func (noTx) QueryRow(context.Context, string, ...interface{}) pgx.Row        { return nil }

func TestInTxNeedsAHandleThatCanBegin(t *testing.T) {
	if err := store.New(noTx{}).InTx(context.Background(), func(*store.Queries) error { return nil }); !errors.Is(err, store.ErrNoTransactions) {
		t.Errorf("err = %v", err)
	}
}

// A release happened once: a replayed or healed upsert keeps the earliest time
// any writer saw (qits-4316), so the live ledger corrects a row the heal
// stamped later and never moves one forward.
func TestUpsertReleaseKeepsTheEarliestTime(t *testing.T) {
	ctx, _, q := open(t)
	upsert := func(at time.Time) {
		_, err := q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "qits-l", Version: "1", Sha: "s", OccurredAt: at})
		ok(t, err)
	}
	occurred := func() time.Time {
		rels, err := q.ListReleasesByRepository(ctx, "qits-l")
		ok(t, err)
		eq(t, "releases", len(rels), 1)
		return rels[0].OccurredAt
	}
	upsert(t0)
	upsert(t0.Add(time.Hour))
	eqTime(t, "a later time moves nothing", occurred(), t0)
	upsert(t0.Add(-time.Hour))
	eqTime(t, "an earlier time moves the row back", occurred(), t0.Add(-time.Hour))
}

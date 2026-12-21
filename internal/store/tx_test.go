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

func TestReleaseLedgerOwedLifecycle(t *testing.T) {
	ctx, _, q := open(t)
	owe := func(at int, sha string) {
		ok(t, q.OweReleaseLedger(ctx, store.OweReleaseLedgerParams{
			Repository: "qits-o", Version: "1", Project: "qits", Sha: sha, OccurredAt: t0.AddDate(0, 0, at), OwedAt: t0,
		}))
	}
	owe(1, "a")
	owe(0, "b") // a replay keeps the earliest time
	owe(2, "c")
	rows, err := q.ListReleaseLedgerOwed(ctx)
	ok(t, err)
	eq(t, "owed", len(rows), 1)
	eq(t, "sha", rows[0].Sha, "c")
	eqTime(t, "occurred", rows[0].OccurredAt, t0)
	msg := "tree 503"
	ok(t, q.FailReleaseLedgerOwed(ctx, store.FailReleaseLedgerOwedParams{Repository: "qits-o", Version: "1", LastError: &msg}))
	rows, err = q.ListReleaseLedgerOwed(ctx)
	ok(t, err)
	eq(t, "attempts", rows[0].Attempts, int32(1))
	eqp(t, "last error", rows[0].LastError, msg)
	ok(t, q.SettleReleaseLedgerOwed(ctx, store.SettleReleaseLedgerOwedParams{Repository: "qits-o", Version: "1"}))
	rows, err = q.ListReleaseLedgerOwed(ctx)
	ok(t, err)
	eq(t, "owed after settle", len(rows), 0)
}

func TestLowerReleaseOccurredAtOnlyMovesBack(t *testing.T) {
	ctx, _, q := open(t)
	_, err := q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "qits-l", Version: "1", Sha: "s", OccurredAt: t0})
	ok(t, err)
	n, err := q.LowerReleaseOccurredAt(ctx, store.LowerReleaseOccurredAtParams{Repository: "qits-l", Version: "1", OccurredAt: t0.Add(time.Hour)})
	ok(t, err)
	eq(t, "later moves nothing", n, int64(0))
	n, err = q.LowerReleaseOccurredAt(ctx, store.LowerReleaseOccurredAtParams{Repository: "qits-l", Version: "1", OccurredAt: t0.Add(-time.Hour)})
	ok(t, err)
	eq(t, "earlier moves the row", n, int64(1))
}

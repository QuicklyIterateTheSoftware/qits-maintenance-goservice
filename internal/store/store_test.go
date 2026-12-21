package store_test

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// t0 is the fixed reference instant; microsecond precision survives timestamptz.
var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func uid() string               { return ids.New().String() }
func sp(s string) *string       { return &s }
func tp(t time.Time) *time.Time { return &t }

func open(t *testing.T) (context.Context, *db.Pool, *store.Queries) {
	t.Helper()
	pool := testkit.OpenDB(t)
	return context.Background(), pool, store.New(pool)
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eq[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func eqp(t *testing.T, what string, got *string, want string) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %q", what, got, want)
	}
}

func eqTime(t *testing.T, what string, got, want time.Time) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func eqStrs(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
}

func TestWithTx(t *testing.T) {
	ctx, pool, q := open(t)
	tx, err := pool.Begin(ctx)
	ok(t, err)
	ok(t, q.WithTx(tx).InsertSbomCheckRun(ctx, store.InsertSbomCheckRunParams{ID: uid(), RanAt: t0, Filed: true, Report: "in tx"}))
	ok(t, tx.Rollback(ctx))
	if _, err := q.GetLatestSbomCheckRun(ctx); err == nil {
		t.Fatal("rolled back row is visible")
	}

	tx, err = pool.Begin(ctx)
	ok(t, err)
	ok(t, q.WithTx(tx).InsertSbomCheckRun(ctx, store.InsertSbomCheckRunParams{ID: uid(), RanAt: t0, Filed: true, Report: "committed"}))
	ok(t, tx.Commit(ctx))
	run, err := q.GetLatestSbomCheckRun(ctx)
	ok(t, err)
	eq(t, "report", run.Report, "committed")
}

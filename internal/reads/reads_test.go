package reads_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func TestScanAndSbomCheck(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc := reads.Service{Q: store.New(pool)}

	// Unknown / malformed scan -> ErrNotFound
	if _, err := svc.GetScan(ctx, "not-a-uuid"); !errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for bad scan uuid, got %v", err)
	}
	if _, err := svc.LatestSbomCheckReport(ctx); !errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when no sbom check run exists, got %v", err)
	}

	// Insert scan and read back
	scanID := ids.New().String()
	_, err := pool.Exec(ctx, `
		INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at, finished_at)
		VALUES ($1, 'INTERNAL', 'contract-service', 'MANUAL', 'SUCCEEDED', $2, $2)
	`, scanID, now)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := svc.GetScan(ctx, scanID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.ID != scanID || scan.Scope != "INTERNAL" || scan.Status != "SUCCEEDED" {
		t.Fatalf("unexpected scan: %+v", scan)
	}

	// Insert SBOM check run and read back
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_sbom_check_run (id, ran_at, filed, report)
		VALUES ($1, $2, false, '{"ranAt":"2026-01-01T00:00:00Z","filed":false,"entries":[],"warnings":[],"tickets":[]}')
	`, ids.New(), now)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := svc.LatestSbomCheckReport(ctx)
	if err != nil || len(raw) == 0 {
		t.Fatalf("expected sbom check report, got %q err=%v", string(raw), err)
	}
}

func TestGetScanNotFoundAndUnfinished(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	svc := reads.Service{Q: store.New(pool)}

	if _, err := svc.GetScan(ctx, ids.New().String()); !errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("unknown valid uuid: want ErrNotFound, got %v", err)
	}

	id := ids.New().String()
	started := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at, message)
		VALUES ($1, 'INTERNAL', NULL, 'MANUAL', 'RUNNING', $2, 'working')`, id, started); err != nil {
		t.Fatal(err)
	}
	scan, err := svc.GetScan(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if scan.FinishedAt != nil || scan.Repository != nil || scan.Message == nil || *scan.Message != "working" || !scan.StartedAt.Equal(started) {
		t.Fatalf("unexpected unfinished scan: %+v", scan)
	}
}

func TestReadsPropagateDatabaseErrors(t *testing.T) {
	pool := testkit.OpenDB(t)
	svc := reads.Service{Q: store.New(pool)}
	pool.Close()
	ctx := context.Background()

	if _, err := svc.GetScan(ctx, ids.New().String()); err == nil || errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("GetScan: want database error, got %v", err)
	}
	if _, err := svc.LatestSbomCheckReport(ctx); err == nil || errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("LatestSbomCheckReport: want database error, got %v", err)
	}
}

package reads_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func TestScanSbomCheckAndDependencyChanges(t *testing.T) {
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

	// Insert bump + bump dependency provenance and query by result_sha
	bumpID := ids.New()
	sha := "d1e2b3a4c5d6e7f8091a2b3c4d5e6f708192a3b4"
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, mode, status, started_at, finished_at, result_sha)
		VALUES ($1, 'contract-service', 'dependency-bump', 'maintenance/automations/dependency-bump/1', 'dev', 'FOLD', 'AUTOMATION', 'SUCCEEDED', $2, $2, $3)
	`, bumpID, now, sha)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_bump_dependency (id, bump_id, position, ecosystem, manifest_path, name, from_version, to_version, upstream_repository, versions)
		VALUES ($1, $2, 0, 'maven', 'pom.xml', 'eu.wohlben.qits:core', '2026.1216.1', '2026.1217.1', 'core-lib',
			'[{"version":"2026.1217.1","releaseRequestQualifiedId":"core-rr-1","tickets":["qits-4039"],"ticketsRead":true}]')
	`, ids.New(), bumpID)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := svc.DependencyChanges(ctx, []string{sha, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes.Commits) != 1 || changes.Commits[0].SHA != sha || len(changes.Commits[0].Dependencies) != 1 {
		t.Fatalf("unexpected dependency changes: %+v", changes)
	}
	if len(changes.Commits[0].Dependencies[0].Versions) != 1 || changes.Commits[0].Dependencies[0].Versions[0].Tickets[0] != "qits-4039" {
		t.Fatalf("unexpected provenance versions: %+v", changes.Commits[0].Dependencies[0].Versions)
	}
}

func insertBump(t *testing.T, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, id, sha string, started time.Time, finished *time.Time) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, mode, status, started_at, finished_at, result_sha)
		VALUES ($1, 'svc', 'dependency-bump', 'maintenance/b', 'dev', 'FOLD', 'AUTOMATION', 'SUCCEEDED', $2, $3, $4)
	`, id, started, finished, sha)
	if err != nil {
		t.Fatal(err)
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
	if _, err := svc.DependencyChanges(ctx, []string{"abc"}); err == nil {
		t.Fatal("DependencyChanges: want database error")
	}
}

func TestDependencyChangesPicksNewestBumpAndNormalisesVersions(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	svc := reads.Service{Q: store.New(pool)}
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	at := func(h int) *time.Time { v := t0.Add(time.Duration(h) * time.Hour); return &v }

	type bumpRow struct {
		sha      string
		started  time.Time
		finished *time.Time
	}
	// Each case holds several bumps for one sha; wantStart identifies the winner by started_at.
	cases := []struct {
		name      string
		bumps     []bumpRow
		wantStart time.Time
	}{
		{"later finish wins", []bumpRow{{"aa01", t0, at(1)}, {"aa01", t0.Add(time.Hour), at(5)}, {"aa01", t0.Add(2 * time.Hour), at(3)}}, t0.Add(time.Hour)},
		{"equal finish falls back to start", []bumpRow{{"aa02", t0, at(2)}, {"aa02", t0.Add(time.Minute), at(2)}}, t0.Add(time.Minute)},
		{"finished beats unfinished", []bumpRow{{"aa03", t0.Add(time.Hour), nil}, {"aa03", t0, at(1)}, {"aa03", t0.Add(2 * time.Hour), nil}}, t0},
		{"unfinished older than finished loses", []bumpRow{{"aa05", t0, nil}, {"aa05", t0.Add(time.Hour), at(2)}}, t0.Add(time.Hour)},
		{"both unfinished newest start", []bumpRow{{"aa04", t0, nil}, {"aa04", t0.Add(time.Hour), nil}}, t0.Add(time.Hour)},
	}
	bumpIDs := map[string]map[time.Time]string{}
	for _, c := range cases {
		for _, b := range c.bumps {
			id := ids.New().String()
			insertBump(t, pool, id, b.sha, b.started, b.finished)
			if bumpIDs[b.sha] == nil {
				bumpIDs[b.sha] = map[time.Time]string{}
			}
			bumpIDs[b.sha][b.started] = id
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sha := c.bumps[0].sha
			got, err := svc.DependencyChanges(ctx, []string{"  " + strings.ToUpper(sha) + " ", sha})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Commits) != 1 || got.Commits[0].SHA != sha {
				t.Fatalf("want one deduplicated lower-case commit %q, got %+v", sha, got)
			}
			if want := bumpIDs[sha][c.wantStart]; got.Commits[0].BumpID != want {
				t.Fatalf("picked bump %s, want %s", got.Commits[0].BumpID, want)
			}
		})
	}

	// A bump without result_sha is ignored; dependency rows cover blank, malformed and null-ticket versions.
	bumpID := ids.New().String()
	insertBump(t, pool, bumpID, "bb01", t0, at(1))
	for i, v := range []string{"", "not json", `[{"version":"1.0"}]`} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_bump_dependency (id, bump_id, position, ecosystem, manifest_path, name, to_version, versions)
			VALUES ($1, $2, $3, 'maven', 'pom.xml', $4, '1.0', $5)`,
			ids.New(), bumpID, i, "dep"+string(rune('a'+i)), v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := svc.DependencyChanges(ctx, []string{"bb01"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Commits) != 1 || len(got.Commits[0].Dependencies) != 3 {
		t.Fatalf("unexpected result: %+v", got)
	}
	deps := got.Commits[0].Dependencies
	if len(deps[0].Versions) != 0 || deps[0].Versions == nil {
		t.Fatalf("blank versions should be an empty non-nil slice: %#v", deps[0].Versions)
	}
	if deps[1].Versions == nil {
		t.Fatal("malformed versions should still be non-nil")
	}
	if len(deps[2].Versions) != 1 || deps[2].Versions[0].Tickets == nil || len(deps[2].Versions[0].Tickets) != 0 {
		t.Fatalf("null tickets should become empty slice: %+v", deps[2].Versions)
	}

	empty, err := svc.DependencyChanges(ctx, nil)
	if err != nil || empty.Commits == nil || len(empty.Commits) != 0 {
		t.Fatalf("no shas: want empty non-nil commits, got %+v err=%v", empty, err)
	}
}

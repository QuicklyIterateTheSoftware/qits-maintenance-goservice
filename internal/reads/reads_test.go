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

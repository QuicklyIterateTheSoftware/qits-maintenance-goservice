package graph_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

var errInjected = errors.New("injected database failure")

// faultDB fails every statement whose text names the query `name`.
type faultDB struct {
	inner store.DBTX
	name  string
}

func (f faultDB) hit(sql string) bool { return strings.Contains(sql, "-- name: "+f.name+" ") }

func (f faultDB) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	if f.hit(sql) {
		return pgconn.CommandTag{}, errInjected
	}
	return f.inner.Exec(ctx, sql, args...)
}

func (f faultDB) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	if f.hit(sql) {
		return nil, errInjected
	}
	return f.inner.Query(ctx, sql, args...)
}

type errRow struct{}

func (errRow) Scan(...any) error { return errInjected }

func (f faultDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	if f.hit(sql) {
		return errRow{}
	}
	return f.inner.QueryRow(ctx, sql, args...)
}

func TestServicePropagatesDatabaseFailures(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO mt_repository (name, status, dependency_bumps) VALUES ('lib', 'OK', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'npm', '@qits/lib', '1', 'lib', now(), 'INGESTED')`, ids.New()); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		fail string
		call func(graph.Service) error
	}{
		{"refresh edges", "RefreshDependencyEdges", func(s graph.Service) error { return s.RefreshEdges(ctx) }},
		{"refresh summary", "RefreshArtifactDependentSummary", func(s graph.Service) error { return s.RefreshSummary(ctx) }},
		{"downstream resolve", "ResolveCanonicalRepository", func(s graph.Service) error { _, err := s.Downstream(ctx, "lib"); return err }},
		{"downstream closure", "DownstreamClosure", func(s graph.Service) error { _, err := s.Downstream(ctx, "lib"); return err }},
		{"dependents latest", "GetLatest", func(s graph.Service) error { _, err := s.Dependents(ctx, "npm", "@qits/lib", false); return err }},
		{"dependents newest", "ArtifactDependentsNewest", func(s graph.Service) error { _, err := s.Dependents(ctx, "npm", "@qits/lib", false); return err }},
		{"dependents all", "ArtifactDependentsAll", func(s graph.Service) error { _, err := s.Dependents(ctx, "npm", "@qits/lib", true); return err }},
		{"transitives", "ArtifactTransitivesForRepository", func(s graph.Service) error { _, err := s.Transitives(ctx, "lib"); return err }},
		{"artifacts", "ListArtifactsWithSummary", func(s graph.Service) error { _, err := s.Artifacts(ctx); return err }},
		{"artifact versions", "ListArtifactVersions", func(s graph.Service) error { _, err := s.ArtifactVersions(ctx, "npm", "@qits/lib"); return err }},
		{"repository dependents artifacts", "RepositoryNewestArtifacts", func(s graph.Service) error { _, err := s.RepositoryDependents(ctx, "lib"); return err }},
		{"repository dependents per artifact", "ArtifactDependentsNewest", func(s graph.Service) error { _, err := s.RepositoryDependents(ctx, "lib"); return err }},
		{"archive blockers resolve", "ResolveCanonicalRepository", func(s graph.Service) error { _, err := s.ArchiveBlockers(ctx, "lib"); return err }},
		{"archive blockers query", "ArchiveBlockersForRepository", func(s graph.Service) error { _, err := s.ArchiveBlockers(ctx, "lib"); return err }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := graph.Service{Q: store.New(faultDB{inner: pool, name: c.fail})}
			if err := c.call(svc); !errors.Is(err, errInjected) {
				t.Fatalf("want injected failure, got %v", err)
			}
		})
	}
}

func TestDownstreamBlankAndUnknownSpelling(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	svc := graph.Service{Q: store.New(pool)}
	for _, spelling := range []string{"", "   ", "no-such-repository"} {
		c, err := svc.Downstream(ctx, spelling)
		if err != nil {
			t.Fatalf("%q: %v", spelling, err)
		}
		if c.Repository != spelling && spelling != "no-such-repository" {
			t.Fatalf("%q: repository echoed as %q", spelling, c.Repository)
		}
		if c.Downstream == nil || len(c.Downstream) != 0 {
			t.Fatalf("%q: want empty non-nil downstream, got %#v", spelling, c.Downstream)
		}
	}
	blank, err := svc.ArchiveBlockers(ctx, "  ")
	if err != nil || blank.Blocked || blank.Repository != "" || blank.Blockers == nil || len(blank.Blockers) != 0 {
		t.Fatalf("blank archive-blockers spelling: %+v err=%v", blank, err)
	}
}

func TestDefaultLoggerWarnsOnBounds(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	svc := graph.Service{Q: store.New(pool)} // nil Log falls back to slog.Default
	for _, n := range []string{"a", "b"} {
		if _, err := pool.Exec(ctx, `INSERT INTO mt_repository (name, status, dependency_bumps) VALUES ($1, 'OK', true)`, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, 'b', 'sub', 'gitlink', 'a', 'abc', 'INTERNAL', 'submodule:sub')`, ids.New()); err != nil {
		t.Fatal(err)
	}
	if err := svc.RefreshEdges(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := svc.DownstreamBounded(ctx, "a", 0)
	if err != nil || len(c.Downstream) != 0 || !c.Truncated {
		t.Fatalf("bounded closure: %+v err=%v", c, err)
	}
}

func TestArtifactVersionsAndArtifactOrdering(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	svc := graph.Service{Q: store.New(pool)}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	if _, err := pool.Exec(ctx, `INSERT INTO mt_repository (name, status, dependency_bumps) VALUES ('lib', 'OK', true)`); err != nil {
		t.Fatal(err)
	}
	// Same name in two ecosystems (ordering falls back to ecosystem) plus a second name.
	rows := []struct{ eco, name, ver string }{
		{"npm", "shared", "2"}, {"maven", "shared", "2"}, {"npm", "alpha", "1"},
	}
	for _, r := range rows {
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, $2, $3, $4, 'lib', $5, 'INGESTED')`, ids.New(), r.eco, r.name, r.ver, now); err != nil {
			t.Fatal(err)
		}
	}
	// Two versions of one coordinate: one ingested with an error text, one without a repository.
	ingested := now.Add(-time.Hour)
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status, sbom_error, ingested_at)
		VALUES ($1, 'npm', 'versioned', '1', 'lib', $2, 'FAILED', 'boom', $3),
		       ($4, 'npm', 'versioned', '2', NULL, $5, 'PENDING', NULL, NULL)`,
		ids.New(), now.Add(-2*time.Hour), ingested, ids.New(), now); err != nil {
		t.Fatal(err)
	}
	if err := svc.RefreshSummary(ctx); err != nil {
		t.Fatal(err)
	}

	versions, err := svc.ArtifactVersions(ctx, " NPM ", "versioned")
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 2 {
		t.Fatalf("want 2 versions, got %+v", versions)
	}
	byVersion := map[string]graph.ArtifactVersion{}
	for _, v := range versions {
		byVersion[v.Version] = v
	}
	v1, v2 := byVersion["1"], byVersion["2"]
	if v1.Repository == nil || *v1.Repository != "lib" || v1.SbomError == nil || *v1.SbomError != "boom" ||
		v1.IngestedAt == nil || !v1.IngestedAt.Equal(ingested) || v1.SbomStatus != "FAILED" {
		t.Fatalf("version 1: %+v", v1)
	}
	if v2.Repository != nil || v2.SbomError != nil || v2.IngestedAt != nil || v2.SbomStatus != "PENDING" {
		t.Fatalf("version 2: %+v", v2)
	}
	if none, err := svc.ArtifactVersions(ctx, "npm", "missing"); err != nil || none == nil || len(none) != 0 {
		t.Fatalf("unknown coordinate: %#v err=%v", none, err)
	}

	arts, err := svc.Artifacts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, a := range arts {
		order = append(order, a.Ecosystem+":"+a.Name)
	}
	if got, want := strings.Join(order, ","), "npm:alpha,maven:shared,npm:shared,npm:versioned"; got != want {
		t.Fatalf("artifact order = %s, want %s", got, want)
	}
}

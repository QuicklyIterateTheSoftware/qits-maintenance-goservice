package adoption_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

var errInjected = errors.New("injected database failure")

// faultDB fails the nth (1-based) statement whose text names the query `name`.
type faultDB struct {
	inner store.DBTX
	name  string
	nth   int32
	seen  atomic.Int32
}

func (f *faultDB) hit(sql string) bool {
	return f.name != "" && strings.Contains(sql, "-- name: "+f.name+" ") && f.seen.Add(1) == f.nth
}

func (f *faultDB) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	if f.hit(sql) {
		return pgconn.CommandTag{}, errInjected
	}
	return f.inner.Exec(ctx, sql, args...)
}

func (f *faultDB) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	if f.hit(sql) {
		return nil, errInjected
	}
	return f.inner.Query(ctx, sql, args...)
}

type errRow struct{}

func (errRow) Scan(...any) error { return errInjected }

func (f *faultDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	if f.hit(sql) {
		return errRow{}
	}
	return f.inner.QueryRow(ctx, sql, args...)
}

const (
	coreCatalog = "00000000-0000-4000-8000-0000000000c1"
	midCatalog  = "00000000-0000-4000-8000-0000000000c2"
	appCatalog  = "00000000-0000-4000-8000-0000000000c3"
	coreSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type world struct {
	pool store.DBTX
	q    *store.Queries
	now  time.Time
}

func exec(t *testing.T, db store.DBTX, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

// seedWorld builds core-lib -> mid-lib -> app-svc, with several coordinates and registry
// rows on core-lib and SBOM / ledger / gitlink adoption evidence on mid-lib.
func seedWorld(t *testing.T) world {
	t.Helper()
	ctx := context.Background()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }

	for _, r := range []struct{ name, project, cat, arch string }{
		{"core-lib", "qits", coreCatalog, "LIBRARY"},
		{"mid-lib", "other", midCatalog, "LIBRARY"},
		{"app-svc", "qits", appCatalog, "SERVICE"},
	} {
		if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{
			Name: r.name, Project: strPtr(r.project), CatalogID: strPtr(r.cat), Archetype: strPtr(r.arch),
			MainBranch: strPtr("main"), Status: "OK", DependencyBumps: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	art := func(eco, name, ver, repo string, at time.Time) string {
		id := uuid.NewString()
		exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1,$2,$3,$4,$5,$6,'INGESTED')`, id, eco, name, ver, repo, at)
		return id
	}
	art("npm", "@qits/core", "2026.901.1", "core-lib", ago(30))
	art("npm", "@qits/core", "2026.905.1", "core-lib", ago(20))
	art("npm", "@qits/core", "2026.910.1", "core-lib", ago(10))
	art("npm", "@qits/core-extra", "2026.905.1", "core-lib", ago(19))
	art("maven", "eu.wohlben.qits:core", "2026.920.1", "core-lib", ago(5))
	art("gitlink", "core-lib", "2026.905.1", "core-lib", ago(18))
	art("rubygems", "core", "2026.905.1", "core-lib", ago(18))
	art("npm", "@qits/core-blank", " ", "core-lib", ago(18))
	midArt := art("npm", "@qits/mid", "2026.906.1", "mid-lib", ago(6))
	exec(t, pool, `INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct)
		VALUES ($1,$2,'npm','@qits/core','2026.905.1',true)`, uuid.NewString(), midArt)

	rel := func(repo, ver, sha string, at time.Time) string {
		id := uuid.NewString()
		exec(t, pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES ($1,$2,$3,$4,$5,true)`,
			id, repo, ver, sha, at)
		return id
	}
	rel("core-lib", "2026.905.1", coreSHA, ago(20))
	rel("core-lib", "2026.930.1", "dddddddddddddddddddddddddddddddddddddddd", ago(1))
	midRel := rel("mid-lib", "2026.907.1", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ago(7))
	for _, p := range []struct{ eco, name, ver string }{
		{"npm", "@qits/core", "2026.905.1"},
		{"gitlink", "core-lib", coreSHA[:12]},
	} {
		exec(t, pool, `INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version) VALUES ($1,$2,$3,$4,$5)`,
			uuid.NewString(), midRel, p.eco, p.name, p.ver)
	}

	for _, p := range []struct{ repo, name, ver string }{
		{"mid-lib", "@qits/core", "2026.905.1"},
		{"app-svc", "@qits/mid", "2026.906.1"},
	} {
		if err := q.InsertPin(ctx, store.InsertPinParams{
			ID: uuid.NewString(), Repository: p.repo, ManifestPath: "package.json", Ecosystem: "npm",
			Name: p.name, Version: p.ver, Kind: "INTERNAL", Location: "dep:" + p.name,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := (graph.Service{Q: q}).RefreshEdges(ctx); err != nil {
		t.Fatal(err)
	}
	return world{pool: pool, q: q, now: now}
}

func (w world) service(db store.DBTX, cache bool) adoption.Service {
	q := store.New(db)
	return adoption.Service{Q: q, Graph: graph.Service{Q: q}, CacheEnabled: cache, Clock: func() time.Time { return w.now }}
}

func TestByReleaseEvidencePaths(t *testing.T) {
	w := seedWorld(t)
	svc := w.service(w.pool, false)
	ctx := context.Background()

	t.Run("sbom, ledger and gitlink evidence pick the earliest release", func(t *testing.T) {
		j, err := svc.ByRelease(ctx, "core-lib", "2026.905.1")
		if err != nil {
			t.Fatal(err)
		}
		if j.Repository != "core-lib" || j.Version != "2026.905.1" {
			t.Fatalf("unexpected journey header: %+v", j)
		}
		// Coordinates at or before the version, in first-seen order; gitlink, unknown ecosystem,
		// blank version and the newer-only maven coordinate are excluded.
		var pkgs []string
		for _, p := range j.Packages {
			pkgs = append(pkgs, p.Ecosystem+":"+p.Name)
		}
		if got := strings.Join(pkgs, ","); got != "npm:@qits/core,npm:@qits/core-extra" {
			t.Fatalf("packages = %s", got)
		}
		if len(j.Adopters) != 2 {
			t.Fatalf("adopters: %+v", j.Adopters)
		}
		mid, app := j.Adopters[0], j.Adopters[1]
		if mid.Repository != "mid-lib" || mid.State != adoption.StateAdopted || *mid.AdoptedVersion != "2026.907.1" ||
			mid.RepositoryStatus == nil || *mid.RepositoryStatus != "OK" || mid.Depth != 1 {
			t.Fatalf("mid-lib: %+v", mid)
		}
		if want := w.now.Add(-7 * time.Hour); !mid.AdoptedAt.Equal(want) {
			t.Fatalf("adoptedAt = %v, want %v (the ledger/gitlink release, earlier than the SBOM artifact)", mid.AdoptedAt, want)
		}
		if app.Repository != "app-svc" || app.State != adoption.StatePending || app.AdoptedVersion != nil || app.AdoptedAt != nil {
			t.Fatalf("app-svc: %+v", app)
		}
	})

	t.Run("version known only from a release row", func(t *testing.T) {
		j, err := svc.ByRelease(ctx, "core-lib", "2026.930.1")
		if err != nil {
			t.Fatal(err)
		}
		if len(j.Packages) == 0 {
			t.Fatal("a release-only version still resolves older coordinates")
		}
		if j.Adopters[0].State != adoption.StatePending {
			t.Fatalf("nobody carries 2026.930.1 yet: %+v", j.Adopters[0])
		}
	})

	t.Run("unknown version has no packages and nobody adopted", func(t *testing.T) {
		j, err := svc.ByRelease(ctx, "core-lib", "2099.1.1")
		if err != nil {
			t.Fatal(err)
		}
		if len(j.Packages) != 0 || j.Adopters[0].State != adoption.StatePending {
			t.Fatalf("unexpected: %+v", j)
		}
	})

	t.Run("blank version", func(t *testing.T) {
		j, err := svc.ByRelease(ctx, "core-lib", "  ")
		if err != nil || len(j.Packages) != 0 {
			t.Fatalf("blank version: %+v err=%v", j, err)
		}
	})

	t.Run("blank and unknown spelling have no adopters", func(t *testing.T) {
		for _, spelling := range []string{"", "  ", "no-such-repo"} {
			j, err := svc.ByRelease(ctx, spelling, "1")
			if err != nil || len(j.Adopters) != 0 {
				t.Fatalf("spelling %q: %+v err=%v", spelling, j, err)
			}
		}
	})

	t.Run("catalog id resolves", func(t *testing.T) {
		j, err := svc.ByRelease(ctx, midCatalog, "2026.906.1")
		if err != nil || j.Repository != "mid-lib" || len(j.Adopters) != 1 {
			t.Fatalf("catalog spelling: %+v err=%v", j, err)
		}
	})
}

func TestAdoptionPropagatesDatabaseFailures(t *testing.T) {
	w := seedWorld(t)
	ctx := context.Background()

	byRelease := func(ver string) func(adoption.Service) error {
		return func(s adoption.Service) error { _, err := s.ByRelease(ctx, "core-lib", ver); return err }
	}
	cases := []struct {
		name string
		fail string
		nth  int32
		call func(adoption.Service) error
	}{
		{"resolve canonical", "ResolveCanonicalRepository", 1, byRelease("2026.905.1")},
		{"downstream closure", "DownstreamClosure", 1, byRelease("2026.905.1")},
		{"root spellings", "ListRepositorySpellings", 1, byRelease("2026.905.1")},
		// The second spellings / artifacts / release lookups are mid-lib's carried
		// requirement (carriedCoordinateVersions at its adopting release 2026.907.1).
		{"adopter spellings", "ListRepositorySpellings", 2, byRelease("2026.905.1")},
		{"root artifacts", "ListArtifactsByRepositorySpellings", 1, byRelease("2026.905.1")},
		{"adopter artifacts", "ListArtifactsByRepositorySpellings", 2, byRelease("2026.905.1")},
		{"has release", "HasReleaseVersion", 1, byRelease("2026.930.1")},
		{"adopter has release", "HasReleaseVersion", 1, byRelease("2026.905.1")},
		{"repository statuses", "ListRepositories", 1, byRelease("2026.905.1")},
		{"sbom adoption", "EarliestSbomAdoptions", 1, byRelease("2026.905.1")},
		{"ledger adoption", "EarliestReleasePinAdoptions", 1, byRelease("2026.905.1")},
		{"gitlink adoption", "EarliestGitlinkAdoptions", 1, byRelease("2026.905.1")},
		{"latest candidates", "ListLibraryNewestReleases", 1, func(s adoption.Service) error { _, err := s.Latest(ctx, ""); return err }},
		{"latest journey", "DownstreamClosure", 1, func(s adoption.Service) error { _, err := s.Latest(ctx, ""); return err }},
		{"latest generation", "GetAdoptionGeneration", 1, func(s adoption.Service) error { _, err := s.Latest(ctx, ""); return err }},
		{"refresh generation", "GetAdoptionGeneration", 1, func(s adoption.Service) error { return s.RefreshAll(ctx) }},
		{"refresh candidates", "ListLibraryNewestReleases", 1, func(s adoption.Service) error { return s.RefreshAll(ctx) }},
		{"refresh journey", "DownstreamClosure", 1, func(s adoption.Service) error { return s.RefreshAll(ctx) }},
		{"refresh upsert", "UpsertLatestAdoption", 1, func(s adoption.Service) error { return s.RefreshAll(ctx) }},
		{"mark stale", "BumpAdoptionGeneration", 1, func(s adoption.Service) error { return s.MarkStale(ctx) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := w.service(&faultDB{inner: w.pool, name: c.fail, nth: c.nth}, true)
			if err := c.call(svc); !errors.Is(err, errInjected) {
				t.Fatalf("want injected failure, got %v", err)
			}
		})
	}
}

func TestLatestCacheBehaviour(t *testing.T) {
	w := seedWorld(t)
	ctx := context.Background()
	svc := w.service(w.pool, true)

	// Writes through: a fresh read computes and stores; a second read at the same generation is served from the row.
	first, err := svc.Latest(ctx, " qits ")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Repositories) != 1 || first.Repositories[0].Repository != "core-lib" ||
		first.Repositories[0].Version != "2026.930.1" || first.Repositories[0].Adopters != 2 || first.Repositories[0].Adopted != 0 {
		t.Fatalf("unexpected latest: %+v", first)
	}
	if _, err := w.q.GetLatestAdoption(ctx, "qits"); err != nil {
		t.Fatalf("trimmed project key should be cached: %v", err)
	}
	// An older version stored the repository's id with the answer. It is not answered (qits-4890).
	exec(t, w.pool, `UPDATE mt_latest_adoption SET answer = '{"repositories":[{"repository":"cached","catalogId":"`+coreCatalog+`","version":"9","adopted":0,"adopters":0}]}' WHERE project = 'qits'`)
	cached, err := svc.Latest(ctx, "qits")
	if err != nil || len(cached.Repositories) != 1 || cached.Repositories[0].Repository != "cached" {
		t.Fatalf("expected cached answer, got %+v err=%v", cached, err)
	}
	if raw, err := json.Marshal(cached); err != nil || strings.Contains(string(raw), coreCatalog) {
		t.Fatalf("the stored id is answered: %s err=%v", raw, err)
	}

	// A null-repositories cache row decodes to an empty, non-nil slice.
	exec(t, w.pool, `UPDATE mt_latest_adoption SET answer = '{}' WHERE project = 'qits'`)
	empty, err := svc.Latest(ctx, "qits")
	if err != nil || empty.Repositories == nil || len(empty.Repositories) != 0 {
		t.Fatalf("empty cache row: %+v err=%v", empty, err)
	}

	// Garbage in the cache row is recomputed and repaired.
	exec(t, w.pool, `UPDATE mt_latest_adoption SET answer = 'not json' WHERE project = 'qits'`)
	repaired, err := svc.Latest(ctx, "qits")
	if err != nil || len(repaired.Repositories) != 1 || repaired.Repositories[0].Repository != "core-lib" {
		t.Fatalf("corrupt cache row: %+v err=%v", repaired, err)
	}

	// A stale generation forces recompute.
	exec(t, w.pool, `UPDATE mt_latest_adoption SET answer = '{}' WHERE project = 'qits'`)
	if err := svc.MarkStale(ctx); err != nil {
		t.Fatal(err)
	}
	fresh, err := svc.Latest(ctx, "qits")
	if err != nil || len(fresh.Repositories) != 1 {
		t.Fatalf("stale generation: %+v err=%v", fresh, err)
	}

	// Project filter excludes libraries of other projects; uncached service never writes.
	other, err := w.service(w.pool, false).Latest(ctx, "other")
	if err != nil || len(other.Repositories) != 1 || other.Repositories[0].Repository != "mid-lib" {
		t.Fatalf("project filter: %+v err=%v", other, err)
	}
	if _, err := w.q.GetLatestAdoption(ctx, "other"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("uncached Latest must not persist, got %v", err)
	}
}

func TestRefreshAllStoresEveryProject(t *testing.T) {
	w := seedWorld(t)
	ctx := context.Background()
	svc := w.service(w.pool, true)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"", "qits", "other"} {
		if _, err := w.q.GetLatestAdoption(ctx, project); err != nil {
			t.Fatalf("project %q not refreshed: %v", project, err)
		}
	}
	all, err := svc.Latest(ctx, "")
	if err != nil || len(all.Repositories) != 2 {
		t.Fatalf("all projects: %+v err=%v", all, err)
	}
}

func TestServiceClockDefaultsToWallTime(t *testing.T) {
	w := seedWorld(t)
	ctx := context.Background()
	svc := adoption.Service{Q: w.q, Graph: graph.Service{Q: w.q}, CacheEnabled: true}
	before := time.Now().Add(-time.Minute)
	if _, err := svc.Latest(ctx, ""); err != nil {
		t.Fatal(err)
	}
	row, err := w.q.GetLatestAdoption(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if row.ComputedAt.Before(before) {
		t.Fatalf("computed_at %v should be wall-clock now", row.ComputedAt)
	}
}

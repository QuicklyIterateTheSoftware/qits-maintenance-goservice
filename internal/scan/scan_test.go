package scan_test

import (
	"context"
	"errors"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

type catalog struct {
	entries []scan.CatalogEntry
	err     error
}

func (c catalog) ListRepositories(context.Context) ([]scan.CatalogEntry, error) {
	return c.entries, c.err
}

// emptyRepos answers every repository with one commit and an empty tree.
type emptyRepos struct{}

func (emptyRepos) HeadSha(context.Context, string, string, string) (string, error) {
	return "abc123", nil
}
func (emptyRepos) ListTree(context.Context, string, string, string) ([]scan.TreeEntry, error) {
	return nil, nil
}
func (emptyRepos) ReadBlob(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}

// seeded is a row before the scan: its status and whether it has a pin and a group.
type seeded struct {
	name, project, archetype, status string
}

func seed(t *testing.T, pool *db.Pool, rows []seeded) {
	t.Helper()
	ctx := context.Background()
	for _, r := range rows {
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_repository (name, project, catalog_id, archetype, status, message, dependency_bumps)
			VALUES ($1, $2, $3, $4, $5, 'before', true)`, r.name, r.project, "cat-"+r.name, r.archetype, r.status); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			VALUES ($1, $2, 'pom.xml', 'maven', 'eu.wohlben:lib', '1.0.0', 'INTERNAL', 'dep')`, ids.New(), r.name); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_group (id, repository, name, ordinal, patterns, source)
			VALUES ($1, $2, 'configured', 0, '[]', 'CONFIGURED')`, ids.New(), r.name); err != nil {
			t.Fatal(err)
		}
	}
}

type state struct {
	status, message string
	pins, groups    int
}

func read(t *testing.T, pool *db.Pool, name string) state {
	t.Helper()
	ctx := context.Background()
	var s state
	var msg *string
	if err := pool.QueryRow(ctx, `SELECT status, message FROM mt_repository WHERE name = $1`, name).Scan(&s.status, &msg); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if msg != nil {
		s.message = *msg
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mt_pin WHERE repository = $1`, name).Scan(&s.pins)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mt_group WHERE repository = $1`, name).Scan(&s.groups)
	return s
}

// runScan requests a scan and runs it to the end, in this goroutine.
func runScan(t *testing.T, pool *db.Pool, cat scan.CatalogReader, onlyRepo string) {
	t.Helper()
	q := store.New(pool)
	now := func(_ string, fn func(context.Context)) { fn(context.Background()) }
	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Catalog: cat, GitHost: emptyRepos{}, Submit: now}
	if _, err := svc.Request(context.Background(), "INTERNAL", onlyRepo, "MANUAL"); err != nil {
		t.Fatal(err)
	}
}

func listed(names ...string) []scan.CatalogEntry {
	out := make([]scan.CatalogEntry, 0, len(names))
	for _, n := range names {
		out = append(out, scan.CatalogEntry{Name: n, Project: "qits", CatalogID: "cat-" + n, Archetype: "SERVICE", MainBranch: "main", Declared: true})
	}
	return out
}

func TestFullScanMarksUnlistedRowsAbsent(t *testing.T) {
	pool := testkit.OpenDB(t)
	seed(t, pool, []seeded{
		{"qits-live-service", "qits", "SERVICE", "OK"},
		{"qits-maintenance-service", "qits", "SERVICE", "OK"},
		{"qits-gone-unreachable", "qits", "SERVICE", "UNREACHABLE"},
		{"qits-retired-archived", "qits", "SERVICE", "ARCHIVED"},
		{"qits-retired-undeclared", "qits", "SERVICE", "UNDECLARED"},
		{"qits-retired-absent", "qits", "SERVICE", "ABSENT"},
		{"other-project-service", "other", "SERVICE", "OK"},
		{"other-qits", "other", "PROJECT", "OK"},
	})

	runScan(t, pool, catalog{entries: listed("qits-live-service", "other-project-service", "other-qits")}, "")

	for _, name := range []string{"qits-maintenance-service", "qits-gone-unreachable"} {
		if got := read(t, pool, name); got != (state{"ABSENT", "the catalog no longer lists this repository", 0, 0}) {
			t.Errorf("%s: %+v, want ABSENT with no pins or groups", name, got)
		}
	}
	for _, name := range []string{"qits-retired-archived", "qits-retired-undeclared", "qits-retired-absent"} {
		got := read(t, pool, name)
		if got.message != "before" || got.pins != 1 || got.groups != 1 {
			t.Errorf("%s: %+v, want the row untouched", name, got)
		}
	}
	for _, name := range []string{"qits-live-service", "other-project-service", "other-qits"} {
		if got := read(t, pool, name); got.status != "OK" {
			t.Errorf("%s: %+v, want OK", name, got)
		}
	}
}

func TestScanOfOneRepositoryMarksNothingAbsent(t *testing.T) {
	pool := testkit.OpenDB(t)
	seed(t, pool, []seeded{
		{"qits-live-service", "qits", "SERVICE", "OK"},
		{"qits-maintenance-service", "qits", "SERVICE", "OK"},
	})

	runScan(t, pool, catalog{entries: listed("qits-live-service")}, "qits-live-service")

	if got := read(t, pool, "qits-maintenance-service"); got != (state{"OK", "before", 1, 1}) {
		t.Errorf("qits-maintenance-service: %+v, want the row untouched", got)
	}
}

func TestFailedOrEmptyCatalogMarksNothingAbsent(t *testing.T) {
	for name, cat := range map[string]catalog{
		"failed": {err: errors.New("githost catalog answered 503")},
		"empty":  {entries: []scan.CatalogEntry{}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			seed(t, pool, []seeded{{"qits-maintenance-service", "qits", "SERVICE", "OK"}})

			runScan(t, pool, cat, "")

			if got := read(t, pool, "qits-maintenance-service"); got != (state{"OK", "before", 1, 1}) {
				t.Errorf("qits-maintenance-service: %+v, want the row untouched", got)
			}
		})
	}
}

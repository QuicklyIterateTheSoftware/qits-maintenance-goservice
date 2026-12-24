package scan_test

import (
	"context"
	"errors"
	"maps"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// inProject is a catalog entry of one project; slug "" is one the catalog does not name.
func inProject(name, slug string) scan.CatalogEntry {
	return scan.CatalogEntry{Name: name, ProjectSlug: slug, MainBranch: "main", Declared: true}
}

// heardOf stores the projects as a scan before qits-4959 did: slug by UUID.
func heardOf(t *testing.T, q *store.Queries, slugs store.ProjectSlugs) {
	t.Helper()
	var p store.UpsertProjectsParams
	for key, slug := range slugs {
		p.Ids, p.Slugs = append(p.Ids, key), append(p.Slugs, slug)
	}
	if err := q.UpsertProjects(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

// A scan stores every project the catalog names, also when it scans one
// repository only, and forgets none. A project heard of before keeps its key; a
// new one is stored under its slug.
func TestScanStoresTheProjectsSlugs(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	want := func(step string, slugs store.ProjectSlugs) {
		t.Helper()
		got, err := q.ProjectSlugs(context.Background())
		if err != nil || !maps.Equal(got, slugs) {
			t.Fatalf("%s: slugs = %v, %v, want %v", step, got, err, slugs)
		}
	}
	heardOf(t, q, store.ProjectSlugs{"p-1": "one", "p-9": "gone"})
	scanAll := func(cat catalog, only string) {
		t.Helper()
		svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Catalog: cat, GitHost: emptyRepos{}, Submit: syncSubmit}
		if _, err := svc.Request(context.Background(), "INTERNAL", only, "MANUAL"); err != nil {
			t.Fatal(err)
		}
	}
	scanAll(catalog{entries: []scan.CatalogEntry{
		inProject("a", "one"), inProject("b", "one"), inProject("c", "two"), inProject("d", ""),
	}}, "")
	want("the catalog", store.ProjectSlugs{"p-1": "one", "p-9": "gone", "two": "two"})
	for name, project := range map[string]string{"a": "p-1", "c": "two"} {
		if got, status := rowOf(t, q, name); got != project || status != "OK" {
			t.Errorf("%s = %s %s, want %s OK", name, got, status, project)
		}
	}

	scanAll(catalog{err: errors.New("githost catalog answered 503")}, "")
	want("no catalog", store.ProjectSlugs{"p-1": "one", "p-9": "gone", "two": "two"})

	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, GitHost: emptyRepos{},
		Catalog: catalog{entries: []scan.CatalogEntry{inProject("c", ""), inProject("d", "three")}}}
	svc.ScanOne(context.Background(), inProject("d", "three"))
	want("ScanOne", store.ProjectSlugs{"p-1": "one", "p-9": "gone", "two": "two", "three": "three"})
}

// Without the stored projects a scan would give every row another key: it ends
// FAILED and leaves the rows, their pins and groups as they were.
func TestScanWithoutTheStoredProjectsWritesNothing(t *testing.T) {
	pool := testkit.OpenDB(t)
	seed(t, pool, []seeded{{"x", "p-1", "SERVICE", "OK"}, {"unlisted", "p-1", "SERVICE", "OK"}})
	// Only the read fails: a scan could still write.
	for _, sql := range []string{`ALTER TABLE mt_project ALTER slug DROP NOT NULL`, `INSERT INTO mt_project (id) VALUES ('p-1')`} {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	fJMScan(t, svcFor(pool, emptyRepos{}, inProject("x", "one")))
	for _, name := range []string{"x", "unlisted"} {
		if project, _ := rowOf(t, store.New(pool), name); project != "p-1" {
			t.Errorf("%s: project = %q", name, project)
		}
		if got := read(t, pool, name); got.status != "OK" || got.pins != 1 || got.groups != 1 {
			t.Errorf("%s = %+v, want it as it was", name, got)
		}
	}
	if got := strings1(t, pool, `SELECT status FROM mt_scan`); len(got) != 1 || got[0] != "FAILED" {
		t.Errorf("scan = %v, want FAILED", got)
	}
}

// askedRepos answers as emptyRepos and notes the project and name of every read.
type askedRepos struct {
	emptyRepos
	asked []string
}

func (a *askedRepos) HeadSha(_ context.Context, project, repo, _ string) (string, error) {
	a.asked = append(a.asked, project+"/"+repo)
	return "abc123", nil
}

func rowOf(t *testing.T, q *store.Queries, name string) (project, status string) {
	t.Helper()
	row, err := q.GetRepository(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if row.Project != nil {
		project = *row.Project
	}
	return project, row.Status
}

// Two projects have a repository of one name. The row stays with the project
// it was stored for, whatever the other's is and in whichever order both are
// listed; only when its own is gone does the other one take the name.
func TestScanOfTwoProjectsWithARepositoryOfOneName(t *testing.T) {
	ids := store.ProjectSlugs{"p-1": "one", "p-2": "two"}
	own, other := inProject("x", "one"), inProject("x", "two")
	archived, undeclared := other, other
	archived.Archived, undeclared.Declared = true, false
	for name, entries := range map[string][]scan.CatalogEntry{
		"own first":               {own, other},
		"other first":             {other, own},
		"the other is archived":   {own, archived},
		"the other is undeclared": {own, undeclared},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			q := store.New(pool)
			heardOf(t, q, ids)
			seed(t, pool, []seeded{{"x", "p-1", "SERVICE", "OK"}})
			gh := &askedRepos{}
			svc := svcFor(pool, gh, entries...)
			fJMScan(t, svc)
			if project, status := rowOf(t, q, "x"); project != "p-1" || status != "OK" {
				t.Errorf("row = %s %s, want p-1 OK", project, status)
			}
			if len(gh.asked) != 1 || gh.asked[0] != "one/x" {
				t.Errorf("asked %v, want one/x alone", gh.asked)
			}
		})
	}

	t.Run("no row yet: the one in use", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		heardOf(t, store.New(pool), ids)
		svc := svcFor(pool, emptyRepos{}, archived, own)
		fJMScan(t, svc)
		if project, status := rowOf(t, store.New(pool), "x"); project != "p-1" || status != "OK" {
			t.Errorf("row = %s %s, want p-1 OK", project, status)
		}
	})

	t.Run("its own is gone", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		seed(t, pool, []seeded{{"x", "p-1", "SERVICE", "OK"}})
		heardOf(t, store.New(pool), ids)
		svc := svcFor(pool, emptyRepos{}, other)
		fJMScan(t, svc)
		if project, status := rowOf(t, store.New(pool), "x"); project != "p-2" || status != "OK" {
			t.Errorf("row = %s %s, want p-2 OK", project, status)
		}
	})
}

// A row whose project cannot be told, an entry without a project, or one without
// a name leaves the inventory's rows and their pins as they were.
func TestScanWithAnUnclearCatalogLeavesTheRows(t *testing.T) {
	one, two := store.ProjectSlugs{"p-1": "one"}, store.ProjectSlugs{"p-1": "one", "p-2": "two"}
	nameless := scan.CatalogEntry{ProjectSlug: "one", CatalogID: "cat-x", MainBranch: "main", Declared: true}
	noID := nameless
	noID.CatalogID = ""
	y := inProject("y", "one")
	for name, tc := range map[string]struct {
		heard   store.ProjectSlugs
		entries []scan.CatalogEntry
	}{
		"the project has no slug":                     {one, []scan.CatalogEntry{y, inProject("x", "")}},
		"the row's project is unknown":                {nil, []scan.CatalogEntry{y, inProject("x", "two"), inProject("x", "one")}},
		"a namesake has no project":                   {one, []scan.CatalogEntry{y, inProject("x", "one"), inProject("x", "")}},
		"listed without a name":                       {one, []scan.CatalogEntry{y, nameless}},
		"listed without a name and without an id":     {one, []scan.CatalogEntry{y, noID}},
		"without a name beside another project's one": {two, []scan.CatalogEntry{nameless, inProject("x", "two")}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			q := store.New(pool)
			heardOf(t, q, tc.heard)
			seed(t, pool, []seeded{{"x", "p-1", "SERVICE", "OK"}})
			fJMScan(t, svcFor(pool, emptyRepos{}, tc.entries...))
			if project, _ := rowOf(t, q, "x"); project != "p-1" {
				t.Errorf("project = %q", project)
			}
			if got := read(t, pool, "x"); got.status != "OK" || got.pins != 1 || got.groups != 1 {
				t.Errorf("row = %+v, want it as it was", got)
			}
		})
	}
}

// A scan asked for one repository that could not be decided ends FAILED.
func TestScanOfOneUndecidedRepositoryFails(t *testing.T) {
	pool := testkit.OpenDB(t)
	svc := svcFor(pool, emptyRepos{}, inProject("x", ""))
	if _, err := svc.Request(context.Background(), "INTERNAL", "x", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	got := strings1(t, pool, `SELECT status || ': ' || message FROM mt_scan`)
	if len(got) != 1 || got[0] != `FAILED: x was not scanned: the catalog names no project for it` {
		t.Errorf("scan = %v", got)
	}
}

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

// A scan stores the slug of every project the catalog names, also when it
// scans one repository only, and forgets none it has heard of.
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

	ids := projects{"one": "p-1", "two": "p-2", "three": "p-3", "unlisted": "p-4"}
	scanAll := func(ids projects, cat catalog, only string) {
		t.Helper()
		svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Projects: ids, Catalog: cat, GitHost: emptyRepos{}, Submit: syncSubmit}
		if _, err := svc.Request(context.Background(), "INTERNAL", only, "MANUAL"); err != nil {
			t.Fatal(err)
		}
	}
	scanAll(ids, catalog{entries: []scan.CatalogEntry{
		inProject("a", "one"), inProject("b", "one"), inProject("c", "two"), inProject("d", ""),
	}}, "a")
	want("one repository", store.ProjectSlugs{"p-1": "one", "p-2": "two"})

	scanAll(ids, catalog{err: errors.New("githost catalog answered 503")}, "")
	want("no catalog", store.ProjectSlugs{"p-1": "one", "p-2": "two"})

	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, GitHost: emptyRepos{}, Projects: ids,
		Catalog: catalog{entries: []scan.CatalogEntry{inProject("c", ""), inProject("d", "three")}}}
	svc.ScanOne(context.Background(), inProject("d", "three"))
	want("ScanOne", store.ProjectSlugs{"p-1": "one", "p-2": "two", "p-3": "three"})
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
	ids := projects{"one": "p-1", "two": "p-2"}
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
			seed(t, pool, []seeded{{"x", "p-1", "SERVICE", "OK"}})
			gh := &askedRepos{}
			svc := svcFor(pool, gh, entries...)
			svc.Projects = ids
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
		svc := svcFor(pool, emptyRepos{}, archived, own)
		svc.Projects = ids
		fJMScan(t, svc)
		if project, status := rowOf(t, store.New(pool), "x"); project != "p-1" || status != "OK" {
			t.Errorf("row = %s %s, want p-1 OK", project, status)
		}
	})

	t.Run("its own is gone", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		seed(t, pool, []seeded{{"x", "p-1", "SERVICE", "OK"}})
		svc := svcFor(pool, emptyRepos{}, other)
		svc.Projects = ids
		fJMScan(t, svc)
		if project, status := rowOf(t, store.New(pool), "x"); project != "p-2" || status != "OK" {
			t.Errorf("row = %s %s, want p-2 OK", project, status)
		}
	})
}

// A project whose id is not known, or a row without a name, leaves the
// inventory's rows and their pins as they were.
func TestScanWithAnUnclearCatalogLeavesTheRows(t *testing.T) {
	nameless := scan.CatalogEntry{ProjectSlug: "one", CatalogID: "cat-x", MainBranch: "main", Declared: true}
	noID := nameless
	noID.CatalogID = ""
	y := inProject("y", "one")
	for name, tc := range map[string]struct {
		ids     projects
		entries []scan.CatalogEntry
	}{
		"the project is unknown":                      {projects{"one": "p-1"}, []scan.CatalogEntry{y, inProject("x", "new")}},
		"the project has no slug":                     {projects{"one": "p-1"}, []scan.CatalogEntry{y, inProject("x", "")}},
		"qits-projects is down":                       {nil, []scan.CatalogEntry{inProject("x", "one")}},
		"a namesake's project is unknown":             {projects{"one": "p-1"}, []scan.CatalogEntry{y, inProject("x", "one"), inProject("x", "new")}},
		"listed without a name":                       {projects{"one": "p-1"}, []scan.CatalogEntry{y, nameless}},
		"listed without a name and without an id":     {projects{"one": "p-1"}, []scan.CatalogEntry{y, noID}},
		"without a name beside another project's one": {projects{"one": "p-1", "two": "p-2"}, []scan.CatalogEntry{nameless, inProject("x", "two")}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			q := store.New(pool)
			seed(t, pool, []seeded{{"x", "p-1", "SERVICE", "OK"}})
			svc := svcFor(pool, emptyRepos{}, tc.entries...)
			svc.Projects = tc.ids
			fJMScan(t, svc)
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
	svc := svcFor(pool, emptyRepos{}, inProject("x", "new"))
	if _, err := svc.Request(context.Background(), "INTERNAL", "x", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	got := strings1(t, pool, `SELECT status || ': ' || message FROM mt_scan`)
	if len(got) != 1 || got[0] != `FAILED: x was not scanned: the project with the slug "new" is unknown` {
		t.Errorf("scan = %v", got)
	}
}

// While qits-projects cannot be asked, the slugs stored earlier name the projects.
func TestScanUsesTheStoredSlugsWhileProjectsCannotBeRead(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	if err := q.UpsertProjects(context.Background(), store.UpsertProjectsParams{Ids: []string{"p-1"}, Slugs: []string{"one"}}); err != nil {
		t.Fatal(err)
	}
	svc := svcFor(pool, emptyRepos{}, inProject("x", "one"))
	svc.Projects = projects(nil)
	fJMScan(t, svc)
	if project, status := rowOf(t, q, "x"); project != "p-1" || status != "OK" {
		t.Errorf("row = %s %s, want p-1 OK", project, status)
	}
}

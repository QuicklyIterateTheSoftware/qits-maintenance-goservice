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
func inProject(name, project, slug string) scan.CatalogEntry {
	return scan.CatalogEntry{Name: name, Project: project, ProjectSlug: slug, MainBranch: "main", Declared: true}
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

	runScan(t, pool, catalog{entries: []scan.CatalogEntry{
		inProject("a", "p-1", "one"), inProject("b", "p-1", "one"), inProject("c", "p-2", "two"), inProject("d", "p-3", ""),
	}}, "a")
	want("one repository", store.ProjectSlugs{"p-1": "one", "p-2": "two"})

	runScan(t, pool, catalog{err: errors.New("githost catalog answered 503")}, "")
	want("no catalog", store.ProjectSlugs{"p-1": "one", "p-2": "two"})

	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, GitHost: emptyRepos{},
		Catalog: catalog{entries: []scan.CatalogEntry{inProject("c", "p-2", ""), inProject("d", "p-3", "three")}}}
	svc.ScanOne(context.Background(), inProject("d", "p-3", "three"))
	want("ScanOne", store.ProjectSlugs{"p-1": "one", "p-2": "two", "p-3": "three"})
}

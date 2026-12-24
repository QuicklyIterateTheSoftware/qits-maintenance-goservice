package inventory_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// Both answers name a repository's project by its slug beside its id: null for
// a project no scan has heard of, and for a repository without one.
func TestRepositoriesNameTheirProjectBySlug(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	svc := inventory.Service{Q: q, Graph: graph.Service{Q: q}}
	want := map[string]*string{"known": strPtr("one"), "gone": strPtr("one"), "unknown": nil, "none": nil}
	for _, p := range []store.UpsertRepositoryParams{
		{Name: "known", Project: strPtr("p-1"), Status: "OK"},
		{Name: "gone", Project: strPtr("p-1"), Status: "ABSENT"}, // no scan writes this row again
		{Name: "unknown", Project: strPtr("p-2"), Status: "OK"},
		{Name: "none", Status: "OK"},
	} {
		if err := q.UpsertRepository(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.UpsertProjects(ctx, store.UpsertProjectsParams{Ids: []string{"p-1"}, Slugs: []string{"one"}}); err != nil {
		t.Fatal(err)
	}
	check := func(answer, name string, got *string) {
		t.Helper()
		if w := want[name]; (got == nil) != (w == nil) || got != nil && *got != *w {
			t.Errorf("%s: %s has the project slug %v, want %v", answer, name, got, w)
		}
	}
	all, err := svc.Repositories(ctx)
	if err != nil || len(all) != len(want) {
		t.Fatalf("repositories = %+v, %v", all, err)
	}
	for _, r := range all {
		check("Repositories", r.Name, r.ProjectSlug)
		one, err := svc.Repository(ctx, r.Name)
		if err != nil {
			t.Fatal(err)
		}
		check("Repository", r.Name, one.ProjectSlug)
	}
}

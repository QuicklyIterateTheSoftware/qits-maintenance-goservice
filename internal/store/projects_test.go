package store_test

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestProjectSlugs(t *testing.T) {
	ctx, _, q := open(t)
	slugs, err := q.ProjectSlugs(ctx)
	ok(t, err)
	if len(slugs) != 0 || slugs.Of("p1") != nil || slugs.Of("") != nil {
		t.Fatalf("slugs before any scan = %v", slugs)
	}
	ok(t, q.UpsertProjects(ctx, store.UpsertProjectsParams{Ids: []string{"p1", "p2"}, Slugs: []string{"one", "two"}}))
	ok(t, q.UpsertProjects(ctx, store.UpsertProjectsParams{Ids: []string{"p1", "p3"}, Slugs: []string{"uno", "three"}}))
	slugs, err = q.ProjectSlugs(ctx)
	ok(t, err)
	eqp(t, "changed", slugs.Of(" p1 "), "uno")
	eqp(t, "kept", slugs.Of("p2"), "two")
	eqp(t, "added", slugs.Of("p3"), "three")
	if slugs.Of("p4") != nil {
		t.Fatalf("an unknown project has the slug %q", *slugs.Of("p4"))
	}
}

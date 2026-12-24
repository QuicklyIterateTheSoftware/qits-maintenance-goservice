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
	for slug, id := range map[string]string{"uno": "p1", "one": "", "": ""} {
		if got := slugs.ID(slug); got != id {
			t.Errorf("ID(%q) = %q, want %q", slug, got, id)
		}
	}
	for id, want := range map[string]string{"p1": "uno", "p4": "p4", "two": "two"} {
		if got, err := q.GitProject(ctx, id); err != nil || got != want {
			t.Errorf("GitProject(%q) = %q, %v, want %q", id, got, err, want)
		}
	}
	ok(t, q.UpsertProjects(ctx, store.UpsertProjectsParams{Ids: []string{"p5"}, Slugs: []string{"two"}}))
	if twice, err := q.ProjectSlugs(ctx); err != nil || twice.ID("two") != "" {
		t.Errorf("a slug stored for two projects = %q, %v, want none", twice.ID("two"), err)
	}
	if slugs.Of("p4") != nil {
		t.Fatalf("an unknown project has the slug %q", *slugs.Of("p4"))
	}
}

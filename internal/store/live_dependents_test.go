package store_test

import (
	"strconv"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// Dependents, downstream edges and counts name live repositories only, by what the
// newest version of each artifact contains (qits-4974).
func TestOnlyLiveRepositoriesThatStillContainALibraryDependOnIt(t *testing.T) {
	ctx, _, q := open(t)
	for _, r := range []store.UpsertRepositoryParams{
		{Name: "lib", CatalogID: sp("cat-lib"), Archetype: sp("LIBRARY"), Status: "OK"},
		{Name: "user", CatalogID: sp("cat-user"), Archetype: sp("SERVICE"), Status: "OK"},
		{Name: "dropped", CatalogID: sp("cat-dropped"), Archetype: sp("SERVICE"), Status: "OK"},
		{Name: "unread", CatalogID: sp("cat-unread"), Archetype: sp("SERVICE"), Status: "OK"},
		{Name: "renamed", CatalogID: sp("cat-renamed"), Archetype: sp("SERVICE"), Status: "OK"},
		{Name: "renamed-old", CatalogID: sp("cat-renamed"), Archetype: sp("SERVICE"), Status: "ABSENT"},
		{Name: "archived", CatalogID: sp("cat-archived"), Archetype: sp("SERVICE"), Status: "ARCHIVED"},
	} {
		ok(t, q.UpsertRepository(ctx, r))
	}
	release := func(repo, version string, at time.Time, read bool, embeds ...string) {
		t.Helper()
		id, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: "docker", Name: repo + "-image", Version: version, Repository: sp(repo), OccurredAt: at})
		ok(t, err)
		if read {
			ok(t, q.MarkArtifactIngested(ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: tp(at)}))
		}
		for i, name := range embeds {
			ok(t, q.InsertArtifactComponent(ctx, store.InsertArtifactComponentParams{ID: uid(), ArtifactID: id, Ecosystem: sp("maven"), Name: sp(name), Version: sp(strconv.Itoa(i + 1)), Direct: i == 0}))
		}
	}
	_, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: "maven", Name: "g:lib", Version: "1", Repository: sp("lib"), OccurredAt: t0})
	ok(t, err)
	later := t0.Add(time.Hour)
	release("user", "1", t0, true, "g:lib")
	// An SBOM may list a library twice; it is still one dependent.
	release("user", "2", later, true, "g:lib", "g:lib")
	release("dropped", "1", t0, true, "g:lib")
	release("dropped", "2", later, true, "g:other")
	// The SBOM of version 2 was not read yet, so version 1 still answers.
	release("unread", "1", t0, true, "g:lib")
	release("unread", "2", later, false)
	release("renamed-old", "1", t0, true, "g:lib")
	release("archived", "1", t0, true, "g:lib")
	// The catalog dropped this one without archiving it: the inventory has no row of it.
	release("removed", "1", t0, true, "g:lib")

	want := []string{"renamed", "unread", "user"}

	ok(t, q.RefreshDependencyEdges(ctx))
	closure, err := q.DownstreamClosure(ctx, store.DownstreamClosureParams{Root: "lib", MaxRows: 20})
	ok(t, err)
	var downstream []string
	for _, r := range closure {
		downstream = append(downstream, r.Repository)
	}
	eqStrs(t, "downstream", downstream, want)

	newest, err := q.ArtifactDependentsNewest(ctx, store.ArtifactDependentsNewestParams{Ecosystem: "maven", Name: "g:lib"})
	ok(t, err)
	var dependents []string
	for _, r := range newest {
		dependents = append(dependents, r.Repository+" "+r.Version)
	}
	eqStrs(t, "dependents", dependents, []string{"renamed 1", "unread 1", "user 2"})

	ok(t, q.RefreshArtifactDependentSummary(ctx))
	summary, err := q.ListArtifactsWithSummary(ctx)
	ok(t, err)
	for _, r := range summary {
		if r.Name == "g:lib" {
			eq(t, "dependent count", r.DependentCount, int32(3))
		}
	}

	all, err := q.ArtifactDependentsAll(ctx, store.ArtifactDependentsAllParams{Ecosystem: "maven", Name: "g:lib"})
	ok(t, err)
	eq(t, "the full history", len(all), 8)
}

package store_test

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestDependencyGraph(t *testing.T) {
	w := seed(t)
	ctx, q := w.ctx, w.q

	ok(t, q.RefreshDependencyEdges(ctx))
	// Running again is idempotent.
	ok(t, q.RefreshDependencyEdges(ctx))
	var n int
	ok(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM mt_dependency_edge WHERE upstream_repository='lib' AND downstream_repository='svc-b'`).Scan(&n))
	if n == 0 {
		t.Fatal("lib -> svc-b edge missing")
	}

	rows, err := q.DownstreamClosure(ctx, store.DownstreamClosureParams{Root: "lib", MaxDepth: 5, MaxRows: 10})
	ok(t, err)
	if len(rows) != 2 {
		t.Fatalf("closure = %+v", rows)
	}
	eq(t, "first", rows[0].Repository, "svc-b")
	eq(t, "depth", rows[0].Depth, int32(1))
	eqStrs(t, "via", rows[0].Via, []string{"lib"})
	eqp(t, "catalog", rows[0].CatalogID, "cat-b")
	eqp(t, "archetype", rows[0].Archetype, "SERVICE")
	eqp(t, "status", rows[0].RepositoryStatus, "OK")
	eq(t, "second", rows[1].Repository, "svc-c")
	eq(t, "depth", rows[1].Depth, int32(2))
	eqStrs(t, "via", rows[1].Via, []string{"svc-b"})

	shallow, err := q.DownstreamClosure(ctx, store.DownstreamClosureParams{Root: "lib", MaxDepth: 1, MaxRows: 10})
	ok(t, err)
	eq(t, "depth-1 closure", len(shallow), 1)

	// Stale edges are pruned when the pins that justified them go.
	ok(t, q.DeletePinsByRepository(ctx, "svc-c"))
	ok(t, q.RefreshDependencyEdges(ctx))
	rows, _ = q.DownstreamClosure(ctx, store.DownstreamClosureParams{Root: "lib", MaxDepth: 5, MaxRows: 10})
	eq(t, "closure after prune", len(rows), 1)
}

func TestResolveAndArchiveBlockers(t *testing.T) {
	w := seed(t)
	ctx, q := w.ctx, w.q

	for _, spelling := range []string{"lib-old", "cat-lib", "lib"} {
		r, err := q.ResolveCanonicalRepository(ctx, spelling)
		ok(t, err)
		eq(t, "canonical of "+spelling, r.Repository, "lib")
		eqp(t, "archetype", r.Archetype, "LIBRARY")
		eqp(t, "status", r.Status, "OK")
	}
	unknown, err := q.ResolveCanonicalRepository(ctx, "nobody")
	ok(t, err)
	eq(t, "unknown", unknown.Repository, "nobody")
	if unknown.Status != nil {
		t.Fatalf("unknown has status %v", *unknown.Status)
	}

	blockers, err := q.ArchiveBlockersForRepository(ctx, "lib-old")
	ok(t, err)
	if len(blockers) != 1 || blockers[0].Repository != "svc-b" || !blockers[0].Pacts {
		t.Fatalf("blockers = %+v", blockers)
	}
	eqStrs(t, "pins", blockers[0].Pins, []string{"g:lib", "lib"})

	// A provider name another live repository serves releases the pact edge.
	ok(t, q.InsertProviderClaim(ctx, store.InsertProviderClaimParams{ID: uid(), Repository: "svc-c", ProviderName: "lib"}))
	blockers, err = q.ArchiveBlockersForRepository(ctx, "lib")
	ok(t, err)
	if len(blockers) != 1 || blockers[0].Pacts {
		t.Fatalf("blockers with claim = %+v", blockers)
	}
}

func TestArtifactDependents(t *testing.T) {
	w := seed(t)
	ctx, q := w.ctx, w.q

	all, err := q.ArtifactDependentsAll(ctx, store.ArtifactDependentsAllParams{Ecosystem: "MAVEN", Name: "g:lib"})
	ok(t, err)
	if len(all) != 1 || all[0].Name != "svc-b-image" || all[0].Repository != "svc-b" || !all[0].Direct {
		t.Fatalf("all = %+v", all)
	}
	eqp(t, "embedded", all[0].EmbeddedVersion, "1.0.0")
	eq(t, "status", all[0].SbomStatus, "INGESTED")

	newest, err := q.ArtifactDependentsNewest(ctx, store.ArtifactDependentsNewestParams{Ecosystem: "maven", Name: "g:lib"})
	ok(t, err)
	if len(newest) != 1 || newest[0].Version != "1.0" || newest[0].Ecosystem != "docker" {
		t.Fatalf("newest = %+v", newest)
	}

	tr, err := q.ArtifactTransitivesForRepository(ctx, "svc-b")
	ok(t, err)
	if len(tr) != 2 || *tr[0].Name != "g:other" || *tr[1].Name != "lodash" {
		t.Fatalf("transitives = %+v", tr)
	}
	// lodash hangs below the direct g:lib and 4.0.0 < 4.1.0 is behind.
	eq(t, "via", tr[1].Via, "g:lib")
	eq(t, "behind", tr[1].Behind, true)
	eq(t, "g:other behind", tr[0].Behind, false)
}

func TestSummaries(t *testing.T) {
	w := seed(t)
	ctx, q := w.ctx, w.q

	ok(t, q.RefreshArtifactDependentSummary(ctx))
	ok(t, q.RefreshArtifactDependentSummary(ctx))
	rows, err := q.ListArtifactsWithSummary(ctx)
	ok(t, err)
	var lib *store.ListArtifactsWithSummaryRow
	for i := range rows {
		if rows[i].Name == "g:lib" {
			lib = &rows[i]
		}
	}
	if lib == nil || len(rows) != 4 {
		t.Fatalf("summary rows = %+v", rows)
	}
	eq(t, "repository", lib.Repository, "lib")
	eq(t, "released", lib.LatestReleasedVersion, "2.0.0")
	eqp(t, "latest", lib.Latest, "2.0.0")
	// svc-b embeds g:lib 1.0.0, behind 2.0.0.
	eq(t, "dependents", lib.DependentCount, int32(1))
	eq(t, "behind", lib.BehindCount, int32(1))

	newest, err := q.RepositoryNewestArtifacts(ctx, "lib-old")
	ok(t, err)
	if len(newest) != 2 || newest[0].Name != "g:lib" || newest[0].Ecosystem != "maven" {
		t.Fatalf("newest = %+v", newest)
	}
	eqp(t, "latest", newest[0].Latest, "2.0.0")
}

package store_test

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// world is a small estate: lib (library, old spelling lib-old) is consumed by
// svc-b, which is in turn consumed by svc-c.
type world struct {
	ctx  context.Context
	pool *db.Pool
	q    *store.Queries

	libArtifact, libNew, svcImage, carrier string // artifact ids
	cDirect, cTrans, cTrans2               string // svc-b image component ids
	svcRelease, libRelease                 string
}

func seed(t *testing.T) *world {
	t.Helper()
	ctx, pool, q := open(t)
	w := &world{ctx: ctx, pool: pool, q: q}

	for _, r := range []store.UpsertRepositoryParams{
		{Name: "lib", Project: sp("p1"), CatalogID: sp("cat-lib"), Archetype: sp("LIBRARY"), Status: "OK", LastScanAt: tp(t0), DependencyBumps: true},
		{Name: "lib-old", Project: sp("p1"), CatalogID: sp("cat-lib"), Archetype: sp("LIBRARY"), Status: "ARCHIVED", DependencyBumps: true},
		{Name: "svc-b", Project: sp("p1"), CatalogID: sp("cat-b"), Archetype: sp("SERVICE"), Status: "OK", LastScanAt: tp(t0), DependencyBumps: true},
		{Name: "svc-c", Project: sp("p2"), CatalogID: sp("cat-c"), Archetype: sp("SERVICE"), Status: "OK", LastScanAt: tp(t0), DependencyBumps: true},
	} {
		ok(t, q.UpsertRepository(ctx, r))
	}

	art := func(eco, name, ver, repo string, sec *string, at time.Time) string {
		id, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: eco, Name: name, Version: ver, Repository: sp(repo), Section: sec, OccurredAt: at})
		ok(t, err)
		return id
	}
	w.libArtifact = art("maven", "g:lib", "1.0.0", "lib-old", sp("artifacts"), t0)
	w.libNew = art("maven", "g:lib", "2.0.0", "lib", sp("artifacts"), t0.Add(24*time.Hour))
	w.svcImage = art("docker", "svc-b-image", "1.0", "svc-b", nil, t0.Add(48*time.Hour))
	w.carrier = art("maven", "g:lib-golden-masters", "2.0.0", "lib", sp("contracts"), t0.Add(24*time.Hour))
	art("npm", "@x/web", "1.0.0", "svc-c", nil, t0.Add(48*time.Hour))
	for _, id := range []string{w.libNew, w.svcImage} {
		ok(t, q.MarkArtifactIngested(ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: tp(t0)}))
	}

	// svc-b's image SBOM: g:lib (direct) -> lodash -> g:other -> lodash (a cycle).
	w.cDirect, w.cTrans, w.cTrans2 = uid(), uid(), uid()
	comp := func(id, eco, name, ver string, direct bool) {
		ok(t, q.InsertArtifactComponent(ctx, store.InsertArtifactComponentParams{ID: id, ArtifactID: w.svcImage, Ecosystem: sp(eco), Name: sp(name), Version: sp(ver), Direct: direct}))
	}
	comp(w.cDirect, "maven", "g:lib", "1.0.0", true)
	comp(w.cTrans, "npm", "lodash", "4.0.0", false)
	comp(w.cTrans2, "maven", "g:other", "1.0.0", false)
	edge := func(parent *string, child string) {
		ok(t, q.InsertArtifactEdge(ctx, store.InsertArtifactEdgeParams{ID: uid(), ArtifactID: w.svcImage, ParentComponentID: parent, ChildComponentID: child}))
	}
	edge(nil, w.cDirect)
	edge(&w.cDirect, w.cTrans)
	edge(&w.cTrans, w.cTrans2)
	edge(&w.cTrans2, w.cTrans)

	pin := func(repo, mf, eco, name, ver, kind string) {
		ok(t, q.InsertPin(ctx, store.InsertPinParams{ID: uid(), Repository: repo, ManifestPath: mf, Ecosystem: eco, Name: name, Version: ver, Kind: kind, Location: "dep"}))
	}
	pin("svc-b", "pom.xml", "maven", "g:lib", "1.0.0", "INTERNAL")
	pin("svc-b", "pom.xml", "maven", "eu.wohlben.qits:svc-b-pacts-lib", "1", "INTERNAL")
	pin("svc-b", "Dockerfile", "docker", "nginx", "1.25", "EXTERNAL")
	pin("svc-b", "sub", "gitlink", "lib", "abc123", "INTERNAL")
	pin("svc-c", "sub", "gitlink", "svc-b", "def456", "INTERNAL")

	for _, l := range []store.UpsertLatestParams{
		{ID: uid(), Ecosystem: "maven", Name: "g:lib", Latest: sp("2.0.0"), CheckedAt: t0, SourceUrl: sp("http://m")},
		{ID: uid(), Ecosystem: "npm", Name: "lodash", Latest: sp("4.1.0"), CheckedAt: t0},
		{ID: uid(), Ecosystem: "gitlink", Name: "lib", Latest: sp("abc999"), CheckedAt: t0, SourceUrl: sp("sha:abc999")},
	} {
		ok(t, q.UpsertLatest(ctx, l))
	}

	ok(t, q.InsertMainPin(ctx, store.InsertMainPinParams{ID: uid(), Repository: "svc-b", Sha: "s", Ecosystem: "docker", Name: "redis", Version: "7", ManifestPath: "Dockerfile", Kind: "EXTERNAL"}))
	ok(t, q.InsertPactEdge(ctx, store.InsertPactEdgeParams{ID: uid(), ConsumerRepository: "svc-b", ProviderRepository: "lib"}))

	var err error
	w.libRelease, err = q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "lib", Version: "2.0.0", Sha: "abc123def", OccurredAt: t0.Add(24 * time.Hour), OnMain: true})
	ok(t, err)
	w.svcRelease, err = q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "svc-b", Version: "1.0", Sha: "fff", OccurredAt: t0.Add(72 * time.Hour)})
	ok(t, err)
	ok(t, q.InsertReleasePin(ctx, store.InsertReleasePinParams{ID: uid(), ReleaseID: w.svcRelease, Ecosystem: "maven", Name: "g:lib", Version: sp("2.0.0")}))
	ok(t, q.InsertReleasePin(ctx, store.InsertReleasePinParams{ID: uid(), ReleaseID: w.svcRelease, Ecosystem: "gitlink", Name: "lib", Version: sp("abc123")}))
	return w
}

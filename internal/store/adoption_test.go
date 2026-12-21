package store_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestAdoptionEvidence(t *testing.T) {
	w := seed(t)
	ctx, q := w.ctx, w.q

	arts, err := q.ListArtifactsByRepositorySpellings(ctx, []string{"lib", "lib-old"})
	ok(t, err)
	if len(arts) != 3 || arts[0].Name != "g:lib" || arts[0].Version != "2.0.0" {
		t.Fatalf("artifacts = %+v", arts)
	}
	eqp(t, "repository", arts[1].Repository, "lib-old")

	rels, err := q.ListReleasesByRepository(ctx, "svc-b")
	ok(t, err)
	if len(rels) != 1 || rels[0].ID != w.svcRelease {
		t.Fatalf("releases = %+v", rels)
	}
	has, err := q.HasReleaseVersion(ctx, store.HasReleaseVersionParams{Repository: "lib", Version: "2.0.0"})
	ok(t, err)
	eq(t, "has", has, true)
	has, _ = q.HasReleaseVersion(ctx, store.HasReleaseVersionParams{Repository: "lib", Version: "9"})
	eq(t, "has unknown", has, false)

	sbom, err := q.EarliestSbomAdoption(ctx, store.EarliestSbomAdoptionParams{Ecosystem: "maven", Name: "g:lib", Repository: "svc-b", RequiredVersion: "1.0.0"})
	ok(t, err)
	eq(t, "sbom version", sbom.Version, "1.0")
	eqTime(t, "sbom at", sbom.OccurredAt, t0.Add(48*time.Hour))

	pin, err := q.EarliestReleasePinAdoption(ctx, store.EarliestReleasePinAdoptionParams{Repository: "svc-b", Ecosystem: "maven", Name: "g:lib", RequiredVersion: "2.0.0"})
	ok(t, err)
	eq(t, "pin version", pin.Version, "1.0")
	eqTime(t, "pin at", pin.OccurredAt, t0.Add(72*time.Hour))

	gl, err := q.EarliestGitlinkAdoption(ctx, store.EarliestGitlinkAdoptionParams{ParentRepository: "lib", Repository: "svc-b", RequiredVersion: "2.0.0"})
	ok(t, err)
	eq(t, "gitlink version", gl.Version, "1.0")
	eqTime(t, "gitlink at", gl.OccurredAt, t0.Add(72*time.Hour))
}

func TestLibraryNewestAndSpellings(t *testing.T) {
	w := seed(t)
	ctx, q := w.ctx, w.q

	libs, err := q.ListLibraryNewestReleases(ctx, "")
	ok(t, err)
	if len(libs) != 1 || libs[0].Repository != "lib" {
		t.Fatalf("libraries = %+v", libs)
	}
	eq(t, "catalog", libs[0].CatalogID, "cat-lib")
	eq(t, "project", libs[0].Project, "p1")
	// The release (2.0.0, same instant as the artifact) wins ties.
	eq(t, "version", libs[0].Version, "2.0.0")
	none, err := q.ListLibraryNewestReleases(ctx, "p2")
	ok(t, err)
	eq(t, "p2 libraries", len(none), 0)

	sp1, err := q.ListRepositorySpellings(ctx, "lib")
	ok(t, err)
	eqStrs(t, "spellings", sp1, []string{"cat-lib", "lib", "lib-old"})
	sp2, err := q.ListRepositorySpellings(ctx, "unknown")
	ok(t, err)
	eqStrs(t, "unknown spellings", sp2, []string{"unknown"})
}

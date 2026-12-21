package store_test

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// TestIsUnfinalizedPublishedVersion: a version is held back from the latest
// while some repository published it and none has adopted it; one adoption
// under any repository spelling, or any of the versions asked for, frees it.
func TestIsUnfinalizedPublishedVersion(t *testing.T) {
	ctx, _, q := open(t)
	ask := func(name string, versions ...string) bool {
		t.Helper()
		held, err := q.IsUnfinalizedPublishedVersion(ctx, store.IsUnfinalizedPublishedVersionParams{
			Ecosystem: "go", Name: name, Versions: versions,
		})
		ok(t, err)
		return held
	}

	eq(t, "nothing published", ask("qits.wohlben.eu/lib", "v0.20261221.1"), false)

	// Published under its calver spelling, not adopted: held whichever spelling is asked.
	pub := store.UpsertPublishedArtifactParams{ID: uid(), Repository: "lib", Ecosystem: "go",
		Name: "qits.wohlben.eu/lib", Version: "2026.1221.1", PublishedAt: t0}
	ok(t, q.UpsertPublishedArtifact(ctx, pub))
	eq(t, "unadopted calver", ask("qits.wohlben.eu/lib", "v0.20261221.1", "2026.1221.1"), true)
	eq(t, "other spelling only", ask("qits.wohlben.eu/lib", "v0.20261221.1"), false)
	eq(t, "other module", ask("qits.wohlben.eu/other", "2026.1221.1"), false)

	// A second repository spelling that adopted it frees the version.
	other := pub
	other.ID, other.Repository = uid(), "lib-renamed"
	ok(t, q.UpsertPublishedArtifact(ctx, other))
	eq(t, "both unadopted", ask("qits.wohlben.eu/lib", "2026.1221.1"), true)
	ok(t, q.MarkPublishedArtifactAdopted(ctx, store.MarkPublishedArtifactAdoptedParams{ID: other.ID, AdoptedAt: tp(t0)}))
	eq(t, "adopted under one spelling", ask("qits.wohlben.eu/lib", "2026.1221.1"), false)
}

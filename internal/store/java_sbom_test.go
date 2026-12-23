package store_test

// Scenario parity with the retired Java SbomGraphStoreTest (qits-4301).

import (
	"fmt"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// fJDependents seeds three ingested artifacts that embed maven g:lib and one npm
// artifact that embeds an npm package of the same name.
func fJDependents(t *testing.T) *store.Queries {
	t.Helper()
	ctx, _, q := open(t)
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "svc", Status: "OK"}))
	embed := func(eco, name, ver string, at time.Time, compEco, compName, compVer string) {
		id, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: eco, Name: name, Version: ver, Repository: sp("svc"), OccurredAt: at})
		ok(t, err)
		ok(t, q.MarkArtifactIngested(ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: tp(at)}))
		ok(t, q.InsertArtifactComponent(ctx, store.InsertArtifactComponentParams{ID: uid(), ArtifactID: id, Ecosystem: sp(compEco), Name: sp(compName), Version: sp(compVer), Direct: true}))
	}
	embed("docker", "img-b", "1", t0, "maven", "g:lib", "1.0")
	embed("docker", "img-b", "2", t0.Add(time.Hour), "maven", "g:lib", "1.1")
	embed("docker", "img-a", "1", t0.Add(2*time.Hour), "maven", "g:lib", "1.0")
	embed("npm", "web", "1", t0, "npm", "g:lib", "9")
	return q
}

func fJRows[T any](rows []T, f func(T) string) string {
	out := ""
	for i, r := range rows {
		if i > 0 {
			out += " | "
		}
		out += f(r)
	}
	return out
}

func TestJavaSbomGraphStore_Dependents(t *testing.T) {
	q := fJDependents(t)
	ctx := t.Context()

	// theDefaultViewIsTheNewestReleaseOfEachDependentArtifact
	newest, err := q.ArtifactDependentsNewest(ctx, store.ArtifactDependentsNewestParams{Ecosystem: "maven", Name: "g:lib"})
	ok(t, err)
	got := fJRows(newest, func(r store.ArtifactDependentsNewestRow) string {
		return fmt.Sprintf("%s %s %s embeds %s", r.Ecosystem, r.Name, r.Version, *r.EmbeddedVersion)
	})
	eq(t, "newest", got, "docker img-a 1 embeds 1.0 | docker img-b 2 embeds 1.1")

	// allTrueIsEveryIngestedVersionRatherThanTheNewestOfEach, and
	// theFullViewIsOrderedByDependentNameThenNewestFirst
	all, err := q.ArtifactDependentsAll(ctx, store.ArtifactDependentsAllParams{Ecosystem: "maven", Name: "g:lib"})
	ok(t, err)
	got = fJRows(all, func(r store.ArtifactDependentsAllRow) string {
		return fmt.Sprintf("%s %s %s", r.Ecosystem, r.Name, r.Version)
	})
	eq(t, "all", got, "docker img-a 1 | docker img-b 2 | docker img-b 1")

	// aDependencyNothingEmbedsAnswersWithNothing
	none, err := q.ArtifactDependentsAll(ctx, store.ArtifactDependentsAllParams{Ecosystem: "maven", Name: "g:nobody"})
	ok(t, err)
	eq(t, "nothing embeds", len(none), 0)
	noneNewest, err := q.ArtifactDependentsNewest(ctx, store.ArtifactDependentsNewestParams{Ecosystem: "maven", Name: "g:nobody"})
	ok(t, err)
	eq(t, "nothing embeds (newest)", len(noneNewest), 0)

	// theJoinIsOnTheEcosystemAsWellAsTheName
	npm, err := q.ArtifactDependentsAll(ctx, store.ArtifactDependentsAllParams{Ecosystem: "npm", Name: "g:lib"})
	ok(t, err)
	got = fJRows(npm, func(r store.ArtifactDependentsAllRow) string {
		return fmt.Sprintf("%s %s %s embeds %s", r.Ecosystem, r.Name, r.Version, *r.EmbeddedVersion)
	})
	eq(t, "npm g:lib", got, "npm web 1 embeds 9")
}

// theArtifactsOfNamedReleasesAreReadBackByRepositoryAndVersionTogether, and
// theDaemonOfAReleaseIsReadBackBesideTheMavenCoordinateThatCarriesIt.
func TestJavaSbomGraphStore_ArtifactsOfNamedReleases(t *testing.T) {
	ctx, _, q := open(t)
	for _, a := range []struct{ eco, name, ver, repo string }{
		{"maven", "eu.wohlben.qits:qits-x", "2.0.0", "qits-x"},
		{"daemon", "qits-x-daemon", "2.0.0", "qits-x"},
		{"daemon", "qits-x-daemon", "1.0.0", "qits-x"},         // another release of the repository
		{"daemon", "qits-y-daemon", "2.0.0", "qits-y"},         // the same version of another repository
		{"daemon", "qits-x-old-daemon", "2.0.0", "qits-x-old"}, // the repository's old spelling
		{"docker", "qits/qits-x", "2.0.0", "qits-x"},           // another type
	} {
		_, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: a.eco, Name: a.name, Version: a.ver, Repository: sp(a.repo), OccurredAt: t0})
		ok(t, err)
	}
	read := func(eco string, spellings, versions []string) string {
		rows, err := q.ListArtifactsOfReleasesByEcosystem(ctx, store.ListArtifactsOfReleasesByEcosystemParams{Spellings: spellings, Versions: versions, Ecosystem: eco})
		ok(t, err)
		return fJRows(rows, func(r store.ListArtifactsOfReleasesByEcosystemRow) string { return r.Name + "@" + r.Version })
	}
	eq(t, "daemon of qits-x 2.0.0", read("DAEMON", []string{"qits-x", "qits-x-old"}, []string{"2.0.0"}), "qits-x-daemon@2.0.0 | qits-x-old-daemon@2.0.0")
	eq(t, "maven of qits-x 2.0.0", read("maven", []string{"qits-x"}, []string{"2.0.0"}), "eu.wohlben.qits:qits-x@2.0.0")
	eq(t, "both releases", read("daemon", []string{"qits-x"}, []string{"1.0.0", "2.0.0"}), "qits-x-daemon@1.0.0 | qits-x-daemon@2.0.0")
	eq(t, "unknown version", read("daemon", []string{"qits-x"}, []string{"3.0.0"}), "")
}

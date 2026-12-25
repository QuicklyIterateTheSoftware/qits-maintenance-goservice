package bus

// Scenario parity with the retired Java FinalizedAdoptionTest and
// AdoptionJourneyTest (qits-4301).

import (
	"context"
	"reflect"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
)

func aJRelease(ver string) eventstream.Frame {
	return eventstream.Frame{Name: "SoftwareRelease",
		Payload: `{"packageType":"npm","packageName":"@qits/ui","version":"` + ver + `","repoName":"qits-ui-jslib"}`}
}

func aJFinalize(state, repo, ver string) eventstream.Frame {
	return eventstream.Frame{Name: "ReleaseRequestStateChanged",
		Payload: `{"state":"` + state + `","repoName":"` + repo + `","version":"` + ver + `"}`}
}

func aJAdoptedAt(t *testing.T, pool *db.Pool, ver string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT adopted_at FROM mt_published_artifact WHERE repository = 'qits-ui-jslib' AND name = '@qits/ui' AND version = $1`, ver).Scan(&at); err != nil {
		t.Fatalf("published %s: %v", ver, err)
	}
	return at
}

func TestJavaFinalizedAdoption(t *testing.T) {
	t.Run("aFinalizationThenItsSoftwareReleaseAdopts", func(t *testing.T) {
		d, pool := releaseDeps(t)
		handlerOf(t, d, ConsumerReleaseFinalized)(aJFinalize("FINALIZED", "qits-ui-jslib", "2026.1220.1"))
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "" {
			t.Fatalf("latest moved before anything was published: %q", v)
		}
		handlerOf(t, d, ConsumerInternalLatest)(aJRelease("2026.1220.1"))
		if aJAdoptedAt(t, pool, "2026.1220.1") == nil {
			t.Fatal("the release that arrived after its finalization was not adopted")
		}
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "2026.1220.1" {
			t.Fatalf("latest = %q", v)
		}
	})

	t.Run("aFinalizationDeliveredTwiceIsIdempotent", func(t *testing.T) {
		d, pool := releaseDeps(t)
		handlerOf(t, d, ConsumerInternalLatest)(aJRelease("2026.1220.1"))
		fin := handlerOf(t, d, ConsumerReleaseFinalized)
		frame := aJFinalize("FINALIZED", "qits-ui-jslib", "2026.1220.1")
		fin(frame)
		first := aJAdoptedAt(t, pool, "2026.1220.1")
		fin(frame)
		second := aJAdoptedAt(t, pool, "2026.1220.1")
		if first == nil || second == nil || !first.Equal(*second) {
			t.Fatalf("adopted_at %v then %v", first, second)
		}
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_finalized_release`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("finalized rows = %d %v", n, err)
		}
		if got := publishedRows(t, pool); len(got) != 1 {
			t.Fatalf("published = %+v", got)
		}
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "2026.1220.1" {
			t.Fatalf("latest = %q", v)
		}
	})

	t.Run("aFinalizationOfAnotherRepositoryOrOfALowerVersionAdoptsNothing", func(t *testing.T) {
		d, pool := releaseDeps(t)
		handlerOf(t, d, ConsumerInternalLatest)(aJRelease("2026.1220.2"))
		fin := handlerOf(t, d, ConsumerReleaseFinalized)
		fin(aJFinalize("FINALIZED", "qits-other", "2026.1220.2"))
		fin(aJFinalize("FINALIZED", "qits-ui-jslib", "2026.1220.1"))
		if at := aJAdoptedAt(t, pool, "2026.1220.2"); at != nil {
			t.Fatalf("adopted at %v", at)
		}
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "" {
			t.Fatalf("latest = %q", v)
		}
	})

	// FinalizedAdoptionTest.aFinalizationAdoptsTheHighestWaitingVersion: of
	// the versions a repository published and nothing finalized, the
	// finalization moves the latest to the highest at or below it. The lower
	// ones are superseded by it and marked adopted too (qits-4319), so the
	// scan gate stops treating them as unfinalized.
	t.Run("aFinalizationAdoptsTheHighestWaitingVersion", func(t *testing.T) {
		d, pool := releaseDeps(t)
		rel := handlerOf(t, d, ConsumerInternalLatest)
		for _, v := range []string{"2026.1220.1", "2026.1220.3", "2026.1220.2", "2026.1220.4"} {
			rel(aJRelease(v))
		}
		handlerOf(t, d, ConsumerReleaseFinalized)(aJFinalize("FINALIZED", "qits-ui-jslib", "2026.1220.3"))
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "2026.1220.3" {
			t.Fatalf("latest = %q, want the highest waiting version at or below the finalization", v)
		}
		for _, v := range []string{"2026.1220.1", "2026.1220.2", "2026.1220.3"} {
			if aJAdoptedAt(t, pool, v) == nil {
				t.Errorf("%s is still waiting", v)
			}
		}
		if at := aJAdoptedAt(t, pool, "2026.1220.4"); at != nil {
			t.Errorf("2026.1220.4, above the finalization, was adopted at %v", at)
		}
	})

	// FinalizedAdoptionTest.anArtifactPublishedAtAnObsoleteVersionIsAdoptedWhenALaterVersionFinalizes:
	// a request made obsolete never finalizes, and its artifact is covered by
	// the next one that does.
	t.Run("anArtifactPublishedAtAnObsoleteVersionIsAdoptedWhenALaterVersionFinalizes", func(t *testing.T) {
		d, pool := releaseDeps(t)
		handlerOf(t, d, ConsumerInternalLatest)(aJRelease("2026.1220.1"))
		fin := handlerOf(t, d, ConsumerReleaseFinalized)
		fin(aJFinalize("OBSOLETE", "qits-ui-jslib", "2026.1220.1"))
		if at := aJAdoptedAt(t, pool, "2026.1220.1"); at != nil {
			t.Fatalf("an obsolete request adopted at %v", at)
		}
		fin(aJFinalize("FINALIZED", "qits-ui-jslib", "2026.1221.1"))
		if aJAdoptedAt(t, pool, "2026.1220.1") == nil {
			t.Fatal("the obsoleted version is still waiting after a later finalization")
		}
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "2026.1220.1" {
			t.Fatalf("latest = %q", v)
		}
	})

	// FinalizedAdoptionTest.aFinalizationAdoptsTheHighestWaitingVersionPerPackageAtOrBelowIt:
	// each package of the repository is judged on its own, in its own
	// ecosystem's order.
	t.Run("aFinalizationAdoptsTheHighestWaitingVersionPerPackageAtOrBelowIt", func(t *testing.T) {
		d, pool := releaseDeps(t)
		rel := handlerOf(t, d, ConsumerInternalLatest)
		rel(cJRelease("npm", "@qits/ui", "2026.1220.2", "qits-ui-jslib"))
		rel(cJRelease("npm", "@qits/ui", "2026.1220.10", "qits-ui-jslib"))
		rel(cJRelease("maven", "eu.wohlben.qits:lib", "2026.1220.9", "qits-ui-jslib"))
		rel(cJRelease("maven", "eu.wohlben.qits:lib", "2026.1220.11", "qits-ui-jslib"))
		rel(cJRelease("npm", "@qits/other", "2026.1220.3", "qits-other"))
		handlerOf(t, d, ConsumerReleaseFinalized)(aJFinalize("FINALIZED", "qits-ui-jslib", "2026.1220.10"))
		for eco, want := range map[string][2]string{
			"npm":   {"@qits/ui", "2026.1220.10"},
			"maven": {"eu.wohlben.qits:lib", "2026.1220.9"},
		} {
			if v, _ := latest(t, pool, eco, want[0]); v != want[1] {
				t.Errorf("%s %s latest = %q, want %q", eco, want[0], v, want[1])
			}
		}
		if v, _ := latest(t, pool, "npm", "@qits/other"); v != "" {
			t.Errorf("another repository's package moved to %q", v)
		}
		adopted := map[string]bool{}
		for _, r := range publishedRows(t, pool) {
			adopted[r.name+"@"+r.version] = r.adopted
		}
		for key, want := range map[string]bool{
			"@qits/ui@2026.1220.2": true, "@qits/ui@2026.1220.10": true,
			"eu.wohlben.qits:lib@2026.1220.9": true, "eu.wohlben.qits:lib@2026.1220.11": false,
			"@qits/other@2026.1220.3": false,
		} {
			if adopted[key] != want {
				t.Errorf("%s adopted = %v, want %v", key, adopted[key], want)
			}
		}
	})

	// FinalizedAdoptionTest.anArtifactPublishedAtOrBelowAnExistingFinalizationIsAdoptedOnTheSpot.
	t.Run("anArtifactPublishedAtOrBelowAnExistingFinalizationIsAdoptedOnTheSpot", func(t *testing.T) {
		d, pool := releaseDeps(t)
		handlerOf(t, d, ConsumerReleaseFinalized)(aJFinalize("FINALIZED", "qits-ui-jslib", "2026.1220.5"))
		rel := handlerOf(t, d, ConsumerInternalLatest)
		rel(aJRelease("2026.1220.5"))
		rel(aJRelease("2026.1220.4"))
		rel(aJRelease("2026.1220.6"))
		if aJAdoptedAt(t, pool, "2026.1220.5") == nil || aJAdoptedAt(t, pool, "2026.1220.4") == nil {
			t.Error("a release at or below the finalization waits")
		}
		if at := aJAdoptedAt(t, pool, "2026.1220.6"); at != nil {
			t.Errorf("a release above the finalization was adopted at %v", at)
		}
		// MaintenanceStoreTest.anAdoptionBelowTheCurrentLatestMovesNothing.
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "2026.1220.5" {
			t.Errorf("latest = %q, want 2026.1220.5", v)
		}
	})

	t.Run("aStateOtherThanFinalizedAdoptsNothing", func(t *testing.T) {
		d, pool := releaseDeps(t)
		handlerOf(t, d, ConsumerInternalLatest)(aJRelease("2026.1220.1"))
		fin := handlerOf(t, d, ConsumerReleaseFinalized)
		for _, state := range []string{"RELEASED", "REJECTED", "OBSOLETE", "WITHDRAWN", "OPEN"} {
			fin(aJFinalize(state, "qits-ui-jslib", "2026.1220.1"))
		}
		var n int
		_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_finalized_release`).Scan(&n)
		if at := aJAdoptedAt(t, pool, "2026.1220.1"); at != nil || n != 0 {
			t.Fatalf("adopted at %v, %d finalized rows", at, n)
		}
		if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "" {
			t.Fatalf("latest = %q", v)
		}
	})
}

// AdoptionJourneyTest.aRedeliveryOfEveryFrameChangesNothingAboutTheAnswer: every
// frame of a library's journey delivered a second time leaves the stored rows
// and the by-release answer as they were. The released trees are read from
// the git host by the ledger consumer (qits-4316): the frontend's carries the
// library, the service's the frontend's commit as a gitlink.
func TestJavaAdoptionJourney_ARedeliveryOfEveryFrameChangesNothingAboutTheAnswer(t *testing.T) {
	d, pool, gh := ledgerDeps(t)
	gh.trees["aaaa"] = ghTree{}
	gh.trees["f00dfeed"] = ghTree{files: map[string]string{"package.json": `{"dependencies":{"@qits/ui":"2026.1220.1"}}`}}
	gh.trees["beef"] = ghTree{
		files:    map[string]string{".gitmodules": "[submodule \"qits-x-frontend\"]\n\tpath = webui\n\turl = ../qits-x-frontend.git\n"},
		gitlinks: map[string]string{"webui": "f00dfeed"},
	}
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	exec(`INSERT INTO mt_repository (name, project, catalog_id, archetype, status, dependency_bumps) VALUES
		('qits-ui-jslib', 'qits', 'cat-1', 'LIBRARY', 'OK', true),
		('qits-x-frontend', 'qits', 'cat-2', 'FRONTEND', 'OK', true),
		('qits-x-service', 'qits', 'cat-3', 'SERVICE', 'OK', true)`)
	exec(`INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location) VALUES
		($1, 'qits-x-frontend', 'package.json', 'npm', '@qits/ui', '2026.1220.1', 'INTERNAL', 'dep'),
		($2, 'qits-x-service', 'webui', 'gitlink', 'qits-x-frontend', 'f00d', 'INTERNAL', 'submodule:webui')`, ids.New(), ids.New())

	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	libRelease := scmReleaseFrame("qits", "cat-1", "qits-ui-jslib", "2026.1220.1", "aaaa", at)
	feRelease := scmReleaseFrame("qits", "cat-2", "qits-x-frontend", "2026.1220.2", "f00dfeed", at.Add(time.Hour))
	svcRelease := scmReleaseFrame("qits", "cat-3", "qits-x-service", "2026.1220.3", "beef", at.Add(2*time.Hour))
	frames := []struct {
		consumer string
		frame    eventstream.Frame
	}{
		{ConsumerInternalLatest, eventstream.Frame{ID: ids.New().String(), Name: "SoftwareRelease", OccurredAt: at,
			Payload: `{"packageType":"npm","packageName":"@qits/ui","version":"2026.1220.1","projectId":"qits","repoName":"qits-ui-jslib"}`}},
		{ConsumerBranchTracking, libRelease},
		{ConsumerReleaseLedger, libRelease},
		{ConsumerReleaseFinalized, eventstream.Frame{ID: ids.New().String(), Name: "ReleaseRequestStateChanged", OccurredAt: at,
			Payload: `{"state":"FINALIZED","projectSlug":"qits","repoName":"qits-ui-jslib","version":"2026.1220.1"}`}},
		{ConsumerBranchTracking, feRelease},
		{ConsumerReleaseLedger, feRelease},
		{ConsumerBranchTracking, svcRelease},
		{ConsumerReleaseLedger, svcRelease},
	}
	deliver := func() {
		for _, f := range frames {
			handlerOf(t, d, f.consumer)(f.frame)
		}
	}

	type snapshot struct {
		Journey   adoption.JourneyDTO
		Rows      map[string]int
		Published []published
		Latest    string
	}
	snap := func() snapshot {
		t.Helper()
		if err := d.Graph.RefreshEdges(ctx); err != nil {
			t.Fatal(err)
		}
		j, err := adoption.Service{Q: d.Q, Graph: d.Graph}.ByRelease(ctx, "cat-1", "2026.1220.1")
		if err != nil {
			t.Fatal(err)
		}
		rows := map[string]int{}
		for _, table := range []string{"mt_artifact", "mt_release", "mt_release_pin", "mt_finalized_release", "mt_published_artifact", "mt_latest"} {
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			rows[table] = n
		}
		v, _ := latest(t, pool, "npm", "@qits/ui")
		return snapshot{Journey: j, Rows: rows, Published: publishedRows(t, pool), Latest: v}
	}

	deliver()
	once := snap()
	if len(once.Journey.Adopters) != 2 {
		t.Fatalf("journey = %+v", once.Journey)
	}
	for i, want := range []string{"2026.1220.2", "2026.1220.3"} {
		a := once.Journey.Adopters[i]
		if a.State != adoption.StateAdopted || a.AdoptedVersion == nil || *a.AdoptedVersion != want {
			t.Fatalf("adopter %d = %+v, want adopted at %s", i, a, want)
		}
		if wantAt := at.Add(time.Duration(i+1) * time.Hour); a.AdoptedAt == nil || !a.AdoptedAt.Equal(wantAt) {
			t.Fatalf("adopter %d adopted at %v, want its release's time %v", i, a.AdoptedAt, wantAt)
		}
	}
	if once.Latest != "2026.1220.1" || len(once.Published) != 1 || !once.Published[0].adopted {
		t.Fatalf("latest %q published %+v", once.Latest, once.Published)
	}

	deliver()
	if twice := snap(); !reflect.DeepEqual(once, twice) {
		t.Fatalf("redelivery changed the answer:\nonce  %+v\ntwice %+v", once, twice)
	}
}

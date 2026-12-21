package bus

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// Ports of the Java MaintenanceStoreTest scenarios on mt_latest and the
// finalization adoption gate, which the Go service writes from its listeners.

type fJMLatestRow struct {
	latest, source, err string
	checked             time.Time
}

func fJMLatest(t *testing.T, pool *db.Pool, eco, name string) fJMLatestRow {
	t.Helper()
	var r fJMLatestRow
	var l, s, e *string
	if err := pool.QueryRow(context.Background(),
		`SELECT latest, source_url, error, checked_at FROM mt_latest WHERE ecosystem = $1 AND name = $2`, eco, name).
		Scan(&l, &s, &e, &r.checked); err != nil {
		t.Fatalf("mt_latest %s %s: %v", eco, name, err)
	}
	r.latest, r.source, r.err = deref(l), deref(s), deref(e)
	return r
}

func fJMFinalized(t *testing.T, pool *db.Pool, repo string, versions ...string) {
	t.Helper()
	for _, v := range versions {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO mt_finalized_release (id, repository, version, finalized_at) VALUES ($1, $2, $3, now())`, ids.New(), repo, v); err != nil {
			t.Fatal(err)
		}
	}
}

func fJMRelease(t *testing.T, d Deps, eco, name, ver, repo string) {
	t.Helper()
	handlerOf(t, d, ConsumerInternalLatest)(eventstream.Frame{Name: "SoftwareRelease",
		Payload: `{"packageType":"` + eco + `","packageName":"` + name + `","version":"` + ver + `","repository":"` + repo + `"}`})
}

var fJMChecked = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// aFrameThatIsNotNewerLeavesTheRowExactlyAsItWas
func TestJavaMaintenanceStore_AFrameThatIsNotNewerLeavesTheRowExactlyAsItWas(t *testing.T) {
	for _, ver := range []string{"2.0.0", "1.5.0"} { // the same version, and an older one
		t.Run(ver, func(t *testing.T) {
			d, pool := releaseDeps(t)
			if err := d.Q.UpsertLatest(context.Background(), store.UpsertLatestParams{ID: ids.New().String(), Ecosystem: "maven",
				Name: "g:a", Latest: fJMStrp("2.0.0"), CheckedAt: fJMChecked, SourceUrl: fJMStrp("https://registry/g/a")}); err != nil {
				t.Fatal(err)
			}
			before := fJMLatest(t, pool, "maven", "g:a")
			fJMFinalized(t, pool, "cat-1", ver)
			fJMRelease(t, d, "maven", "g:a", ver, "cat-1")
			if got := fJMLatest(t, pool, "maven", "g:a"); got != before {
				t.Errorf("row = %+v, want it exactly as it was: %+v", got, before)
			}
			if got := publishedRows(t, pool); len(got) != 1 || !got[0].adopted {
				t.Errorf("published = %+v, want the one artifact adopted", got)
			}
		})
	}
}

// anAnnouncementAdoptsARowWhoseLookupHadFailedAndClearsItsError
func TestJavaMaintenanceStore_AnAnnouncementAdoptsARowWhoseLookupHadFailedAndClearsItsError(t *testing.T) {
	d, pool := releaseDeps(t)
	if err := d.Q.UpsertLatest(context.Background(), store.UpsertLatestParams{ID: ids.New().String(), Ecosystem: "npm",
		Name: "@qits/ui", CheckedAt: fJMChecked, Error: fJMStrp("registry answered 500")}); err != nil {
		t.Fatal(err)
	}
	fJMFinalized(t, pool, "cat-1", "2026.1220.1")
	fJMRelease(t, d, "npm", "@qits/ui", "2026.1220.1", "cat-1")
	got := fJMLatest(t, pool, "npm", "@qits/ui")
	if got.latest != "2026.1220.1" || got.err != "" || !strings.HasPrefix(got.source, "event:") || !got.checked.After(fJMChecked) {
		t.Errorf("row = %+v, want the announced version with no error", got)
	}
}

// theForwardGuardIsTheEcosystemsOwnVersionOrder
func TestJavaMaintenanceStore_TheForwardGuardIsTheEcosystemsOwnVersionOrder(t *testing.T) {
	for _, tc := range []struct {
		name, eco, stored, announced, want string
	}{
		// "1.10.0" < "1.9.0" as strings; the ecosystem order says otherwise.
		{"maven numeric segments move forward", "maven", "1.9.0", "1.10.0", "1.10.0"},
		{"maven numeric segments never move back", "maven", "1.10.0", "1.9.0", "1.10.0"},
		{"npm prerelease is below its release", "npm", "2.0.0", "2.0.0-rc.1", "2.0.0"},
		{"npm release is above its prerelease", "npm", "2.0.0-rc.1", "2.0.0", "2.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, pool := releaseDeps(t)
			name := "g:a"
			if tc.eco == "npm" {
				name = "@qits/a"
			}
			if err := d.Q.UpsertLatest(context.Background(), store.UpsertLatestParams{ID: ids.New().String(), Ecosystem: tc.eco,
				Name: name, Latest: fJMStrp(tc.stored), CheckedAt: fJMChecked}); err != nil {
				t.Fatal(err)
			}
			fJMFinalized(t, pool, "cat-1", tc.announced)
			fJMRelease(t, d, tc.eco, name, tc.announced, "cat-1")
			if got := fJMLatest(t, pool, tc.eco, name); got.latest != tc.want {
				t.Errorf("latest = %q, want %q", got.latest, tc.want)
			}
		})
	}
}

func fJMFinalize(t *testing.T, d Deps, repoID, ver string) {
	t.Helper()
	handlerOf(t, d, ConsumerReleaseFinalized)(eventstream.Frame{Name: "ReleaseRequestStateChanged",
		Payload: `{"state":"FINALIZED","repoId":"` + repoID + `","version":"` + ver + `"}`})
}

func fJMAdoptedAt(t *testing.T, pool *db.Pool, name string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT adopted_at FROM mt_published_artifact WHERE name = $1`, name).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// aFinalizationRecordedTwiceIsOneRowAndAdoptsOnce
func TestJavaMaintenanceStore_AFinalizationRecordedTwiceIsOneRowAndAdoptsOnce(t *testing.T) {
	d, pool := releaseDeps(t)
	fJMRelease(t, d, "npm", "@qits/ui", "2026.1220.1", "cat-1")
	fJMFinalize(t, d, "cat-1", "2026.1220.1")
	first := fJMAdoptedAt(t, pool, "@qits/ui")
	latestFirst := fJMLatest(t, pool, "npm", "@qits/ui")
	if first == nil {
		t.Fatal("the first finalization adopted nothing")
	}
	fJMFinalize(t, d, "cat-1", "2026.1220.1")

	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_finalized_release`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("finalized rows = %d, %v", n, err)
	}
	if again := fJMAdoptedAt(t, pool, "@qits/ui"); again == nil || !again.Equal(*first) {
		t.Errorf("adopted_at %v -> %v, want it untouched", first, again)
	}
	if got := fJMLatest(t, pool, "npm", "@qits/ui"); got != latestFirst {
		t.Errorf("latest %+v -> %+v, want it untouched", latestFirst, got)
	}
}

// aFinalizationOfAnotherRepositoryOrALowerVersionAdoptsNothing
func TestJavaMaintenanceStore_AFinalizationOfAnotherRepositoryOrALowerVersionAdoptsNothing(t *testing.T) {
	d, pool := releaseDeps(t)
	fJMRelease(t, d, "maven", "eu.wohlben.qits:lib", "2026.1220.1", "cat-1")
	fJMFinalize(t, d, "cat-2", "2026.1220.1") // another repository
	fJMFinalize(t, d, "cat-1", "2026.1219.1") // a lower version
	if at := fJMAdoptedAt(t, pool, "eu.wohlben.qits:lib"); at != nil {
		t.Errorf("adopted at %v, want nothing adopted", at)
	}
	if v, _ := latest(t, pool, "maven", "eu.wohlben.qits:lib"); v != "" {
		t.Errorf("latest moved to %q", v)
	}
}

func fJMStrp(s string) *string { return &s }

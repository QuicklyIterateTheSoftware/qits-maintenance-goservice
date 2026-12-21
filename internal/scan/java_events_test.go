package scan_test

// Scenario parity with the retired Java scan (qits-4301, group C): the
// finalized-latest gate on the registry refresh and the reconciliation of a
// scan of one repository.

import (
	"context"
	"errors"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func cJPublish(t *testing.T, pool *db.Pool, eco, name, ver string, adopted bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO mt_published_artifact (id, repository, ecosystem, name, version, published_at, adopted_at)
		VALUES ($1, 'cat-lib', $2, $3, $4, now(), CASE WHEN $5 THEN now() END)`, ids.New(), eco, name, ver, adopted); err != nil {
		t.Fatal(err)
	}
}

func cJLatest(t *testing.T, pool *db.Pool, eco, name string) string {
	t.Helper()
	var v *string
	if err := pool.QueryRow(context.Background(),
		`SELECT latest FROM mt_latest WHERE ecosystem = $1 AND name = $2`, eco, name).Scan(&v); err != nil || v == nil {
		return ""
	}
	return *v
}

// FinalizedLatestScanTest: aScanWhoseRegistryHoldsAnUnfinalizedVersionDoesNotMoveTheLatestToIt,
// onceItFinalizesTheScanAgreesWithTheAdoption. The registry holds a version as
// soon as its release publishes it; the latest only follows once the release
// request finalized, for a Go module too, whose registry spells the calver
// release as v0.YYYYMMDD.N.
func TestJavaFinalizedLatestScan(t *testing.T) {
	files := map[string]string{
		"pom.xml": pom("", `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-lib</artifactId><version>1.0.0</version></dependency>`),
		"go.mod":  "module x\nrequire qits.wohlben.eu/qits-golib v0.20261101.1\n",
	}
	const mvn, gomod = "eu.wohlben.qits:qits-lib", "qits.wohlben.eu/qits-golib"
	pool := testkit.OpenDB(t)
	cJPublish(t, pool, "maven", mvn, "1.1.0", true)
	cJPublish(t, pool, "maven", mvn, "2.0.0", false)
	cJPublish(t, pool, "go", gomod, "2026.1101.1", true)
	cJPublish(t, pool, "go", gomod, "2026.1220.1", false)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO mt_latest (id, ecosystem, name, latest, checked_at, source_url) VALUES
		($1, 'maven', $3, '1.1.0', now(), 'event:x'), ($2, 'go', $4, '2026.1101.1', now(), 'event:y')`,
		ids.New(), ids.New(), mvn, gomod); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{answers: map[string][2]string{mvn: {"2.0.0", "m"}, gomod: {"v0.20261220.1", "g"}}}
	scanIt := func() {
		svc := svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s"}, files: files}, listed("qits-x")...)
		svc.Registries = reg
		if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
			t.Fatal(err)
		}
	}

	scanIt()
	if v := cJLatest(t, pool, "maven", mvn); v != "1.1.0" {
		t.Errorf("maven latest = %q, want 1.1.0: the scan moved it to an unfinalized version", v)
	}
	if v := cJLatest(t, pool, "go", gomod); v != "2026.1101.1" {
		t.Errorf("go latest = %q, want 2026.1101.1: the scan moved it to an unfinalized version", v)
	}

	// The requests finalize: the adoption marks the rows, and the scan agrees.
	if _, err := pool.Exec(context.Background(), `UPDATE mt_published_artifact SET adopted_at = now()`); err != nil {
		t.Fatal(err)
	}
	scanIt()
	if v := cJLatest(t, pool, "maven", mvn); v != "2.0.0" {
		t.Errorf("maven latest after the finalize = %q, want 2.0.0", v)
	}
	if v := cJLatest(t, pool, "go", gomod); v != "v0.20261220.1" {
		t.Errorf("go latest after the finalize = %q, want v0.20261220.1", v)
	}
}

// An EXTERNAL coordinate is never held: no release of ours publishes it.
func TestJavaFinalizedLatestScan_AnExternalLatestIsNeverHeld(t *testing.T) {
	pool := testkit.OpenDB(t)
	cJPublish(t, pool, "go", "github.com/google/uuid", "v1.7.0", false)
	svc := svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s"},
		files: map[string]string{"go.mod": "module x\nrequire github.com/google/uuid v1.6.0\n"}}, listed("qits-x")...)
	svc.Registries = &fakeRegistry{answers: map[string][2]string{"github.com/google/uuid": {"v1.7.0", "p"}}}
	if _, err := svc.Request(context.Background(), "EXTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	if v := cJLatest(t, pool, "go", "github.com/google/uuid"); v != "v1.7.0" {
		t.Errorf("external latest = %q, want v1.7.0", v)
	}
}

// ScanReconciliationTest.aScanOfOneRepositoryOverAFailedOrEmptyCatalogRetiresNothing.
func TestJavaScanReconciliation_AScanOfOneRepositoryOverAFailedOrEmptyCatalogRetiresNothing(t *testing.T) {
	for name, cat := range map[string]catalog{
		"failed": {err: errors.New("githost catalog answered 503")},
		"empty":  {entries: []scan.CatalogEntry{}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			seed(t, pool, []seeded{{"qits-a", "qits", "SERVICE", "OK"}, {"qits-b", "qits", "SERVICE", "OK"}})
			runScan(t, pool, cat, "qits-a")
			for _, n := range []string{"qits-a", "qits-b"} {
				if got := read(t, pool, n); got != (state{"OK", "before", 1, 1}) {
					t.Errorf("%s: %+v, want the row untouched", n, got)
				}
			}
		})
	}
}

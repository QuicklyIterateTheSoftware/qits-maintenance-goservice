package bus

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// lifecycleDeps opens a database and seeds each repository as OK, with one
// pin, one gitlink pin and one group. Scan has no Submit, so a requested scan is only a row.
func lifecycleDeps(t *testing.T, repos map[string]string) (Deps, *db.Pool) {
	t.Helper()
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	q := store.New(pool)
	for name, catalogID := range repos {
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_repository (name, catalog_id, archetype, status, dependency_bumps)
			VALUES ($1, $2, 'SERVICE', 'OK', true)`, name, catalogID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			VALUES ($1, $2, 'pom.xml', 'maven', 'eu.wohlben:lib', '1.0.0', 'INTERNAL', 'dep')`, ids.New(), name); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_gitlink_pin (id, repository, gitlink_path, submodule, sha, ecosystem, name, version, manifest_path)
			VALUES ($1, $2, 'components/lib', 'lib', 'c0ffee', 'maven', 'eu.wohlben:lib', '1.0.0', 'pom.xml')`, ids.New(), name); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_group (id, repository, name, ordinal, patterns, source)
			VALUES ($1, $2, 'dependencies', 0, '[]', 'DEFAULT')`, ids.New(), name); err != nil {
			t.Fatal(err)
		}
	}
	return Deps{Q: q, Graph: graph.Service{Q: q}, Scan: scan.Service{Q: q, Graph: graph.Service{Q: q}}, Later: atOnce}, pool
}

// atOnce is a Deps.Later without the wait.
func atOnce(fn func(context.Context)) { fn(context.Background()) }

func lifecycle(t *testing.T, d Deps, name, payload string) {
	t.Helper()
	if err := handleRepositoryLifecycle(context.Background(), d, eventstream.Frame{ID: ids.New().String(), Name: name, Payload: payload}); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func assertRetired(t *testing.T, pool *db.Pool, name, status string) {
	t.Helper()
	ctx := context.Background()
	var got string
	if err := pool.QueryRow(ctx, `SELECT status FROM mt_repository WHERE name = $1`, name).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != status {
		t.Errorf("%s: status %s, want %s", name, got, status)
	}
	var pins, gitlinkPins, groups int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mt_pin WHERE repository = $1`, name).Scan(&pins)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mt_gitlink_pin WHERE repository = $1`, name).Scan(&gitlinkPins)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mt_group WHERE repository = $1`, name).Scan(&groups)
	want := 0
	if status == "OK" {
		want = 1
	}
	if pins != want || gitlinkPins != want || groups != want {
		t.Errorf("%s: %d pins, %d gitlink pins and %d groups, want %d of each", name, pins, gitlinkPins, groups, want)
	}
}

func scansRequested(t *testing.T, pool *db.Pool, name string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_scan WHERE repository = $1`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRepositoryArchivedReadsGithostPayload(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-system-service": "cat-1", "qits-other": "cat-2"})

	lifecycle(t, d, "RepositoryArchived", `{"projectId":"qits","repositoryId":"cat-1",
		"oldName":"qits-system-service","newName":"archived_qits-system-service","archivedAt":"2026-12-17T10:00:00Z"}`)

	assertRetired(t, pool, "qits-system-service", "ARCHIVED")
	assertRetired(t, pool, "qits-other", "OK")
	if n := scansRequested(t, pool, "archived_qits-system-service"); n != 1 {
		t.Errorf("scans of the new name: %d, want 1", n)
	}
}

func TestRepositoryDeletedReadsName(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-maintenance-service": "cat-1", "qits-other": "cat-2"})

	lifecycle(t, d, "RepositoryDeleted", `{"projectId":"qits","repositoryId":"cat-1",
		"name":"qits-maintenance-service","deletedAt":"2026-12-17T10:00:00Z"}`)

	assertRetired(t, pool, "qits-maintenance-service", "ABSENT")
	assertRetired(t, pool, "qits-other", "OK")
}

func TestRepositoryDeletedWithoutNameResolvesTheCatalogID(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-maintenance-service": "cat-1", "qits-other": "cat-2"})

	lifecycle(t, d, "RepositoryDeleted", `{"projectId":"qits","repositoryId":"cat-1","deletedAt":"2026-12-17T10:00:00Z"}`)

	assertRetired(t, pool, "qits-maintenance-service", "ABSENT")
	assertRetired(t, pool, "qits-other", "OK")
}

func TestRepositoryDeletedWithUnknownIDChangesNothing(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-other": "cat-2"})

	lifecycle(t, d, "RepositoryDeleted", `{"projectId":"qits","repositoryId":"cat-unknown"}`)
	lifecycle(t, d, "RepositoryDeleted", `{"projectId":"qits"}`)
	lifecycle(t, d, "RepositoryDeleted", `not json`)

	assertRetired(t, pool, "qits-other", "OK")
}

func TestRepositoryRenamedRetiresTheOldName(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-old": "cat-1"})

	lifecycle(t, d, "RepositoryRenamed", `{"projectId":"qits","repositoryId":"cat-1","oldName":"qits-old","newName":"qits-new"}`)

	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM mt_repository WHERE name = 'qits-old'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "ABSENT" {
		t.Errorf("qits-old: status %s, want ABSENT", status)
	}
	if n := scansRequested(t, pool, "qits-new"); n != 1 {
		t.Errorf("scans of the new name: %d, want 1", n)
	}
}

func finalized(t *testing.T, d Deps, payload string) {
	t.Helper()
	if err := handleReleaseFinalized(context.Background(), d, eventstream.Frame{ID: ids.New().String(), Name: "ReleaseRequestStateChanged", Payload: payload}); err != nil {
		t.Fatalf("ReleaseRequestStateChanged: %v", err)
	}
}

// A finalize merges the release into main, so the repository is rescanned on
// the event itself (qits-4067).
func TestFinalizedRequestsAScanOfTheRepository(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-workspace-oci": "cat-1"})

	finalized(t, d, `{"state":"FINALIZED","previousState":"RELEASED","repoId":"cat-1","repoName":"qits-workspace-oci","version":"2026.1217.220802"}`)

	if n := scansRequested(t, pool, "qits-workspace-oci"); n != 1 {
		t.Errorf("scans after FINALIZED: %d, want 1", n)
	}
}

func TestOtherStatesRequestNoScan(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-workspace-oci": "cat-1"})

	finalized(t, d, `{"state":"RELEASED","repoId":"cat-1","repoName":"qits-workspace-oci","version":"2026.1217.220802"}`)
	finalized(t, d, `{"state":"REJECTED","repoId":"cat-1","repoName":"qits-workspace-oci"}`)
	finalized(t, d, `not json`)

	if n := scansRequested(t, pool, "qits-workspace-oci"); n != 0 {
		t.Errorf("scans after other states: %d, want 0", n)
	}
}

func TestDeploymentActiveHandsTheApplicationAndFinishToTheTrigger(t *testing.T) {
	type deploy struct {
		app string
		at  time.Time
	}
	var got []deploy
	d := Deps{OnDeploy: func(app string, at time.Time) { got = append(got, deploy{app, at}) }}
	occurred := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	handleDeploymentActive(d, eventstream.Frame{Name: "DeploymentActive", OccurredAt: occurred,
		Payload: `{"applicationName":"qits-artifacts-goservice","version":"2026.1220.1","finishedAt":"2026-12-20T17:59:30.5Z"}`})
	handleDeploymentActive(d, eventstream.Frame{Name: "DeploymentActive", OccurredAt: occurred,
		Payload: `{"applicationName":" qits-containers ","version":"2026.1220.2"}`})
	handleDeploymentActive(d, eventstream.Frame{Name: "DeploymentActive", OccurredAt: occurred, Payload: `{"version":"1"}`})
	handleDeploymentActive(d, eventstream.Frame{Name: "DeploymentActive", OccurredAt: occurred, Payload: `not json`})
	want := []deploy{
		{"qits-artifacts-goservice", time.Date(2026, 12, 20, 17, 59, 30, 500_000_000, time.UTC)},
		{"qits-containers", occurred},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	handleDeploymentActive(Deps{}, eventstream.Frame{Payload: `{"applicationName":"x"}`}) // no trigger wired: nothing
}

func TestListenersDeclareTheMemoryLimitConsumer(t *testing.T) {
	for _, l := range Listeners(Deps{}) {
		if l.ConsumerID == ConsumerMemoryLimit {
			if len(l.Names) != 1 || l.Names[0] != "DeploymentActive" {
				t.Fatalf("names = %v", l.Names)
			}
			return
		}
	}
	t.Fatal("no memory-limit listener")
}

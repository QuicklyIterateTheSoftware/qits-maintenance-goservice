package bus

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

func holder(t *testing.T) *tlscert.Holder {
	t.Helper()
	h, err := tlscert.New(tlscert.Options{
		URL:               "https://certificates.qits.example.test/certificates/api/public-certificate",
		Tokens:            staticToken("t"),
		ServedHosts:       []string{"maintenance.qits.example.test"},
		StartWithoutFiles: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestListenersDeclareEveryConsumerWithTheJavaIDs(t *testing.T) {
	want := map[string]string{
		ConsumerInternalLatest:      "SoftwareRelease",
		ConsumerBranchTracking:      "SCMBranchCreated,SCMBranchDeleted,SCMPush,SCMRelease",
		ConsumerReleaseFinalized:    "ReleaseRequestStateChanged",
		ConsumerReleaseReleased:     "ReleaseRequestStateChanged",
		ConsumerRepositoryLifecycle: "RepositoryArchived,RepositoryDeleted,RepositoryRenamed,RepositoryUnarchived",
		ConsumerMemoryLimit:         "DeploymentActive",
		ConsumerCertificates:        "CertificateExpiring,CertificateIssued",
	}
	got := map[string]string{}
	for _, l := range Listeners(Deps{Certificate: holder(t)}) {
		names := append([]string(nil), l.Names...)
		sort.Strings(names)
		got[l.ConsumerID] = strings.Join(names, ",")
		if l.Handle == nil {
			t.Errorf("%s has no handler", l.ConsumerID)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("consumers = %v", got)
	}
	for id, names := range want {
		if got[id] != names {
			t.Errorf("%s names = %q, want %q (the pacts' listEvents names)", id, got[id], names)
		}
	}
	// Without a certificate holder there is no certificates consumer.
	for _, l := range Listeners(Deps{}) {
		if l.ConsumerID == ConsumerCertificates {
			t.Fatal("certificates consumer without a holder")
		}
	}
}

// Every handler settles a malformed payload (nil) without touching its
// dependencies — except the certificate listener, which hands the holder's
// decode error back so the frame is retried.
func TestListenersSettleMalformedPayloads(t *testing.T) {
	var deployed int
	d := Deps{Certificate: holder(t), OnDeploy: func(string, time.Time) { deployed++ }}
	for _, l := range Listeners(d) {
		for _, name := range l.Names {
			err := l.Handle(context.Background(), nil, eventstream.Frame{ID: ids.New().String(), Name: name, Payload: `not json`})
			if l.ConsumerID == ConsumerCertificates {
				if err == nil || !strings.Contains(err.Error(), "does not decode") {
					t.Errorf("%s %s: err = %v, want a decode error", l.ConsumerID, name, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s %s: %v", l.ConsumerID, name, err)
			}
		}
	}
	if deployed != 0 {
		t.Errorf("a malformed DeploymentActive reached the trigger %d times", deployed)
	}
	// A well-formed certificate event for another kind is settled.
	for _, l := range Listeners(d) {
		if l.ConsumerID == ConsumerCertificates {
			if err := l.Handle(context.Background(), nil, eventstream.Frame{Name: tlscert.EventIssued, Payload: `{"kind":"internal"}`}); err != nil {
				t.Errorf("internal certificate: %v", err)
			}
		}
	}
}

func handlerOf(t *testing.T, d Deps, consumer string) func(eventstream.Frame) {
	t.Helper()
	for _, l := range Listeners(d) {
		if l.ConsumerID == consumer {
			return func(f eventstream.Frame) {
				t.Helper()
				if f.ID == "" {
					f.ID = ids.New().String()
				}
				if err := l.Handle(context.Background(), nil, f); err != nil {
					t.Fatalf("%s %s: %v", consumer, f.Name, err)
				}
			}
		}
	}
	t.Fatalf("no %s listener", consumer)
	return nil
}

func generation(t *testing.T, pool *db.Pool) int64 {
	t.Helper()
	var g int64
	if err := pool.QueryRow(context.Background(), `SELECT generation FROM mt_adoption_generation WHERE id = 1`).Scan(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

func latest(t *testing.T, pool *db.Pool, eco, name string) (string, string) {
	t.Helper()
	var v, src *string
	err := pool.QueryRow(context.Background(), `SELECT latest, source_url FROM mt_latest WHERE ecosystem = $1 AND name = $2`, eco, name).Scan(&v, &src)
	if err != nil {
		return "", ""
	}
	return deref(v), deref(src)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type published struct {
	repository, ecosystem, name, version string
	adopted                              bool
}

func publishedRows(t *testing.T, pool *db.Pool) []published {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT repository, ecosystem, name, version, adopted_at IS NOT NULL
		FROM mt_published_artifact ORDER BY ecosystem, name, version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []published
	for rows.Next() {
		var p published
		if err := rows.Scan(&p.repository, &p.ecosystem, &p.name, &p.version, &p.adopted); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func releaseDeps(t *testing.T) (Deps, *db.Pool) {
	t.Helper()
	d, pool := lifecycleDeps(t, nil)
	d.Sbom = sbom.Service{Q: d.Q, Graph: d.Graph}
	d.GoModulePrefix = "qits.wohlben.eu"
	return d, pool
}

func TestSoftwareReleaseRecordsTheArtifactUnderItsCanonicalRepository(t *testing.T) {
	d, pool := releaseDeps(t)
	ctx := context.Background()
	// The repository was renamed: the old spelling is ABSENT, the new one OK, same catalog id.
	// The slug the release names resolves through the canonical row to its project UUID.
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_repository (name, project, catalog_id, archetype, status) VALUES
		('qits-old', 'qits', 'cat-1', 'LIBRARY', 'ABSENT'),
		('qits-new', '0f9d4a1c-1111-4c3e-9a55-0000000000aa', 'cat-1', 'LIBRARY', 'OK')`); err != nil {
		t.Fatal(err)
	}
	occurred := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	handle := handlerOf(t, d, ConsumerInternalLatest)
	before := generation(t, pool)

	handle(eventstream.Frame{Name: "SoftwareRelease", OccurredAt: occurred, Payload: `{"packageType":" GO ","packageName":"qits-x-golib",
		"version":"2026.1220.1","repository":"qits-old","projectId":"qits","section":"main","runId":"00000000-0000-4000-8000-000000000009"}`})

	var eco, name, ver, repo, project, section, status string
	var at time.Time
	if err := pool.QueryRow(ctx, `SELECT ecosystem, name, version, repository, project_id, section, sbom_status, occurred_at FROM mt_artifact`).
		Scan(&eco, &name, &ver, &repo, &project, &section, &status, &at); err != nil {
		t.Fatal(err)
	}
	if eco != "go" || name != "qits.wohlben.eu/qits-x-golib" || ver != "2026.1220.1" || repo != "qits-new" ||
		project != "0f9d4a1c-1111-4c3e-9a55-0000000000aa" || section != "main" || !at.Equal(occurred) {
		t.Errorf("artifact = %s %s %s repo=%s project=%s section=%s at=%v", eco, name, ver, repo, project, section, at)
	}
	// Published under the spelling the event carried; no finalize yet, so not adopted.
	got := publishedRows(t, pool)
	if len(got) != 1 || got[0] != (published{"qits-old", "go", "qits.wohlben.eu/qits-x-golib", "2026.1220.1", false}) {
		t.Errorf("published = %+v", got)
	}
	if v, _ := latest(t, pool, "go", "qits.wohlben.eu/qits-x-golib"); v != "" {
		t.Errorf("latest moved before the release finalized: %q", v)
	}
	if g := generation(t, pool); g != before+1 {
		t.Errorf("generation = %d, want %d", g, before+1)
	}
}

func TestSoftwareReleaseOfAFinalizedReleaseIsAdoptedAndAdvancesLatestForwardOnly(t *testing.T) {
	d, pool := releaseDeps(t)
	ctx := context.Background()
	for _, v := range []string{"2026.1220.1", "2026.1101.1"} {
		if _, err := pool.Exec(ctx, `INSERT INTO mt_finalized_release (id, repository, version, finalized_at) VALUES ($1, 'cat-9', $2, now())`, ids.New(), v); err != nil {
			t.Fatal(err)
		}
	}
	handle := handlerOf(t, d, ConsumerInternalLatest)
	release := func(ver string) {
		handle(eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"maven","packageName":"eu.wohlben.qits:lib","version":"` + ver + `","repository":"cat-9"}`})
	}

	release("2026.1220.1")
	v, src := latest(t, pool, "maven", "eu.wohlben.qits:lib")
	if v != "2026.1220.1" || !strings.HasPrefix(src, "event:") {
		t.Fatalf("latest = %q from %q", v, src)
	}
	// An older finalized release never moves latest back.
	release("2026.1101.1")
	if v, _ := latest(t, pool, "maven", "eu.wohlben.qits:lib"); v != "2026.1220.1" {
		t.Fatalf("latest moved back to %q", v)
	}
	got := publishedRows(t, pool)
	if len(got) != 2 || !got[0].adopted || !got[1].adopted {
		t.Fatalf("published = %+v", got)
	}
}

func TestSoftwareReleaseThatRecordsNoPublishedArtifact(t *testing.T) {
	d, pool := releaseDeps(t)
	handle := handlerOf(t, d, ConsumerInternalLatest)
	before := generation(t, pool)
	for _, payload := range []string{
		`{"packageType":"gitlink","packageName":"x","version":"1","repository":"r"}`, // gitlinks are never published
		`{"packageType":"daemon","packageName":"d","version":"1","repository":"r"}`,  // not a known ecosystem: sbom only
		`{"packageType":"npm","packageName":"@qits/ui","version":"1"}`,               // no repository
		`{"packageType":"maven","packageName":"","version":"1","repository":"r"}`,    // incomplete: ignored entirely
		`{"packageType":"maven","packageName":"g:a","version":" ","repository":"r"}`, // incomplete: ignored entirely
	} {
		handle(eventstream.Frame{Name: "SoftwareRelease", Payload: payload})
	}
	if got := publishedRows(t, pool); len(got) != 0 {
		t.Errorf("published = %+v", got)
	}
	var artifacts []string
	rows, _ := pool.Query(context.Background(), `SELECT ecosystem || ' ' || name || ' ' || COALESCE(repository, '-') FROM mt_artifact ORDER BY 1`)
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		artifacts = append(artifacts, s)
	}
	rows.Close()
	// gitlink is not sbom-addressable; daemon and npm are.
	if strings.Join(artifacts, "|") != "daemon d r|npm @qits/ui -" {
		t.Errorf("artifacts = %v", artifacts)
	}
	if g := generation(t, pool); g != before+3 {
		t.Errorf("generation = %d, want %d (one per complete release)", g, before+3)
	}
}

func TestFinalizedRecordsTheReleaseAndAdoptsItsPublishedArtifacts(t *testing.T) {
	d, pool := releaseDeps(t)
	ctx := context.Background()
	release := handlerOf(t, d, ConsumerInternalLatest)
	release(eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"npm","packageName":"@qits/ui","version":"2026.1220.1","repository":"cat-1"}`})
	release(eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"docker","packageName":"qits/img","version":"2026.1220.1","repository":"cat-1"}`})
	release(eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"docker","packageName":"qits/img","version":"2026.1219.1","repository":"cat-1"}`})

	handlerOf(t, d, ConsumerReleaseFinalized)(eventstream.Frame{Name: "ReleaseRequestStateChanged",
		Payload: `{"state":"finalized","repoId":" cat-1 ","repoName":"qits-ui-frontend","version":" 2026.1220.1 "}`})

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM mt_finalized_release WHERE repository = 'cat-1' AND version = '2026.1220.1'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("finalized rows = %d, %v", n, err)
	}
	// The lower waiting version is covered by the finalization too (qits-4319).
	want := []published{
		{"cat-1", "docker", "qits/img", "2026.1219.1", true},
		{"cat-1", "docker", "qits/img", "2026.1220.1", true},
		{"cat-1", "npm", "@qits/ui", "2026.1220.1", true},
	}
	got := publishedRows(t, pool)
	if len(got) != len(want) {
		t.Fatalf("published = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("published[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	for _, q := range [][2]string{{"docker", "qits/img"}, {"npm", "@qits/ui"}} {
		if v, _ := latest(t, pool, q[0], q[1]); v != "2026.1220.1" {
			t.Errorf("latest %v = %q", q, v)
		}
	}
	if n := scansRequested(t, pool, "qits-ui-frontend"); n != 1 {
		t.Errorf("scans = %d, want 1", n)
	}
}

func TestFinalizedWithoutRepositoryOrVersionOnlyRescans(t *testing.T) {
	d, pool := releaseDeps(t)
	h := handlerOf(t, d, ConsumerReleaseFinalized)
	before := generation(t, pool)
	h(eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: `{"state":"FINALIZED","repoName":"qits-a","version":"1"}`})
	h(eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: `{"state":"FINALIZED","repoId":"cat-1"}`})
	h(eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: `{"state":"FINALIZED"}`})
	var n int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_finalized_release`).Scan(&n)
	if n != 0 || generation(t, pool) != before || scansRequested(t, pool, "qits-a") != 1 {
		t.Errorf("finalized rows %d, generation %d (was %d), scans %d", n, generation(t, pool), before, scansRequested(t, pool, "qits-a"))
	}
}

func TestReleaseReleasedListenerOnlyKeepsItsWatermark(t *testing.T) {
	d, pool := releaseDeps(t)
	before := generation(t, pool)
	handlerOf(t, d, ConsumerReleaseReleased)(eventstream.Frame{Name: "ReleaseRequestStateChanged",
		Payload: `{"state":"FINALIZED","repoId":"cat-1","repoName":"qits-a","version":"1"}`})
	if generation(t, pool) != before || scansRequested(t, pool, "qits-a") != 0 {
		t.Error("the retired released listener wrote something")
	}
}

func TestScmEvents(t *testing.T) {
	d, pool := releaseDeps(t)
	ctx := context.Background()
	h := handlerOf(t, d, ConsumerBranchTracking)
	occurred := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	before := generation(t, pool)

	h(eventstream.Frame{Name: "SCMRelease", OccurredAt: occurred, Payload: `{"repositoryName":" qits-a ","version":"2026.1219.1","sha":"abc"}`})
	h(eventstream.Frame{Name: "SCMRelease", Payload: `{"repositoryName":"qits-b","version":"2026.1219.2","sha":"def"}`}) // no occurredAt: now
	h(eventstream.Frame{Name: "SCMRelease", Payload: `{"repositoryName":"qits-c","version":"2026.1219.3"}`})             // no sha: scan only
	h(eventstream.Frame{Name: "SCMPush", Payload: `{"repositoryName":"qits-d","branch":"main"}`})
	h(eventstream.Frame{Name: "SCMPush", Payload: `{"repositoryName":"qits-e","branch":"feature"}`})
	h(eventstream.Frame{Name: "SCMBranchCreated", Payload: `{"repositoryName":"qits-f","branch":"main"}`})
	h(eventstream.Frame{Name: "SCMPush", Payload: `{"branch":"main"}`})

	type rel struct {
		repo, ver, sha string
		at             time.Time
		onMain         bool
	}
	rows, err := pool.Query(ctx, `SELECT repository, version, sha, occurred_at, on_main FROM mt_release ORDER BY repository`)
	if err != nil {
		t.Fatal(err)
	}
	var got []rel
	for rows.Next() {
		var r rel
		_ = rows.Scan(&r.repo, &r.ver, &r.sha, &r.at, &r.onMain)
		got = append(got, r)
	}
	rows.Close()
	if len(got) != 2 || got[0].repo != "qits-a" || got[0].ver != "2026.1219.1" || got[0].sha != "abc" || !got[0].at.Equal(occurred) || got[0].onMain ||
		got[1].repo != "qits-b" || time.Since(got[1].at) > time.Minute {
		t.Fatalf("releases = %+v", got)
	}
	if g := generation(t, pool); g != before+2 {
		t.Errorf("generation = %d, want %d", g, before+2)
	}
	for repo, want := range map[string]int{"qits-a": 1, "qits-b": 1, "qits-c": 1, "qits-d": 1, "qits-e": 0, "qits-f": 0} {
		if n := scansRequested(t, pool, repo); n != want {
			t.Errorf("scans of %s = %d, want %d", repo, n, want)
		}
	}
}

func TestRepositoryArchivedAndRenamedWithoutNames(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-a": "cat-1"})
	h := handlerOf(t, d, ConsumerRepositoryLifecycle)
	h(eventstream.Frame{Name: "RepositoryArchived", Payload: `{"repositoryId":"cat-1"}`})
	h(eventstream.Frame{Name: "RepositoryRenamed", Payload: `{"repositoryId":"cat-1"}`})
	assertRetired(t, pool, "qits-a", "OK")
	var n int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_scan`).Scan(&n)
	if n != 0 {
		t.Errorf("scans = %d, want 0", n)
	}
}

func TestOptStr(t *testing.T) {
	if optStr("  ") != nil {
		t.Error("blank is not nil")
	}
	if p := optStr(" x "); p == nil || *p != "x" {
		t.Errorf("optStr = %v", p)
	}
}

// The store is generated; make sure the generation table read above is the
// one BumpAdoptionGeneration moves.
func TestGenerationHelperReadsTheStoreCounter(t *testing.T) {
	_, pool := lifecycleDeps(t, nil)
	g, err := store.New(pool).BumpAdoptionGeneration(context.Background())
	if err != nil || g != generation(t, pool) {
		t.Fatalf("store says %d (%v), helper says %d", g, err, generation(t, pool))
	}
}

// With neither a finish time nor an occurrence time, the deploy is "now".
func TestDeploymentActiveWithoutAnyTimeIsNow(t *testing.T) {
	var at time.Time
	handleDeploymentActive(Deps{OnDeploy: func(_ string, t time.Time) { at = t }},
		eventstream.Frame{Name: "DeploymentActive", Payload: `{"applicationName":"qits-a","finishedAt":"soon"}`})
	if at.IsZero() || time.Since(at) > time.Minute || at.Location() != time.UTC {
		t.Fatalf("at = %v", at)
	}
}

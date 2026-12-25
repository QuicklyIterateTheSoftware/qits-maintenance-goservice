package bus

import (
	"context"
	"encoding/json"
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
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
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
		ConsumerBranchTracking:      "SCMPublishCommit,SCMRelease",
		ConsumerReleaseFinalized:    "ReleaseRequestStateChanged",
		ConsumerReleaseReleased:     "ReleaseRequestStateChanged",
		ConsumerRepositoryLifecycle: "RepositoryArchived,RepositoryDeleted,RepositoryRenamed,RepositoryUnarchived",
		ConsumerMemoryLimit:         "DeploymentActive",
		ConsumerCertificates:        "CertificateExpiring,CertificateIssued",
		ConsumerReleaseLedger:       "SCMRelease",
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
	release(eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"npm","packageName":"@qits/ui","version":"2026.1220.1","repoName":"qits-ui-frontend"}`})
	release(eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"docker","packageName":"qits/img","version":"2026.1220.1","repoName":"qits-ui-frontend"}`})
	release(eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"docker","packageName":"qits/img","version":"2026.1219.1","repoName":"qits-ui-frontend"}`})

	handlerOf(t, d, ConsumerReleaseFinalized)(eventstream.Frame{Name: "ReleaseRequestStateChanged",
		Payload: `{"state":"finalized","repoName":" qits-ui-frontend ","version":" 2026.1220.1 "}`})

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM mt_finalized_release WHERE repository = 'qits-ui-frontend' AND version = '2026.1220.1'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("finalized rows = %d, %v", n, err)
	}
	// The lower waiting version is covered by the finalization too (qits-4319).
	want := []published{
		{"qits-ui-frontend", "docker", "qits/img", "2026.1219.1", true},
		{"qits-ui-frontend", "docker", "qits/img", "2026.1220.1", true},
		{"qits-ui-frontend", "npm", "@qits/ui", "2026.1220.1", true},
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
	h(eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: `{"state":"FINALIZED","repoName":"qits-a"}`})
	h(eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: `{"state":"FINALIZED","version":"1"}`})
	h(eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: `{"state":"FINALIZED"}`})
	var n int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_finalized_release`).Scan(&n)
	if n != 0 || generation(t, pool) != before || scansRequested(t, pool, "qits-a") != 1 {
		t.Errorf("finalized rows %d, generation %d (was %d), scans %d", n, generation(t, pool), before, scansRequested(t, pool, "qits-a"))
	}
}

// qits-release names a repository by its project's slug and its name, without a
// technical id (qits-4928). The rows keep the key they always had, the
// inventory's catalog id, so they are found across versions of this service.
func TestAReleaseIsAdoptedByProjectAndName(t *testing.T) {
	software := func(names, ver string) eventstream.Frame {
		return eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"npm","packageName":"@qits/ui","version":"` + ver + `",` + names + `}`}
	}
	finalized := func(names, ver string) eventstream.Frame {
		return eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: `{"state":"FINALIZED","version":"` + ver + `",` + names + `}`}
	}
	const byName, byID = `"projectId":"qits","repoName":"qits-ui"`, `"projectId":"qits","repository":"cat-1"`
	const finByName, finByID = `"projectSlug":"qits","repoName":"qits-ui"`, `"projectId":"0f9d4a1c-1111-4c3e-9a55-0000000000aa","repoId":"cat-1"`
	const inventory = `INSERT INTO mt_repository (name, project, catalog_id, archetype, status) VALUES ('qits-ui', '0f9d4a1c-1111-4c3e-9a55-0000000000aa', 'cat-1', 'LIBRARY', 'OK')`
	const scanned = `UPDATE mt_repository SET catalog_id = 'cat-1'`
	for _, tc := range []struct {
		name, setup, between string
		first, second        eventstream.Frame
		key, artifact        string
		adopted              bool
	}{
		{"both by name", inventory, "", software(byName, "1.0.0"), finalized(finByName, "1.0.0"), "cat-1", "qits-ui", true},
		{"finalized first", inventory, "", finalized(finByName, "1.0.0"), software(byName, "1.0.0"), "cat-1", "qits-ui", true},
		{"published before the names", inventory, "", software(byID, "1.0.0"), finalized(finByName, "1.0.0"), "cat-1", "qits-ui", true},
		{"finalized before the names", inventory, "", finalized(finByID, "1.0.0"), software(byName, "1.0.0"), "cat-1", "qits-ui", true},
		{"not scanned yet", "", "", software(byName, "1.0.0"), finalized(finByName, "1.0.0"), "qits/qits-ui", "qits-ui", true},
		{"scanned in between", "", inventory, software(byName, "1.0.0"), finalized(finByName, "1.0.0"), "qits/qits-ui", "qits-ui", true},
		{"not scanned, published by the version before", "", "", software(byID, "1.0.0"), finalized(finByName+`,"repoId":"cat-1"`, "1.0.0"), "cat-1", "cat-1", true},
		{"no catalog id yet", strings.Replace(inventory, "'cat-1'", "NULL", 1), scanned, software(byName, "1.0.0"), finalized(finByName, "1.0.0"), "qits/qits-ui", "qits-ui", true},
		{"renamed and scanned in between", inventory,
			`INSERT INTO mt_repository (name, project, catalog_id, archetype, status) VALUES ('qits-new', '0f9d4a1c-1111-4c3e-9a55-0000000000aa', 'cat-1', 'LIBRARY', 'OK')`,
			software(byName, "1.0.0"), finalized(`"projectSlug":"qits","repoName":"qits-new"`, "1.0.0"), "cat-1", "qits-ui", true},
		{"another project's of that name finalized", inventory, "", software(byName, "1.0.0"), finalized(`"projectSlug":"two","repoName":"qits-ui"`, "1.0.0"), "cat-1", "qits-ui", false},
		{"another project's of that name published", inventory, "", software(`"projectId":"two","repoName":"qits-ui"`, "1.0.0"), finalized(finByName, "1.0.0"), "two/qits-ui", "two/qits-ui", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, pool := releaseDeps(t)
			if _, err := pool.Exec(context.Background(), `INSERT INTO mt_project (id, slug) VALUES ('0f9d4a1c-1111-4c3e-9a55-0000000000aa', 'qits'), ('two', 'two')`); err != nil {
				t.Fatal(err)
			}
			for i, f := range []eventstream.Frame{tc.first, tc.second} {
				if stmt := []string{tc.setup, tc.between}[i]; stmt != "" {
					if _, err := pool.Exec(context.Background(), stmt); err != nil {
						t.Fatal(err)
					}
				}
				consumer := ConsumerInternalLatest
				if f.Name != "SoftwareRelease" {
					consumer = ConsumerReleaseFinalized
				}
				handlerOf(t, d, consumer)(f)
				handlerOf(t, d, consumer)(f) // a redelivery
			}
			if got := publishedRows(t, pool); len(got) != 1 || got[0] != (published{tc.key, "npm", "@qits/ui", "1.0.0", tc.adopted}) {
				t.Errorf("published = %+v", got)
			}
			var repository string
			if err := pool.QueryRow(context.Background(), `SELECT repository FROM mt_artifact`).Scan(&repository); err != nil || repository != tc.artifact {
				t.Errorf("artifact of %q, want %q (%v)", repository, tc.artifact, err)
			}
			if v, _ := latest(t, pool, "npm", "@qits/ui"); (v == "1.0.0") != tc.adopted {
				t.Errorf("latest = %q", v)
			}
		})
	}
}

// seedMemo remembers a main-only request the dispatcher opened.
func seedMemo(t *testing.T, pool *db.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO mt_release_request
		(request_id, repository, opened, purpose, branch, changes, opened_at, updated_at)
		VALUES ($1, 'qits-a', true, 'MAIN_ONLY', 'main', '[]', now(), now())`, id); err != nil {
		t.Fatal(err)
	}
}

func withdrawal(t *testing.T, pool *db.Pool, id string) (*time.Time, *string) {
	t.Helper()
	var at *time.Time
	var reason *string
	if err := pool.QueryRow(context.Background(),
		`SELECT withdrawn_at, withdrawn_reason FROM mt_release_request WHERE request_id = $1`, id).Scan(&at, &reason); err != nil {
		t.Fatal(err)
	}
	return at, reason
}

// maintenance-release-released records a WITHDRAWN on the request's memo
// (qits-4317): its detail is the reason and changedAt the time; the first
// withdrawal recorded wins, a request with no memo is not ours, and any
// other state writes nothing.
func TestReleaseWithdrawnRecordsTheMemo(t *testing.T) {
	const emptyFold = "Withdrawn: the fold adds nothing to main once its source automations ran; nothing to build or release (publish only if changed)"
	d, pool := releaseDeps(t)
	seedMemo(t, pool, "rr-1")
	h := handlerOf(t, d, ConsumerReleaseReleased)
	frame := func(state, id, detail, changedAt string) eventstream.Frame {
		b, _ := json.Marshal(map[string]any{"state": state, "previousState": "FOLDED",
			"releaseRequestQualifiedId": id,
			"repoName":                  "qits-a", "branches": []string{"main"}, "detail": detail, "changedAt": changedAt})
		return eventstream.Frame{Name: "ReleaseRequestStateChanged", Payload: string(b)}
	}
	changed := time.Date(2026, 12, 21, 9, 30, 0, 0, time.UTC)

	for _, state := range []string{"FINALIZED", "RELEASED", "FOLDED", ""} {
		h(frame(state, "rr-1", emptyFold, changed.Format(time.RFC3339Nano)))
	}
	if at, reason := withdrawal(t, pool, "rr-1"); at != nil || reason != nil {
		t.Fatalf("a state other than WITHDRAWN recorded %v %v", at, deref(reason))
	}

	h(frame("WITHDRAWN", "rr-1", emptyFold, changed.Format(time.RFC3339Nano)))
	if at, reason := withdrawal(t, pool, "rr-1"); at == nil || !at.Equal(changed) || deref(reason) != emptyFold {
		t.Fatalf("withdrawal = %v %q, want %v %q", at, deref(reason), changed, emptyFold)
	}

	// A redelivery, or a later withdrawal of the same request, changes nothing.
	h(frame("WITHDRAWN", "rr-1", "Withdrawn by alice", changed.Add(time.Hour).Format(time.RFC3339Nano)))
	if at, reason := withdrawal(t, pool, "rr-1"); !at.Equal(changed) || deref(reason) != emptyFold {
		t.Fatalf("redelivery moved the withdrawal to %v %q", at, deref(reason))
	}

	// A request with no memo is not ours: nothing is written, and it settles.
	h(frame("WITHDRAWN", "someone-elses", "Withdrawn by alice", changed.Format(time.RFC3339Nano)))
	if n := countRows(t, pool, `SELECT count(*) FROM mt_release_request`); n != 1 {
		t.Fatalf("memos = %d, want only rr-1", n)
	}

	// Without a readable changedAt the event's own time stands.
	seedMemo(t, pool, "rr-2")
	occurred := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	f := frame("WITHDRAWN", "rr-2", "Withdrawn by alice", "yesterday")
	f.OccurredAt = occurred
	h(f)
	if at, reason := withdrawal(t, pool, "rr-2"); at == nil || !at.Equal(occurred) || deref(reason) != "Withdrawn by alice" {
		t.Fatalf("withdrawal = %v %q, want %v", at, deref(reason), occurred)
	}
}

// Any state but WITHDRAWN writes nothing on maintenance-release-released.
func TestReleaseReleasedListenerWritesNothingForOtherStates(t *testing.T) {
	d, pool := releaseDeps(t)
	seedMemo(t, pool, "rr-1")
	before := generation(t, pool)
	handlerOf(t, d, ConsumerReleaseReleased)(eventstream.Frame{Name: "ReleaseRequestStateChanged",
		Payload: `{"state":"FINALIZED","releaseRequestQualifiedId":"rr-1","repoName":"qits-a","version":"1"}`})
	if at, _ := withdrawal(t, pool, "rr-1"); generation(t, pool) != before || scansRequested(t, pool, "qits-a") != 0 || at != nil {
		t.Error("the released listener wrote something for a FINALIZED")
	}
}

// maintenance-branch-tracking only rescans: a release's ledger row is
// maintenance-release-ledger's (qits-4316), so this consumer writes none.
func TestScmEvents(t *testing.T) {
	d, pool := releaseDeps(t)
	h := handlerOf(t, d, ConsumerBranchTracking)
	before := generation(t, pool)

	h(scmReleaseFrame("qits", "cat-a", " qits-a ", "2026.1219.1", "abc", time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)))
	h(eventstream.Frame{Name: "SCMRelease", Payload: liveSCMRelease})
	h(eventstream.Frame{Name: "SCMPublishCommit", Payload: `{"repoName":"qits-d","branch":"main"}`})
	h(eventstream.Frame{Name: "SCMPublishCommit", Payload: `{"repoName":"qits-e","branch":"feature"}`})
	h(eventstream.Frame{Name: "SCMPublishCommit", Payload: `{"branch":"main"}`})

	if n := countRows(t, pool, `SELECT count(*) FROM mt_release`); n != 0 {
		t.Errorf("mt_release rows = %d, want none from branch tracking", n)
	}
	if g := generation(t, pool); g != before {
		t.Errorf("generation = %d, want %d", g, before)
	}
	for repo, want := range map[string]int{"qits-a": 1, "qits-maintenance-goservice": 1, "qits-d": 1, "qits-e": 0, "qits-f": 0} {
		if n := scansRequested(t, pool, repo); n != want {
			t.Errorf("scans of %s = %d, want %d", repo, n, want)
		}
	}
}

// A move of main waits for MainMoveWait and then asks for one scan, unless a
// scan that covers the repository started after the move (qits-5105).
func TestAMoveOfMainIsScannedOnceUnlessAnotherScanCoversIt(t *testing.T) {
	moved := time.Date(2026, 12, 24, 5, 40, 52, 0, time.UTC)
	type row struct {
		repository any
		status     string
		after      time.Duration
	}
	for name, c := range map[string]struct {
		rows []row
		want int
	}{
		"no scan":                            {nil, 1},
		"the finalize's scan":                {[]row{{"qits-a", "RUNNING", 10 * time.Millisecond}}, 0},
		"a scan of every repository":         {[]row{{nil, "SUCCEEDED", time.Second}}, 0},
		"the scan of the release, before it": {[]row{{"qits-a", "SUCCEEDED", -time.Minute}}, 1},
		"a scan that failed":                 {[]row{{"qits-a", "FAILED", time.Second}}, 1},
		"a scan of another repository":       {[]row{{"qits-b", "SUCCEEDED", time.Second}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			d, pool := releaseDeps(t)
			var waiting []func(context.Context)
			d.Later = func(fn func(context.Context)) { waiting = append(waiting, fn) }
			h := handlerOf(t, d, ConsumerBranchTracking)
			f := eventstream.Frame{Name: "SCMPublishCommit", OccurredAt: moved, Payload: `{"repoName":"qits-a","branch":"main"}`}
			h(f)
			h(f)
			for _, r := range c.rows {
				if _, err := pool.Exec(context.Background(), `INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at)
					VALUES ($1, 'INTERNAL', $2, 'TEST', $3, $4)`, ids.New(), r.repository, r.status, moved.Add(r.after)); err != nil {
					t.Fatal(err)
				}
			}
			asked := func() int {
				return countRows(t, pool, `SELECT count(*) FROM mt_scan WHERE repository = 'qits-a' AND trigger = 'EVENT'`)
			}
			if n := asked(); n != 0 || len(waiting) != 2 {
				t.Fatalf("before the wait: %d scans and %d waiting, want 0 and 2", n, len(waiting))
			}
			for _, fn := range waiting {
				fn(context.Background())
			}
			if n := asked(); n != c.want {
				t.Errorf("scans = %d, want %d", n, c.want)
			}
		})
	}
}

// Main is the branch the repository's row names.
func TestAMoveOfMainReadsTheRepositorysMainBranch(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-a": "cat-1"})
	if _, err := pool.Exec(context.Background(), `UPDATE mt_repository SET main_branch = 'trunk'`); err != nil {
		t.Fatal(err)
	}
	h := handlerOf(t, d, ConsumerBranchTracking)
	h(eventstream.Frame{Name: "SCMPublishCommit", OccurredAt: time.Now(), Payload: `{"repoName":"qits-a","branch":"main"}`})
	if n := scansRequested(t, pool, "qits-a"); n != 0 {
		t.Errorf("scans after a push to another branch = %d, want 0", n)
	}
	h(eventstream.Frame{Name: "SCMPublishCommit", OccurredAt: time.Now(), Payload: `{"repoName":"qits-a","branch":"trunk"}`})
	if n := scansRequested(t, pool, "qits-a"); n != 1 {
		t.Errorf("scans after a push to the main branch = %d, want 1", n)
	}
}

// The event is settled before the wait ends, so a store that does not answer
// then is asked again.
func TestAMoveOfMainIsTriedAgainWhenTheStoreDoesNotAnswer(t *testing.T) {
	pool := testkit.OpenDB(t)
	broken := &failingDB{inner: pool, failAt: 2, err: errUnreachable}
	d := depsOver(broken)
	var waiting []func(context.Context)
	d.Later = func(fn func(context.Context)) { waiting = append(waiting, fn) }
	handlerOf(t, d, ConsumerBranchTracking)(eventstream.Frame{Name: "SCMPublishCommit", OccurredAt: time.Now(),
		Payload: `{"repoName":"qits-a","branch":"main"}`})
	waiting[0](context.Background())
	if len(waiting) != 2 {
		t.Fatalf("waiting = %d, want a second try", len(waiting))
	}
	broken.failAt = 0
	waiting[1](context.Background())
	if n := scansRequested(t, pool, "qits-a"); n != 1 || len(waiting) != 2 {
		t.Errorf("scans = %d, tries = %d, want 1 and 2", n, len(waiting))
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

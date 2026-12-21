package sbom_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

type fakeFetcher struct {
	mu      sync.Mutex
	answers map[string]sbom.FetchAnswer
	calls   []string
}

func (f *fakeFetcher) FetchSbom(_ context.Context, typ, name, ver string) sbom.FetchAnswer {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := typ + " " + name + " " + ver
	f.calls = append(f.calls, k)
	return f.answers[k]
}

type queue struct {
	labels []string
	fns    []func(context.Context)
}

func (q *queue) submit(label string, fn func(context.Context)) {
	q.labels = append(q.labels, label)
	q.fns = append(q.fns, fn)
}

func (q *queue) drain(ctx context.Context) {
	for len(q.fns) > 0 {
		fn := q.fns[0]
		q.fns = q.fns[1:]
		fn(ctx)
	}
}

type pgxRow interface{ Scan(dest ...any) error }

func newSvc(t *testing.T) (sbom.Service, *store.Queries, *fakeFetcher, *queue, func(sql string, args ...any) pgxRow) {
	t.Helper()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	f := &fakeFetcher{answers: map[string]sbom.FetchAnswer{}}
	subs := &queue{}
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	svc := sbom.Service{
		Q:              q,
		Graph:          graph.Service{Q: q},
		Fetcher:        f,
		Submit:         subs.submit,
		GoModulePrefix: "qits.example.test",
		Clock:          func() time.Time { return now },
	}
	row := func(sql string, args ...any) pgxRow { return pool.QueryRow(context.Background(), sql, args...) }
	return svc, q, f, subs, row
}

func sp(s string) *string { return &s }

func TestAddressable(t *testing.T) {
	for in, want := range map[string]bool{
		"maven": true, " NPM ": true, "Docker": true, "go": true, "daemon": true,
		"gitlink": false, "": false, "pypi": false,
	} {
		if got := sbom.Addressable(in); got != want {
			t.Errorf("Addressable(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestArtifactName(t *testing.T) {
	svc := sbom.Service{GoModulePrefix: " qits.example.test "}
	for _, tc := range []struct{ typ, name, want string }{
		{"go", "qits-system-golib", "qits.example.test/qits-system-golib"},
		{" GO ", "x", "qits.example.test/x"},
		{"go", "qits.example.test/x", "qits.example.test/x"},
		{"maven", "x", "x"},
	} {
		if got := svc.ArtifactName(tc.typ, tc.name); got != tc.want {
			t.Errorf("ArtifactName(%q,%q) = %q, want %q", tc.typ, tc.name, got, tc.want)
		}
	}
	if got := (sbom.Service{}).ArtifactName("go", "x"); got != "x" {
		t.Errorf("no prefix: %q", got)
	}
}

const ingestBOM = `{
  "metadata": {"component": {"bom-ref": "root"}},
  "components": [
    {"bom-ref": "a", "purl": "pkg:maven/g/a@1.0"},
    {"bom-ref": "b", "purl": "pkg:npm/b@2.0"},
    {"bom-ref": "c", "name": "c", "version": "3"}
  ],
  "dependencies": [
    {"ref": "root", "dependsOn": ["a"]},
    {"ref": "a", "dependsOn": ["b", "c"]}
  ]
}`

func TestAnnouncedThenIngestStoresRowsAndBumpsGeneration(t *testing.T) {
	ctx := context.Background()
	svc, q, f, subs, row := newSvc(t)
	f.answers["maven g:a 1.0.0"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(ingestBOM)}

	genBefore, err := q.GetAdoptionGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.NewString()
	origin := sbom.ReleaseOrigin{ProjectID: sp("qits"), Section: sp("artifacts"), RunID: sp(runID)}
	id, err := svc.Announced(ctx, " Maven ", "g:a", "1.0.0", sp("repo-a"), time.Date(2026, 12, 19, 0, 0, 0, 0, time.FixedZone("x", 3600)), origin)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs.labels) != 1 || subs.labels[0] != "ingest the sbom of g:a 1.0.0" {
		t.Fatalf("queued = %v", subs.labels)
	}
	art, _ := q.GetArtifact(ctx, id)
	if art.Ecosystem != "maven" || art.SbomStatus != "PENDING" || *art.ProjectID != "qits" || *art.Section != "artifacts" || *art.RunID != runID || *art.Repository != "repo-a" {
		t.Fatalf("announced row = %+v", art)
	}
	if !art.OccurredAt.Equal(time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC)) {
		t.Errorf("occurred_at = %v", art.OccurredAt)
	}

	subs.drain(ctx)

	art, _ = q.GetArtifact(ctx, id)
	if art.SbomStatus != "INGESTED" || art.SbomError != nil || art.IngestedAt == nil || !art.IngestedAt.Equal(svc.Clock()) {
		t.Fatalf("ingested row = %+v", art)
	}
	var comps, direct, edges, rootEdges int
	_ = row(`SELECT count(*), count(*) FILTER (WHERE direct) FROM mt_artifact_component WHERE artifact_id=$1`, id).Scan(&comps, &direct)
	_ = row(`SELECT count(*), count(*) FILTER (WHERE parent_component_id IS NULL) FROM mt_artifact_edge WHERE artifact_id=$1`, id).Scan(&edges, &rootEdges)
	if comps != 3 || direct != 1 || edges != 3 || rootEdges != 1 {
		t.Fatalf("components=%d direct=%d edges=%d root edges=%d", comps, direct, edges, rootEdges)
	}
	var eco, name, ver string
	if err := row(`SELECT ecosystem, name, version FROM mt_artifact_component WHERE artifact_id=$1 AND bom_ref='b'`, id).Scan(&eco, &name, &ver); err != nil {
		t.Fatal(err)
	}
	if eco != "npm" || name != "b" || ver != "2.0" {
		t.Errorf("component b = %s %s %s", eco, name, ver)
	}
	genAfter, _ := q.GetAdoptionGeneration(ctx)
	if genAfter <= genBefore {
		t.Errorf("adoption generation %d -> %d", genBefore, genAfter)
	}

	// A second ingest of an INGESTED row is a no-op, even though the fetcher would answer.
	f.calls = nil
	if err := svc.Ingest(ctx, id); err != nil || len(f.calls) != 0 {
		t.Fatalf("re-ingest: err=%v calls=%v", err, f.calls)
	}
}

func TestIngestReplacesPreviousComponents(t *testing.T) {
	ctx := context.Background()
	svc, q, f, subs, row := newSvc(t)
	f.answers["npm x 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(ingestBOM)}
	id, err := svc.Requeue(ctx, "npm", "x", "1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs.labels) != 1 || subs.labels[0] != "re-ingest the sbom of x 1" {
		t.Fatalf("labels = %v", subs.labels)
	}
	subs.drain(ctx)

	f.answers["npm x 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{"components":[{"name":"only"}]}`)}
	id2, err := svc.Requeue(ctx, "npm", "x", "1", nil)
	if err != nil || id2 != id {
		t.Fatalf("requeue id %q err %v, want %q", id2, err, id)
	}
	subs.drain(ctx)
	var comps, edges int
	_ = row(`SELECT count(*) FROM mt_artifact_component WHERE artifact_id=$1`, id).Scan(&comps)
	_ = row(`SELECT count(*) FROM mt_artifact_edge WHERE artifact_id=$1`, id).Scan(&edges)
	if comps != 1 || edges != 0 {
		t.Fatalf("components=%d edges=%d", comps, edges)
	}
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "INGESTED" {
		t.Fatalf("status = %s", a.SbomStatus)
	}
}

func TestIngestOutcomes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		ans        sbom.FetchAnswer
		noFetcher  bool
		ecosystem  string
		wantStatus string
		wantErr    string
	}{
		{name: "missing", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}, ecosystem: "maven", wantStatus: "MISSING"},
		{name: "failed", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeFailed, Reason: "bad json"}, ecosystem: "maven", wantStatus: "FAILED", wantErr: "bad json"},
		{name: "unreachable", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeUnreachable, Reason: "HTTP 503"}, ecosystem: "maven", wantStatus: "FAILED", wantErr: "HTTP 503"},
		{name: "unknown outcome leaves the row alone", ans: sbom.FetchAnswer{Outcome: sbom.Outcome(99)}, ecosystem: "maven", wantStatus: "PENDING"},
		{name: "not addressable", ecosystem: "gitlink", wantStatus: "FAILED", wantErr: "'gitlink' is not an ecosystem this build can address"},
		{name: "no fetcher", noFetcher: true, ecosystem: "maven", wantStatus: "FAILED", wantErr: "no sbom fetcher configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, q, f, _, _ := newSvc(t)
			if tc.noFetcher {
				svc.Fetcher = nil
			}
			f.answers[tc.ecosystem+" n 1"] = tc.ans
			id, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uuid.NewString(), Ecosystem: tc.ecosystem, Name: "n", Version: "1", OccurredAt: svc.Clock()})
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.Ingest(ctx, id); err != nil {
				t.Fatal(err)
			}
			a, _ := q.GetArtifact(ctx, id)
			if a.SbomStatus != tc.wantStatus {
				t.Errorf("status = %s, want %s", a.SbomStatus, tc.wantStatus)
			}
			switch {
			case tc.wantErr == "" && a.SbomError != nil:
				t.Errorf("error = %q", *a.SbomError)
			case tc.wantErr != "" && (a.SbomError == nil || *a.SbomError != tc.wantErr):
				t.Errorf("error = %v, want %q", a.SbomError, tc.wantErr)
			}
		})
	}
}

func TestIngestUnknownArtifactIsNoop(t *testing.T) {
	svc, _, f, _, _ := newSvc(t)
	if err := svc.Ingest(context.Background(), uuid.NewString()); err != nil || len(f.calls) != 0 {
		t.Fatalf("err=%v calls=%v", err, f.calls)
	}
}

func TestIngestDatabaseErrorSurfaces(t *testing.T) {
	svc, _, _, _, _ := newSvc(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := svc.Ingest(ctx, "x"); err == nil {
		t.Fatal("want the cancelled context to surface")
	}
	if _, err := svc.Announced(ctx, "maven", "a", "1", nil, time.Now(), sbom.ReleaseOrigin{}); err == nil {
		t.Fatal("Announced: want error")
	}
	if _, err := svc.Requeue(ctx, "maven", "a", "1", nil); err == nil {
		t.Fatal("Requeue: want error")
	}
	if err := svc.SweepPending(ctx, 5); err == nil {
		t.Fatal("SweepPending: want error")
	}
}

func TestNilSubmitDoesNotPanic(t *testing.T) {
	svc, q, _, _, _ := newSvc(t)
	svc.Submit = nil
	id, err := svc.Announced(context.Background(), "maven", "a", "1", nil, svc.Clock(), sbom.ReleaseOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := q.GetArtifact(context.Background(), id); a.SbomStatus != "PENDING" {
		t.Fatalf("status = %s", a.SbomStatus)
	}
}

func TestSweepPendingQueuesOnlyPendingUpToLimit(t *testing.T) {
	ctx := context.Background()
	svc, q, f, subs, _ := newSvc(t)
	ids := map[string]string{}
	for i, v := range []string{"1", "2", "3"} {
		id := uuid.NewString()
		ids[v] = id
		_, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: id, Ecosystem: "maven", Name: "n", Version: v, OccurredAt: svc.Clock().Add(time.Duration(i) * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		if v == "3" {
			_ = q.MarkArtifactMissing(ctx, id)
		}
		f.answers["maven n "+v] = sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}
	}
	if err := svc.SweepPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(subs.labels) != 2 {
		t.Fatalf("queued = %v", subs.labels)
	}
	subs.drain(ctx)
	for _, v := range []string{"1", "2"} {
		var st string
		_ = svcPoolStatus(t, svc, ids[v], &st)
		if st != "MISSING" {
			t.Errorf("%s status = %s", v, st)
		}
	}

	subs.labels = nil
	if err := svc.SweepPending(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if len(subs.labels) != 0 {
		t.Fatalf("nothing is pending any more, queued %v", subs.labels)
	}
}

func svcPoolStatus(t *testing.T, svc sbom.Service, id string, out *string) error {
	t.Helper()
	a, err := svc.Q.GetArtifact(context.Background(), id)
	*out = a.SbomStatus
	return err
}

func TestRecheck(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		status     string
		ans        sbom.FetchAnswer
		noFetcher  bool
		wantWarn   string
		wantStatus string
		wantErr    string
		fetched    bool
	}{
		{name: "pending is not rechecked", status: "PENDING", wantStatus: "PENDING"},
		{name: "ingested is not rechecked", status: "INGESTED", wantStatus: "INGESTED"},
		{name: "no fetcher", status: "MISSING", noFetcher: true, wantWarn: "no sbom fetcher configured", wantStatus: "MISSING"},
		{name: "unreachable leaves the row", status: "FAILED", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeUnreachable, Reason: "HTTP 502"}, wantWarn: "HTTP 502", wantStatus: "FAILED", fetched: true},
		{name: "still missing", status: "MISSING", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}, wantStatus: "MISSING", fetched: true},
		{name: "failed becomes missing", status: "FAILED", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}, wantStatus: "MISSING", fetched: true},
		{name: "failed with a new reason", status: "MISSING", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeFailed, Reason: "corrupt"}, wantStatus: "FAILED", wantErr: "corrupt", fetched: true},
		{name: "found is ingested", status: "MISSING", ans: sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(ingestBOM)}, wantStatus: "INGESTED", fetched: true},
		{name: "unknown outcome", status: "MISSING", ans: sbom.FetchAnswer{Outcome: sbom.Outcome(7)}, wantStatus: "MISSING", fetched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, q, f, _, _ := newSvc(t)
			if tc.noFetcher {
				svc.Fetcher = nil
			}
			f.answers["maven n 1"] = tc.ans
			id, _ := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uuid.NewString(), Ecosystem: "maven", Name: "n", Version: "1", OccurredAt: svc.Clock()})
			switch tc.status {
			case "MISSING":
				_ = q.MarkArtifactMissing(ctx, id)
			case "FAILED":
				_ = q.MarkArtifactFailed(ctx, store.MarkArtifactFailedParams{ID: id, SbomError: sp("old")})
			case "INGESTED":
				_ = q.MarkArtifactIngested(ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: nil})
			}
			row, _ := q.GetArtifact(ctx, id)
			warn, err := svc.Recheck(ctx, &row)
			if err != nil {
				t.Fatal(err)
			}
			if warn != tc.wantWarn {
				t.Errorf("warning = %q, want %q", warn, tc.wantWarn)
			}
			if (len(f.calls) > 0) != tc.fetched {
				t.Errorf("fetched = %v, want %v", f.calls, tc.fetched)
			}
			if row.SbomStatus != tc.wantStatus && tc.name != "unreachable leaves the row" {
				t.Errorf("in-memory status = %s, want %s", row.SbomStatus, tc.wantStatus)
			}
			stored, _ := q.GetArtifact(ctx, id)
			if stored.SbomStatus != tc.wantStatus {
				t.Errorf("stored status = %s, want %s", stored.SbomStatus, tc.wantStatus)
			}
			switch {
			case tc.wantErr == "" && stored.SbomError != nil && tc.status != "FAILED":
				t.Errorf("stored error = %q", *stored.SbomError)
			case tc.wantErr != "" && (stored.SbomError == nil || *stored.SbomError != tc.wantErr || row.SbomError == nil || *row.SbomError != tc.wantErr):
				t.Errorf("error = %v / %v, want %q", stored.SbomError, row.SbomError, tc.wantErr)
			}
		})
	}
}

package reads_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func TestScanAndSbomCheck(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc := reads.Service{Q: store.New(pool)}

	// Unknown / malformed scan -> ErrNotFound
	if _, err := svc.GetScan(ctx, "not-a-uuid"); !errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for bad scan uuid, got %v", err)
	}
	if _, err := svc.LatestSbomCheckReport(ctx); !errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when no sbom check run exists, got %v", err)
	}

	// Insert scan and read back
	scanID := ids.New().String()
	_, err := pool.Exec(ctx, `
		INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at, finished_at)
		VALUES ($1, 'INTERNAL', 'contract-service', 'MANUAL', 'SUCCEEDED', $2, $2)
	`, scanID, now)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := svc.GetScan(ctx, scanID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.ID != scanID || scan.Scope != "INTERNAL" || scan.Status != "SUCCEEDED" {
		t.Fatalf("unexpected scan: %+v", scan)
	}

	// Insert SBOM check run and read back
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_sbom_check_run (id, ran_at, filed, report)
		VALUES ($1, $2, false, '{"ranAt":"2026-01-01T00:00:00Z","filed":false,"entries":[],"warnings":[],"tickets":[]}')
	`, ids.New(), now)
	if err != nil {
		t.Fatal(err)
	}
	report, err := svc.LatestSbomCheckReport(ctx)
	if err != nil || report.RanAt.IsZero() {
		t.Fatalf("expected sbom check report, got %+v err=%v", report, err)
	}
}

// A stored report answers with the slugs known by now; what it says already stays.
// The ids it was stored with, of the projects and in older ones of the tickets, are
// not answered (qits-4890).
func TestLatestSbomCheckReportNamesTheProjects(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	q := store.New(pool)
	svc := reads.Service{Q: q}
	stored := func(report string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `DELETE FROM mt_sbom_check_run`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO mt_sbom_check_run (id, ran_at, filed, report) VALUES ($1, now(), true, $2)`, ids.New(), report); err != nil {
			t.Fatal(err)
		}
	}
	answers := func(step, want string) {
		t.Helper()
		report, err := svc.LatestSbomCheckReport(ctx)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if got, err := json.Marshal(report); err != nil || string(got) != want {
			t.Fatalf("%s: %v\n got %s\nwant %s", step, err, got, want)
		}
	}
	report := func(p1, p2, ticket string) string {
		return `{"ranAt":"2026-01-01T00:00:00Z","filed":true,"entries":[` +
			`{"project":"p-1",` + p1 + `"repository":null,"ecosystem":"maven","name":"g:a","version":"1","reason":"MISSING"},` +
			`{"project":"p-2",` + p2 + `"repository":"svc","ecosystem":"maven","name":"g:b","version":"1","reason":"FAILED"}],` +
			`"warnings":[],"tickets":[{"project":"p-1",` + ticket + `"ecosystem":"maven","name":"g:a","ticketId":"t-1","ticketSlug":null,` +
			`"openedAt":"2026-01-01T00:00:00Z","versions":["1"]}]}`
	}
	drop := strings.NewReplacer(`"project":"p-1",`, "", `"project":"p-2",`, "", `"ticketId":"t-1",`, "")
	answer := func(p1, p2, ticket string) string { return drop.Replace(report(p1, p2, ticket)) }
	const null, one, two = `"projectSlug":null,`, `"projectSlug":"one",`, `"projectSlug":"two",`

	// Stored before the reports had the field.
	stored(report("", "", ""))
	answers("no project is known", answer(null, null, null))
	if err := q.UpsertProjects(ctx, store.UpsertProjectsParams{Ids: []string{"p-1"}, Slugs: []string{"one"}}); err != nil {
		t.Fatal(err)
	}
	answers("one project is known", answer(one, null, one))
	stored(report(one, two, one))
	answers("the report names them all", answer(one, two, one))
	stored(`[]`)
	if _, err := svc.LatestSbomCheckReport(ctx); err == nil || errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("a stored text that is no report: %v", err)
	}
}

func TestGetScanNotFoundAndUnfinished(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	svc := reads.Service{Q: store.New(pool)}

	if _, err := svc.GetScan(ctx, ids.New().String()); !errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("unknown valid uuid: want ErrNotFound, got %v", err)
	}

	id := ids.New().String()
	started := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at, message)
		VALUES ($1, 'INTERNAL', NULL, 'MANUAL', 'RUNNING', $2, 'working')`, id, started); err != nil {
		t.Fatal(err)
	}
	scan, err := svc.GetScan(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if scan.FinishedAt != nil || scan.Repository != nil || scan.Message == nil || *scan.Message != "working" || !scan.StartedAt.Equal(started) {
		t.Fatalf("unexpected unfinished scan: %+v", scan)
	}
}

func TestReadsPropagateDatabaseErrors(t *testing.T) {
	pool := testkit.OpenDB(t)
	svc := reads.Service{Q: store.New(pool)}
	pool.Close()
	ctx := context.Background()

	if _, err := svc.GetScan(ctx, ids.New().String()); err == nil || errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("GetScan: want database error, got %v", err)
	}
	if _, err := svc.LatestSbomCheckReport(ctx); err == nil || errors.Is(err, reads.ErrNotFound) {
		t.Fatalf("LatestSbomCheckReport: want database error, got %v", err)
	}
	if _, err := svc.ListPactEdges(ctx, "", ""); err == nil {
		t.Fatalf("ListPactEdges: want database error, got nil")
	}
}

func TestListPactEdges(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	svc := reads.Service{Q: store.New(pool)}

	// Empty table -> non-nil empty edges slice and null project.
	empty, err := svc.ListPactEdges(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"project":null,"edges":[]}` {
		t.Fatalf("empty unfiltered = %s", raw)
	}

	// Filtered empty -> project slug set, edges still [].
	emptyProj, err := svc.ListPactEdges(ctx, "qits", "qits")
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(emptyProj)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"project":"qits","edges":[]}` {
		t.Fatalf("empty filtered = %s", raw)
	}

	// Edge with NULL project serializes consumerProject/providerProject as null.
	for _, sql := range []string{
		`INSERT INTO mt_repository (name, project, archetype, status, dependency_bumps) VALUES ('repo-a', 'qits', 'SERVICE', 'OK', true)`,
		`INSERT INTO mt_repository (name, project, archetype, status, dependency_bumps) VALUES ('repo-b', NULL, 'SERVICE', 'OK', true)`,
		`INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES ('` + ids.New().String() + `', 'repo-a', 'repo-b')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	got, err := svc.ListPactEdges(ctx, "qits", "qits")
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"project":"qits","edges":[{"consumerRepository":"repo-a","consumerProject":"qits","providerRepository":"repo-b","providerProject":null,"providerName":"repo-b"}]}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}

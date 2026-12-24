package scan_test

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

var syncSubmit = func(_ string, fn func(context.Context)) { fn(context.Background()) }

func svcFor(pool *db.Pool, gh scan.RepoReader, entries ...scan.CatalogEntry) scan.Service {
	q := store.New(pool)
	return scan.Service{
		Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: catalog{entries: entries}, GitHost: gh,
		Ownership: owned, Submit: syncSubmit, Log: quiet,
		Clock: func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.FixedZone("x", 3600)) },
	}
}

type repoRow struct {
	status, message, headSha, reason string
	depBumps                         bool
}

func repoState(t *testing.T, pool *db.Pool, name string) repoRow {
	t.Helper()
	var r repoRow
	var msg, head, reason *string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, message, head_sha, dependency_bumps_reason, dependency_bumps FROM mt_repository WHERE name = $1`, name).
		Scan(&r.status, &msg, &head, &reason, &r.depBumps); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	for p, s := range map[*string]*string{msg: &r.message, head: &r.headSha, reason: &r.reason} {
		if p != nil {
			*s = *p
		}
	}
	return r
}

func strings1(t *testing.T, pool *db.Pool, sql string, args ...any) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func scanStatus(t *testing.T, pool *db.Pool, id string) (string, string) {
	t.Helper()
	var status string
	var msg *string
	if err := pool.QueryRow(context.Background(), `SELECT status, message FROM mt_scan WHERE id = $1`, id).Scan(&status, &msg); err != nil {
		t.Fatal(err)
	}
	if msg == nil {
		return status, ""
	}
	return status, *msg
}

func TestScanOfArchivedAndUndeclaredRepositoriesDropsTheirPins(t *testing.T) {
	pool := testkit.OpenDB(t)
	seed(t, pool, []seeded{
		{"qits-archived", "qits", "SERVICE", "OK"},
		{"qits-undeclared", "qits", "SERVICE", "OK"},
	})
	gh := &fakeRepo{}
	svc := svcFor(pool, gh,
		scan.CatalogEntry{Name: "qits-archived", ProjectSlug: "qits", Declared: true, Archived: true},
		scan.CatalogEntry{Name: "qits-undeclared", ProjectSlug: "qits"},
	)
	id, err := svc.Request(context.Background(), "ALL", "", "MANUAL")
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, pool, "qits-archived"); got.status != "ARCHIVED" || got.pins != 0 || got.groups != 0 {
		t.Errorf("archived: %+v", got)
	}
	if got := read(t, pool, "qits-undeclared"); got.status != "UNDECLARED" || got.pins != 0 || got.groups != 0 {
		t.Errorf("undeclared: %+v", got)
	}
	if r := repoState(t, pool, "qits-archived"); r.depBumps {
		t.Errorf("archived row takes bumps: %+v", r)
	}
	if len(gh.refs) != 0 {
		t.Errorf("githost asked for %v", gh.refs)
	}
	if st, _ := scanStatus(t, pool, id); st != "SUCCEEDED" {
		t.Errorf("scan status %s", st)
	}
}

func TestScanOfAnUnreachableRepository(t *testing.T) {
	for name, tc := range map[string]struct {
		gh       *fakeRepo
		msg, sha string
	}{
		"head": {&fakeRepo{headErr: errors.New("head 502")}, "head 502", ""},
		"tree": {&fakeRepo{shas: map[string]string{"trunk": "sha-t"}, treeErr: errors.New("tree 500")}, "tree 500", "sha-t"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			svc := svcFor(pool, tc.gh, scan.CatalogEntry{Name: "qits-x", ProjectSlug: "qits", MainBranch: "trunk", Declared: true})
			if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
				t.Fatal(err)
			}
			got := repoState(t, pool, "qits-x")
			if got.status != "UNREACHABLE" || got.message != tc.msg || got.headSha != tc.sha || !got.depBumps {
				t.Errorf("row = %+v", got)
			}
			if !reflect.DeepEqual(tc.gh.refs, []string{"trunk"}) {
				t.Errorf("refs = %v", tc.gh.refs)
			}
		})
	}
}

func TestScanStoresEveryManifestKindGroupsAndPactEdges(t *testing.T) {
	pool := testkit.OpenDB(t)
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "dependency-bumps: false\ndependency-bumps-reason: frozen\ngroups:\n  - name: qits\n    deps: ['eu.wohlben.qits:*']\n  - name: tools\n    deps: [left-pad]\n"
	files[".config/qits/release.yml"] = "contracts:\n  pacts:\n    qits-b-service: {}\n    qits-a-service: {}\n"
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files, gitlinks: map[string]string{"sub": "sha-sub"}}
	svc := svcFor(pool, gh, listed("qits-x")...)
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}

	if got := repoState(t, pool, "qits-x"); got != (repoRow{status: "OK", headSha: "sha-head", reason: "frozen"}) {
		t.Errorf("row = %+v", got)
	}
	pins := strings1(t, pool, `SELECT ecosystem || ' ' || name || ' ' || version || ' ' || kind FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
	wantPins := []string{
		"docker alpine 3.20 EXTERNAL",
		"docker postgres 16 EXTERNAL",
		"docker qits/base 2026.1.1 INTERNAL",
		"gitlink qits-sub sha-sub INTERNAL",
		"go github.com/google/uuid v1.6.0 EXTERNAL",
		"go qits.wohlben.eu/qits-lib v1.2.3 INTERNAL",
		"maven eu.wohlben.qits:qits-lib 1.0.0 INTERNAL",
		"maven eu.wohlben.qits:qits-other 2.0.0 INTERNAL",
		"npm @qits/ui 3.1.0 INTERNAL",
		"npm left-pad 1.3.0 EXTERNAL",
	}
	if !reflect.DeepEqual(pins, wantPins) {
		t.Errorf("pins =\n%s\nwant\n%s", strings.Join(pins, "\n"), strings.Join(wantPins, "\n"))
	}
	mainPins := strings1(t, pool, `SELECT ecosystem || ' ' || name || ' ' || sha FROM mt_main_pin WHERE repository = 'qits-x' ORDER BY 1`)
	wantMain := []string{
		"docker alpine sha-head",
		"docker postgres sha-head",
		"docker qits/base sha-head",
		"go qits.wohlben.eu/qits-lib sha-head",
		"maven eu.wohlben.qits:qits-lib sha-head",
		"maven eu.wohlben.qits:qits-other sha-head",
		"npm @qits/ui sha-head",
	}
	if !reflect.DeepEqual(mainPins, wantMain) {
		t.Errorf("main pins = %v, want %v", mainPins, wantMain)
	}
	groups := strings1(t, pool, `SELECT ordinal || ' ' || name || ' ' || source || ' ' || patterns FROM mt_group WHERE repository = 'qits-x' ORDER BY ordinal`)
	wantGroups := []string{
		`0 dependencies DEFAULT []`,
		`1 external DEFAULT []`,
	}
	if !reflect.DeepEqual(groups, wantGroups) {
		t.Errorf("groups = %v, want %v", groups, wantGroups)
	}
	edges := strings1(t, pool, `SELECT provider_repository FROM mt_pact_edge WHERE consumer_repository = 'qits-x' ORDER BY 1`)
	if !reflect.DeepEqual(edges, []string{"qits-a-service", "qits-b-service"}) {
		t.Errorf("pact edges = %v", edges)
	}
}

// fakeRegistry answers LookupLatest per name; it records the kinds it was asked,
// and the variant each name was asked in.
type fakeRegistry struct {
	answers  map[string][2]string
	errs     map[string]error
	asked    []string
	variants map[string]string
}

func (f *fakeRegistry) LookupLatest(_ context.Context, eco, kind, name, variant string) (string, string, error) {
	f.asked = append(f.asked, kind+" "+eco+" "+name)
	if f.variants == nil {
		f.variants = map[string]string{}
	}
	f.variants[name] = variant
	if err := f.errs[name]; err != nil {
		return "", "", err
	}
	a := f.answers[name]
	return a[0], a[1], nil
}

func TestScanRefreshesLatestVersionsByScope(t *testing.T) {
	files := map[string]string{
		"go.mod": "module x\nrequire (\n\tqits.wohlben.eu/qits-lib v1.2.3\n\tgithub.com/google/uuid v1.6.0\n\tgithub.com/broken/mod v0.1.0\n\tgithub.com/none/mod v0.1.0\n)\n",
	}
	for scope, want := range map[string][]string{
		"INTERNAL": {"INTERNAL go qits.wohlben.eu/qits-lib"},
		"external": {"EXTERNAL go github.com/broken/mod", "EXTERNAL go github.com/google/uuid", "EXTERNAL go github.com/none/mod"},
		"ALL": {"EXTERNAL go github.com/broken/mod", "EXTERNAL go github.com/google/uuid", "EXTERNAL go github.com/none/mod",
			"INTERNAL go qits.wohlben.eu/qits-lib"},
	} {
		t.Run(scope, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			reg := &fakeRegistry{
				answers: map[string][2]string{
					"qits.wohlben.eu/qits-lib": {"v1.3.0", ""},
					"github.com/google/uuid":   {"v1.7.0", "https://proxy.golang.org/github.com/google/uuid/@latest"},
				},
				errs: map[string]error{"github.com/broken/mod": errors.New("proxy answered 410")},
			}
			svc := svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s"}, files: files}, listed("qits-x")...)
			svc.Registries = reg
			if _, err := svc.Request(context.Background(), scope, "", "MANUAL"); err != nil {
				t.Fatal(err)
			}
			sort.Strings(reg.asked)
			if !reflect.DeepEqual(reg.asked, want) {
				t.Errorf("asked = %v, want %v", reg.asked, want)
			}
			got := strings1(t, pool, `SELECT name || '|' || COALESCE(latest,'') || '|' || COALESCE(source_url,'') || '|' || COALESCE(error,'') FROM mt_latest ORDER BY name`)
			all := map[string]string{
				"github.com/broken/mod":    "github.com/broken/mod|||proxy answered 410",
				"github.com/google/uuid":   "github.com/google/uuid|v1.7.0|https://proxy.golang.org/github.com/google/uuid/@latest|",
				"github.com/none/mod":      "github.com/none/mod|||",
				"qits.wohlben.eu/qits-lib": "qits.wohlben.eu/qits-lib|v1.3.0||",
			}
			var wantRows []string
			for _, a := range want {
				wantRows = append(wantRows, all[a[strings.LastIndex(a, " ")+1:]])
			}
			sort.Strings(wantRows)
			if !reflect.DeepEqual(got, wantRows) {
				t.Errorf("mt_latest = %v, want %v", got, wantRows)
			}
		})
	}
}

func TestScanWithOnlyRegistriesSkipsTheCatalog(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	reg := &fakeRegistry{}
	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Registries: reg, Submit: syncSubmit}
	id, err := svc.Request(context.Background(), "EXTERNAL", "  ", "MANUAL")
	if err != nil {
		t.Fatal(err)
	}
	if st, msg := scanStatus(t, pool, id); st != "SUCCEEDED" || msg != "" {
		t.Errorf("scan = %s %q", st, msg)
	}
	var repo *string
	if err := pool.QueryRow(context.Background(), `SELECT repository FROM mt_scan WHERE id = $1`, id).Scan(&repo); err != nil || repo != nil {
		t.Errorf("blank repository stored as %v (%v)", repo, err)
	}
}

func TestScanFailsWhenTheCatalogFails(t *testing.T) {
	pool := testkit.OpenDB(t)
	svc := svcFor(pool, &fakeRepo{})
	svc.Catalog = catalog{err: errors.New("catalog 503")}
	id, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL")
	if err != nil {
		t.Fatal(err)
	}
	if st, msg := scanStatus(t, pool, id); st != "FAILED" || msg != "catalog 503" {
		t.Errorf("scan = %s %q, want FAILED with the catalog's error", st, msg)
	}
}

func TestRequestWithoutSubmitLeavesTheScanRunning(t *testing.T) {
	pool := testkit.OpenDB(t)
	svc := svcFor(pool, &fakeRepo{}, listed("qits-x")...)
	svc.Submit = nil
	svc.Clock = nil
	id, err := svc.Request(context.Background(), "INTERNAL", "qits-x", "EVENT")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := scanStatus(t, pool, id); st != "RUNNING" {
		t.Errorf("status %s", st)
	}
}

func TestScanWithADatabaseDown(t *testing.T) {
	pool := testkit.OpenDB(t)
	pool.Close()
	svc := svcFor(pool, &fakeRepo{}, listed("qits-x")...)
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err == nil {
		t.Error("Request on a closed pool: want an error")
	}
	// ScanOne logs and carries on with or without a logger: the writes and the
	// release-ledger read fail and nothing panics.
	for _, withLog := range []bool{true, false} {
		s := svc
		if !withLog {
			s.Log = nil
		}
		s.ScanOne(context.Background(), listed("qits-x")[0])
	}
}

func TestScanOneRefreshesOneRepository(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{shas: map[string]string{"main": "sha-1"}, files: map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v1.0.0\n"}}
	svc := svcFor(pool, gh)
	svc.ScanOne(context.Background(), scan.CatalogEntry{Name: "qits-x", ProjectSlug: "qits", Declared: true})
	if got := repoState(t, pool, "qits-x"); got.status != "OK" || got.headSha != "sha-1" || !got.depBumps {
		t.Errorf("row = %+v", got)
	}
	if got := strings1(t, pool, `SELECT name FROM mt_pin WHERE repository = 'qits-x'`); !reflect.DeepEqual(got, []string{"qits.wohlben.eu/qits-lib"}) {
		t.Errorf("pins = %v", got)
	}
}

func TestDeploymentFilesThatCannotBeReadKeepARow(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{
		shas: map[string]string{"main": "sha-1"},
		files: map[string]string{
			".config/qits/maintenance.yml": "memory-limit: maybe\n",
		},
		blobErr: map[string]error{".config/qits/deployments.yml": errors.New("blob 500")},
	}
	svc := svcFor(pool, gh, listed("qits-x")...)
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	rows, err := store.New(pool).ListDeploymentFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Problem == nil {
		t.Fatalf("rows = %+v", rows)
	}
	p := *rows[0].Problem
	if !strings.Contains(p, ".config/qits/deployments.yml could not be read: blob 500") || !strings.Contains(p, "memory-limit") {
		t.Errorf("problem = %q, want the read failure and the config problem", p)
	}
}

// deploymentListedButAbsent lists a deployment file in the tree that the blob
// read then reports missing: no row is written for it.
type deploymentListedButAbsent struct{ fakeRepo }

func (d *deploymentListedButAbsent) ListTree(context.Context, string, string, string) ([]scan.TreeEntry, error) {
	return []scan.TreeEntry{{Path: ".config/qits/deployments.yml", Type: "blob"}, {Path: "x", Type: "commit", Sha: "s"}}, nil
}

func TestDeploymentFileListedButMissingWritesNoRow(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &deploymentListedButAbsent{fakeRepo{shas: map[string]string{"main": "sha-1"}}}
	svc := svcFor(pool, gh, listed("qits-x")...)
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	rows, err := store.New(pool).ListDeploymentFiles(context.Background())
	if err != nil || len(rows) != 0 {
		t.Errorf("rows = %+v (%v), want none", rows, err)
	}
}

// The scan asks the registry for a Docker image's latest of the shape most of
// its pins have, and for every other ecosystem in none (qits-4344).
func TestScanAsksForTheDockerLatestInThePinsVariant(t *testing.T) {
	files := map[string]string{
		"a/Dockerfile": "FROM maven:3.9-eclipse-temurin-25 AS build\nFROM moby/buildkit:v0.33.0\n",
		"b/Dockerfile": "FROM maven:3.9-eclipse-temurin-25\n",
		"c/Dockerfile": "FROM maven:3.9-eclipse-temurin-25-alpine\n",
		"go.mod":       "module x\nrequire github.com/google/uuid v1.6.0\n",
	}
	pool := testkit.OpenDB(t)
	reg := &fakeRegistry{answers: map[string][2]string{
		"maven":         {"3.9.12-eclipse-temurin-25", "m"},
		"moby/buildkit": {"", "b"},
	}}
	svc := svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s"}, files: files}, listed("qits-x")...)
	svc.Registries = reg
	if _, err := svc.Request(context.Background(), "ALL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"maven": "2|-eclipse-temurin-25", "moby/buildkit": "3|", "github.com/google/uuid": ""}
	if !reflect.DeepEqual(reg.variants, want) {
		t.Errorf("variants asked = %v, want %v", reg.variants, want)
	}
	got := strings1(t, pool, `SELECT name || '|' || COALESCE(latest,'<nil>') FROM mt_latest ORDER BY name`)
	if wantRows := []string{"github.com/google/uuid|<nil>", "maven|3.9.12-eclipse-temurin-25", "moby/buildkit|<nil>"}; !reflect.DeepEqual(got, wantRows) {
		t.Errorf("mt_latest = %v, want %v", got, wantRows)
	}
}

// A Docker image pinned only by floating tags has no version to rank, so the
// latest refresh asks no registry for it but notes it as checked; an image
// with one readable pin keeps its ranked latest, and unresolved pins of other
// ecosystems get no row. No floating pin is ever pending (qits-4345).
func TestScanNotesFloatingDockerTagsWithoutAskingTheRegistry(t *testing.T) {
	files := map[string]string{
		"a/Dockerfile":     "ARG BUILDER=quay.io/quarkus/ubi10-quarkus-graalvmce-builder-image:jdk-25\nFROM debian:bookworm-slim\nFROM docker:29.8.1-cli\n",
		"b/Dockerfile":     "FROM docker:cli\n",
		"pom.xml":          pom("", `<dependency><groupId>org.x</groupId><artifactId>y</artifactId><version>${missing.version}</version></dependency>`),
		"web/package.json": `{"dependencies":{"left-pad":"latest"}}`,
	}
	pool := testkit.OpenDB(t)
	reg := &fakeRegistry{answers: map[string][2]string{"docker": {"29.9.0-cli", "d"}}}
	svc := svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s"}, files: files}, listed("qits-x")...)
	svc.Registries = reg
	if _, err := svc.Request(context.Background(), "ALL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	unresolved := strings1(t, pool, `SELECT ecosystem || ' ' || name || ':' || version FROM mt_pin WHERE kind = 'UNRESOLVED' ORDER BY 1`)
	if want := []string{
		"docker debian:bookworm-slim", "docker docker:cli", "docker quarkus/ubi10-quarkus-graalvmce-builder-image:jdk-25",
		"maven org.x:y:${missing.version}", "npm left-pad:latest",
	}; !reflect.DeepEqual(unresolved, want) {
		t.Fatalf("unresolved pins = %v, want %v", unresolved, want)
	}
	if want := []string{"EXTERNAL docker docker"}; !reflect.DeepEqual(reg.asked, want) {
		t.Errorf("asked = %v, want %v", reg.asked, want)
	}
	if reg.variants["docker"] != "3|-cli" {
		t.Errorf("docker variant = %q, want 3|-cli", reg.variants["docker"])
	}
	got := strings1(t, pool, `SELECT name || '|' || COALESCE(latest,'<nil>') || '|' || COALESCE(error,'<nil>') || '|' || (checked_at IS NOT NULL)::text FROM mt_latest ORDER BY name`)
	if want := []string{
		"debian|<nil>|" + scan.FloatingTagNote + "|true",
		"docker|29.9.0-cli|<nil>|true",
		"quarkus/ubi10-quarkus-graalvmce-builder-image|<nil>|" + scan.FloatingTagNote + "|true",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("mt_latest = %v, want %v", got, want)
	}

	deps, err := inventory.Service{Q: store.New(pool)}.Dependencies(context.Background(), "*", "")
	if err != nil {
		t.Fatal(err)
	}
	var pendingPins []string
	for _, d := range deps {
		for _, p := range d.Pins {
			if p.Pending {
				pendingPins = append(pendingPins, d.Name+":"+p.Version)
			}
		}
		if d.Name == "debian" && (d.CheckedAt == nil || d.Latest != nil || d.Error == nil || *d.Error != scan.FloatingTagNote) {
			t.Errorf("debian dependency = %+v, want checked with the floating note", d)
		}
	}
	if want := []string{"docker:29.8.1-cli"}; !reflect.DeepEqual(pendingPins, want) {
		t.Errorf("pending pins = %v, want %v", pendingPins, want)
	}
}

// A floating pin carries no kind, so its scope is the one its name classifies
// into: the platform's own image under INTERNAL, a third-party one under
// EXTERNAL (qits-4345).
func TestScanNotesFloatingDockerTagsByTheScopeTheirNameClassifiesInto(t *testing.T) {
	files := map[string]string{"Dockerfile": "FROM qits/base:latest\nFROM debian:bookworm-slim\n"}
	for scope, want := range map[string][]string{
		"INTERNAL": {"qits/base"},
		"EXTERNAL": {"debian"},
		"ALL":      {"debian", "qits/base"},
	} {
		t.Run(scope, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			reg := &fakeRegistry{}
			svc := svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s"}, files: files}, listed("qits-x")...)
			svc.Registries = reg
			if _, err := svc.Request(context.Background(), scope, "", "MANUAL"); err != nil {
				t.Fatal(err)
			}
			if len(reg.asked) != 0 {
				t.Errorf("asked = %v, want none", reg.asked)
			}
			got := strings1(t, pool, `SELECT name FROM mt_latest WHERE error = $1 AND latest IS NULL ORDER BY name`, scan.FloatingTagNote)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("noted = %v, want %v", got, want)
			}
		})
	}
}

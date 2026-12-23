package graph_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func ptr[T any](v T) *T { return &v }

func TestSQLVersionNewerMatchesGo(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()

	cases := []struct {
		eco  string
		cur  string
		cand string
	}{
		{"maven", "2026.919.40352", "2026.1006.10000"},
		{"maven", "2026.1007.61854", "2026.1007.171656"},
		{"maven", "2026.1101.2", "2026.1101.2"},
		{"maven", "2026.1101.2", "2026.1101.1"},
		{"maven", "1.0.0-SNAPSHOT", "1.0.0"},
		{"maven", "1.0.0-alpha", "1.0.0-beta"},
		{"maven", "v1.2.3", "1.2.3"},
		{"npm", "1.0.0-alpha", "1.0.0-alpha.1"},
		{"npm", "1.0.0-1", "1.0.0-alpha"},
		{"npm", "1.0.0-rc.1", "1.0.0"},
		{"npm", "1.0.0+a", "1.0.0+b"},
		{"go", "v0.20261204.81632", "2026.1204.90000"},
		{"go", "v0.20261204.81632", "2026.1204.81632"},
		{"go", "v0.20260919.40352", "v0.20261006.100"},
		{"docker", "2026.1101.1", "2026.1101.2"},
	}

	for _, tc := range cases {
		var sqlGot bool
		err := pool.QueryRow(ctx, "SELECT mt_version_newer($1, $2, $3)", tc.eco, tc.cur, tc.cand).Scan(&sqlGot)
		if err != nil {
			t.Fatalf("mt_version_newer(%q,%q,%q): %v", tc.eco, tc.cur, tc.cand, err)
		}
		goGot := version.Newer(tc.eco, tc.cur, tc.cand)
		if sqlGot != goGot {
			t.Errorf("parity mismatch for (%q, %q, %q): sql=%v go=%v", tc.eco, tc.cur, tc.cand, sqlGot, goGot)
		}
	}
}

func TestDownstreamMultiHopRenamedRetiredWrapperAndCycle(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	q := store.New(pool)
	svc := graph.Service{Q: q}

	// Seed repositories:
	// - contract-ui-jslib (LIBRARY) publishes npm @qits/contract-ui
	// - contract-frontend (FRONTEND) pins @qits/contract-ui (INTERNAL)
	// - contract-service (SERVICE) submodules contract-frontend via gitlink (INTERNAL)
	// - qits-qits (PROJECT wrapper) submodules everything -> MUST BE EXCLUDED
	// - old-service (ABSENT, same catalog_id as contract-service) -> renamed to contract-service
	// - dead-service (ABSENT, unique catalog_id) -> retired, MUST BE EXCLUDED
	repos := []struct {
		name, catID, arch, status string
		scanned                   time.Time
	}{
		{"contract-ui-jslib", "cat-1", "LIBRARY", "OK", now},
		{"contract-frontend", "cat-2", "FRONTEND", "OK", now},
		{"contract-service", "cat-3", "SERVICE", "OK", now},
		{"old-service", "cat-3", "SERVICE", "ABSENT", now.Add(-time.Hour)},
		{"dead-service", "cat-dead", "SERVICE", "ABSENT", now.Add(-time.Hour)},
		{"qits-qits", "cat-wrapper", "PROJECT", "OK", now},
	}
	for _, r := range repos {
		_, err := pool.Exec(ctx, `
			INSERT INTO mt_repository (name, catalog_id, archetype, status, last_scan_at, dependency_bumps)
			VALUES ($1, $2, $3, $4, $5, true)
		`, r.name, r.catID, r.arch, r.status, r.scanned)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Publish @qits/contract-ui from contract-ui-jslib (and an old artifact under cat-1)
	artLib := ids.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'npm', '@qits/contract-ui', '2026.1217.1', 'cat-1', $2, 'INGESTED')
	`, artLib, now)
	if err != nil {
		t.Fatal(err)
	}

	// Pins:
	// - contract-frontend -> @qits/contract-ui
	// - contract-service -> gitlink contract-frontend
	// - qits-qits -> gitlink contract-ui-jslib, gitlink contract-frontend
	// - dead-service -> @qits/contract-ui
	// - cycle edge: contract-ui-jslib -> gitlink contract-service (back to root!)
	pins := []struct {
		repo, eco, name string
	}{
		{"contract-frontend", "npm", "@qits/contract-ui"},
		{"contract-service", "gitlink", "contract-frontend"},
		{"qits-qits", "gitlink", "contract-ui-jslib"},
		{"qits-qits", "gitlink", "contract-frontend"},
		{"dead-service", "npm", "@qits/contract-ui"},
		{"contract-ui-jslib", "gitlink", "contract-service"},
	}
	for _, p := range pins {
		_, err := pool.Exec(ctx, `
			INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			VALUES ($1, $2, 'package.json', $3, $4, '1.0.0', 'INTERNAL', 'dep')
		`, ids.New(), p.repo, p.eco, p.name)
		if err != nil {
			t.Fatal(err)
		}
	}

	if err := svc.RefreshEdges(ctx); err != nil {
		t.Fatalf("RefreshEdges: %v", err)
	}

	// Ask by catalog id ("cat-1") — should resolve to contract-ui-jslib
	closure, err := svc.Downstream(ctx, "cat-1")
	if err != nil {
		t.Fatalf("Downstream: %v", err)
	}
	if closure.Repository != "contract-ui-jslib" {
		t.Fatalf("expected root contract-ui-jslib, got %q", closure.Repository)
	}
	if closure.CatalogID == nil || *closure.CatalogID != "cat-1" {
		t.Fatalf("expected catalogId cat-1, got %v", closure.CatalogID)
	}
	if len(closure.Downstream) != 2 {
		t.Fatalf("expected 2 downstream repos, got %d: %+v", len(closure.Downstream), closure.Downstream)
	}
	if closure.Downstream[0].Repository != "contract-frontend" || closure.Downstream[0].Depth != 1 ||
		len(closure.Downstream[0].Via) != 1 || closure.Downstream[0].Via[0] != "contract-ui-jslib" {
		t.Errorf("unexpected depth-1 entry: %+v", closure.Downstream[0])
	}
	if closure.Downstream[1].Repository != "contract-service" || closure.Downstream[1].Depth != 2 ||
		len(closure.Downstream[1].Via) != 1 || closure.Downstream[1].Via[0] != "contract-frontend" {
		t.Errorf("unexpected depth-2 entry: %+v", closure.Downstream[1])
	}
}

// insertEdges writes the dependency graph itself: each pair is upstream, downstream.
func insertEdges(t *testing.T, pool *db.Pool, edges ...[2]string) {
	t.Helper()
	for _, e := range edges {
		if _, err := pool.Exec(context.Background(), `
			INSERT INTO mt_dependency_edge (upstream_repository, downstream_repository, source)
			VALUES ($1, $2, 'pin')`, e[0], e[1]); err != nil {
			t.Fatal(err)
		}
	}
}

func closureLines(c graph.DownstreamClosure) string {
	var b strings.Builder
	for _, e := range c.Downstream {
		fmt.Fprintf(&b, "%d %s<%s\n", e.Depth, e.Repository, strings.Join(e.Via, ","))
	}
	return b.String()
}

// qits-4744: a chain longer than ten is followed to its end, and nothing is missing,
// so nothing is said about it.
func TestDownstreamIsCompleteAtAnyDepth(t *testing.T) {
	pool := testkit.OpenDB(t)
	var buf bytes.Buffer
	svc := graph.Service{Q: store.New(pool), Log: slog.New(slog.NewTextHandler(&buf, nil))}

	var want strings.Builder
	for i := 1; i <= 25; i++ {
		insertEdges(t, pool, [2]string{fmt.Sprintf("r%02d", i-1), fmt.Sprintf("r%02d", i)})
		fmt.Fprintf(&want, "%d r%02d<r%02d\n", i, i, i-1)
	}
	for _, root := range []string{"r00", "r15"} { // r15 ends exactly at depth 10
		c, err := svc.Downstream(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		if root == "r00" && closureLines(c) != want.String() {
			t.Errorf("closure of r00:\n%s", closureLines(c))
		}
		if root == "r15" && len(c.Downstream) != 10 {
			t.Errorf("closure of r15:\n%s", closureLines(c))
		}
		if c.Truncated || buf.Len() != 0 {
			t.Errorf("%s: a complete closure is reported as cut: truncated=%v log=%q", root, c.Truncated, buf.String())
		}
	}
}

// A cycle ends the walk, also one through the root, and a repository keeps its
// shortest depth and only the upstreams at that depth.
func TestDownstreamEndsWithCycles(t *testing.T) {
	pool := testkit.OpenDB(t)
	svc := graph.Service{Q: store.New(pool)}
	insertEdges(t, pool,
		[2]string{"root", "a"}, [2]string{"root", "b"},
		[2]string{"a", "c"}, [2]string{"b", "c"},
		[2]string{"c", "d"}, [2]string{"d", "a"}, // a cycle beside the root
		[2]string{"a", "b"},    // a longer way to b
		[2]string{"d", "root"}, // and one through it
		[2]string{"d", "e"}, [2]string{"e", "e"},
	)
	c, err := svc.Downstream(context.Background(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := closureLines(c), "1 a<root\n1 b<root\n2 c<a,b\n3 d<c\n4 e<d\n"; got != want {
		t.Errorf("closure:\n%swant:\n%s", got, want)
	}
}

// Only the bound on repositories cuts the closure: the answer says so, and so does a
// warning. The entries kept are the nearest, by name.
func TestDownstreamSaysThatItIsCut(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	var buf bytes.Buffer
	svc := graph.Service{Q: store.New(pool), Log: slog.New(slog.NewTextHandler(&buf, nil))}
	insertEdges(t, pool,
		[2]string{"root", "z"}, [2]string{"z", "b"}, [2]string{"z", "a"}, [2]string{"a", "deep"})

	c, err := svc.DownstreamBounded(ctx, "root", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := closureLines(c), "1 z<root\n2 a<z\n"; got != want || !c.Truncated {
		t.Errorf("cut closure: truncated=%v\n%s", c.Truncated, got)
	}
	if raw, _ := json.Marshal(c); !strings.Contains(string(raw), `"truncated":true`) {
		t.Errorf("the answer does not say that it is cut: %s", raw)
	}
	if !strings.Contains(buf.String(), "repository bound") {
		t.Errorf("expected repository bound WARN log, got %q", buf.String())
	}

	// Exactly as many as the bound allows is complete.
	buf.Reset()
	c, err = svc.DownstreamBounded(ctx, "root", 4)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(c)
	if len(c.Downstream) != 4 || strings.Contains(string(raw), "truncated") || buf.Len() != 0 {
		t.Errorf("a closure at the bound: log=%q answer=%s", buf.String(), raw)
	}
}

func TestDependentsSummaryAndTransitivesInPostgres(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc := graph.Service{Q: store.New(pool)}

	// Seed core library + consumer service with SBOM graph:
	// root -> directA (direct=true) -> transX (version 1.0.0, behind latest 2.0.0)
	// root -> directB (direct=true) -> transX (same transitive, directA wins alphabetically!)
	// root -> transRoot (direct=false, parent=NULL -> via must be nil!)
	// root -> directA -> pinnedTrans (in mt_pin -> excluded from transitives!)
	_, err := pool.Exec(ctx, `
		INSERT INTO mt_repository (name, status, dependency_bumps) VALUES
			('core-lib', 'OK', true),
			('app-svc', 'OK', true)
	`)
	if err != nil {
		t.Fatal(err)
	}
	coreArt := ids.New()
	appOld := ids.New()
	appNew := ids.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status) VALUES
			($1, 'maven', 'eu.wohlben.qits:core', '2026.1217.2', 'core-lib', $4, 'INGESTED'),
			($2, 'docker', 'qits/app-svc', '2026.1216.1', 'app-svc', $5, 'INGESTED'),
			($3, 'docker', 'qits/app-svc', '2026.1217.1', 'app-svc', $4, 'INGESTED')
	`, coreArt, appOld, appNew, now, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_latest (id, ecosystem, name, latest, checked_at) VALUES
			($1, 'maven', 'eu.wohlben.qits:core', '2026.1217.2', $3),
			($2, 'maven', 'org.example:trans-x', '2.0.0', $3)
	`, ids.New(), ids.New(), now)
	if err != nil {
		t.Fatal(err)
	}

	cOldCore := ids.New()
	cDirectA := ids.New()
	cDirectB := ids.New()
	cTransX := ids.New()
	cTransRoot := ids.New()
	cPinned := ids.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct) VALUES
			($1, $7, 'maven', 'eu.wohlben.qits:core', '2026.1217.1', true),
			($2, $8, 'maven', 'eu.wohlben.qits:core', '2026.1217.1', true),
			($3, $8, 'maven', 'org.z:direct-b', '1.0.0', true),
			($4, $8, 'maven', 'org.example:trans-x', '1.0.0', false),
			($5, $8, 'maven', 'org.example:root-child', '1.0.0', false),
			($6, $8, 'maven', 'org.example:already-pinned', '1.0.0', false)
	`, cOldCore, cDirectA, cDirectB, cTransX, cTransRoot, cPinned, appOld, appNew)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_artifact_edge (id, artifact_id, parent_component_id, child_component_id) VALUES
			($1, $6, $7, $8),
			($2, $6, $9, $8),
			($3, $6, NULL, $10),
			($4, $6, $7, $11),
			($5, $6, $8, $7)
	`, ids.New(), ids.New(), ids.New(), ids.New(), ids.New(), appNew, cDirectA, cTransX, cDirectB, cTransRoot, cPinned)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, 'app-svc', 'pom.xml', 'maven', 'org.example:already-pinned', '1.0.0', 'EXTERNAL', 'dep')
	`, ids.New())
	if err != nil {
		t.Fatal(err)
	}

	if err := svc.RefreshSummary(ctx); err != nil {
		t.Fatalf("RefreshSummary: %v", err)
	}

	// Dependents newest vs all
	newest, err := svc.Dependents(ctx, "maven", "eu.wohlben.qits:core", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(newest.Dependents) != 1 || newest.Dependents[0].ArtifactVersion != "2026.1217.1" {
		t.Fatalf("expected 1 newest dependent at 2026.1217.1, got %+v", newest.Dependents)
	}
	all, err := svc.Dependents(ctx, "maven", "eu.wohlben.qits:core", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Dependents) != 2 {
		t.Fatalf("expected 2 all dependents, got %d", len(all.Dependents))
	}

	// Artifacts summary (1 dependent, 1 behind because 2026.1217.1 < 2026.1217.2)
	arts, err := svc.Artifacts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var foundCore *graph.Artifact
	for i := range arts {
		if arts[i].Name == "eu.wohlben.qits:core" {
			foundCore = &arts[i]
		}
	}
	if foundCore == nil || foundCore.DependentCount != 1 || foundCore.BehindCount != 1 {
		t.Fatalf("expected core summary dependent=1 behind=1, got %+v", foundCore)
	}

	// Transitives with cycle, via, root-child, pinned exclusion, and behind
	trans, err := svc.Transitives(ctx, "app-svc")
	if err != nil {
		t.Fatal(err)
	}
	if len(trans) != 2 {
		t.Fatalf("expected 2 transitives (pinned excluded), got %d: %+v", len(trans), trans)
	}
	// Ordered by name: org.example:root-child then org.example:trans-x
	if *trans[0].Name != "org.example:root-child" || trans[0].Via != nil || trans[0].Behind {
		t.Errorf("unexpected root-child transitive: %+v", trans[0])
	}
	if *trans[1].Name != "org.example:trans-x" || trans[1].Via == nil || *trans[1].Via != "eu.wohlben.qits:core" || !trans[1].Behind {
		t.Errorf("unexpected trans-x transitive: %+v", trans[1])
	}
}

func TestArchiveBlockersAndRepositoryDependents(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc := graph.Service{Q: store.New(pool)}

	_, err := pool.Exec(ctx, `
		INSERT INTO mt_repository (name, catalog_id, archetype, status, last_scan_at, dependency_bumps) VALUES
			('contract-provider-service', 'cat-prov', 'SERVICE', 'OK', $1, true),
			('contract-consumer-service', 'cat-cons', 'SERVICE', 'OK', $1, true),
			('contract-pinner-service', 'cat-pin', 'SERVICE', 'OK', $1, true),
			('archived-consumer', 'cat-arch', 'SERVICE', 'ARCHIVED', $1, true),
			('qits-qits', 'cat-wrap', 'PROJECT', 'OK', $1, true)
	`, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'maven', 'eu.wohlben.qits:contract-provider-client', '2026.1217.1', 'contract-provider-service', $2, 'INGESTED')
	`, ids.New(), now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES
			($1, 'contract-consumer-service', 'contract-provider-service'),
			($2, 'archived-consumer', 'contract-provider-service')
	`, ids.New(), ids.New())
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location) VALUES
			($1, 'contract-consumer-service', 'pom.xml', 'maven', 'eu.wohlben.qits:contract-provider-client', '2026.1217.1', 'INTERNAL', 'dep'),
			($2, 'contract-pinner-service', 'pom.xml', 'maven', 'eu.wohlben.qits:contract-provider-client', '2026.1217.1', 'INTERNAL', 'dep'),
			($3, 'archived-consumer', 'pom.xml', 'maven', 'eu.wohlben.qits:contract-provider-client', '2026.1217.1', 'INTERNAL', 'dep'),
			($4, 'qits-qits', 'sub', 'gitlink', 'contract-provider-service', 'abc', 'INTERNAL', 'submodule:sub')
	`, ids.New(), ids.New(), ids.New(), ids.New())
	if err != nil {
		t.Fatal(err)
	}

	// Lookup by catalog id -> resolves to contract-provider-service
	blockers, err := svc.ArchiveBlockers(ctx, "cat-prov")
	if err != nil {
		t.Fatal(err)
	}
	if blockers.Repository != "contract-provider-service" || !blockers.Blocked || len(blockers.Blockers) != 2 {
		t.Fatalf("unexpected archive blockers: %+v", blockers)
	}
	if blockers.Blockers[0].Repository != "contract-consumer-service" || !blockers.Blockers[0].Pacts || len(blockers.Blockers[0].Pins) != 1 {
		t.Errorf("unexpected blocker[0]: %+v", blockers.Blockers[0])
	}
	if blockers.Blockers[1].Repository != "contract-pinner-service" || blockers.Blockers[1].Pacts || len(blockers.Blockers[1].Pins) != 1 {
		t.Errorf("unexpected blocker[1]: %+v", blockers.Blockers[1])
	}

	// RepositoryDependents returns the published client artifact
	repDeps, err := svc.RepositoryDependents(ctx, "contract-provider-service")
	if err != nil {
		t.Fatal(err)
	}
	if repDeps.Repository != "contract-provider-service" || len(repDeps.Artifacts) != 1 || repDeps.Artifacts[0].Name != "eu.wohlben.qits:contract-provider-client" {
		t.Fatalf("unexpected repository dependents: %+v", repDeps)
	}
}

func TestArchiveBlockersTransferredCoordinate(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 19, 0, 0, 0, time.UTC)
	older := now.Add(-24 * time.Hour)
	svc := graph.Service{Q: store.New(pool)}

	_, err := pool.Exec(ctx, `
		INSERT INTO mt_repository (name, catalog_id, archetype, status, last_scan_at, dependency_bumps) VALUES
			('legacy-service', 'cat-legacy', 'SERVICE', 'OK', $1, true),
			('replacement-goservice', 'cat-repl', 'SERVICE', 'OK', $1, true),
			('maven-consumer', 'cat-mcons', 'SERVICE', 'OK', $1, true),
			('go-consumer', 'cat-gcons', 'SERVICE', 'OK', $1, true)
	`, now)
	if err != nil {
		t.Fatal(err)
	}

	// Legacy Java repo published earlier versions; Go replacement took over both coordinates later.
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status) VALUES
			($1, 'maven', 'eu.wohlben.qits:widget-golden-masters', '2026.1210.100000', 'legacy-service', $5, 'INGESTED'),
			($2, 'go', 'qits.wohlben.eu/widget-golden-masters', '2026.1210.100000', 'legacy-service', $5, 'INGESTED'),
			($3, 'maven', 'eu.wohlben.qits:widget-golden-masters', '2026.1217.184118', 'replacement-goservice', $6, 'INGESTED'),
			($4, 'go', 'qits.wohlben.eu/widget-golden-masters', '2026.1217.184118', 'replacement-goservice', $6, 'INGESTED')
	`, ids.New(), ids.New(), ids.New(), ids.New(), older, now)
	if err != nil {
		t.Fatal(err)
	}

	mavenPinID := ids.New()
	goPinID := ids.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location) VALUES
			($1, 'maven-consumer', 'pom.xml', 'maven', 'eu.wohlben.qits:widget-golden-masters', '2026.1210.100000', 'INTERNAL', 'dep'),
			($2, 'go-consumer', 'go.mod', 'go', 'qits.wohlben.eu/widget-golden-masters', 'v0.20261210.100000', 'INTERNAL', 'require')
	`, mavenPinID, goPinID)
	if err != nil {
		t.Fatal(err)
	}

	// (a) Archiving legacy-service is still blocked while consumers pin versions published by legacy-service.
	legacyBlockers, err := svc.ArchiveBlockers(ctx, "legacy-service")
	if err != nil {
		t.Fatal(err)
	}
	if !legacyBlockers.Blocked || len(legacyBlockers.Blockers) != 2 {
		t.Fatalf("expected legacy-service blocked by 2 consumers on old versions, got %+v", legacyBlockers)
	}
	if legacyBlockers.Blockers[0].Repository != "go-consumer" || len(legacyBlockers.Blockers[0].Pins) != 1 || legacyBlockers.Blockers[0].Pins[0] != "qits.wohlben.eu/widget-golden-masters" {
		t.Errorf("unexpected legacy blocker[0]: %+v", legacyBlockers.Blockers[0])
	}
	if legacyBlockers.Blockers[1].Repository != "maven-consumer" || len(legacyBlockers.Blockers[1].Pins) != 1 || legacyBlockers.Blockers[1].Pins[0] != "eu.wohlben.qits:widget-golden-masters" {
		t.Errorf("unexpected legacy blocker[1]: %+v", legacyBlockers.Blockers[1])
	}

	// (c) Archiving replacement-goservice (current latest publisher) is blocked for any pin of its coordinates,
	// even while consumers still pin older versions.
	replBlockers, err := svc.ArchiveBlockers(ctx, "replacement-goservice")
	if err != nil {
		t.Fatal(err)
	}
	if !replBlockers.Blocked || len(replBlockers.Blockers) != 2 {
		t.Fatalf("expected replacement-goservice blocked by 2 consumers, got %+v", replBlockers)
	}

	// (b) Once consumers bump to versions published by replacement-goservice, legacy-service is unblocked.
	_, err = pool.Exec(ctx, `UPDATE mt_pin SET version = '2026.1217.184118' WHERE id = $1`, mavenPinID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `UPDATE mt_pin SET version = 'v0.20261217.184118' WHERE id = $1`, goPinID)
	if err != nil {
		t.Fatal(err)
	}

	legacyBlockers, err = svc.ArchiveBlockers(ctx, "legacy-service")
	if err != nil {
		t.Fatal(err)
	}
	if legacyBlockers.Blocked || len(legacyBlockers.Blockers) != 0 {
		t.Fatalf("expected legacy-service unblocked after consumers moved to replacement versions, got %+v", legacyBlockers)
	}

	// replacement-goservice remains blocked because it is the current owner of both coordinates.
	replBlockers, err = svc.ArchiveBlockers(ctx, "replacement-goservice")
	if err != nil {
		t.Fatal(err)
	}
	if !replBlockers.Blocked || len(replBlockers.Blockers) != 2 {
		t.Fatalf("expected replacement-goservice still blocked by 2 consumers, got %+v", replBlockers)
	}
}

// TestArchiveBlockersIgnorePactsAProviderNameAnotherLiveRepositoryServes: a
// pact edge whose provider name another live repository serves
// (contracts.provider / contracts.former-providers) does not block archiving the
// retired repository; one no live repository serves still does (qits-4195).
func TestArchiveBlockersIgnorePactsAProviderNameAnotherLiveRepositoryServes(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	svc := graph.Service{Q: store.New(pool)}

	_, err := pool.Exec(ctx, `
		INSERT INTO mt_repository (name, catalog_id, archetype, status, last_scan_at, dependency_bumps) VALUES
			('idp-service', 'cat-idp-java', 'SERVICE', 'OK', $1, true),
			('idp-goservice', 'cat-idp-go', 'SERVICE', 'OK', $1, true),
			('projects-service', 'cat-proj-java', 'SERVICE', 'OK', $1, true),
			('projects-goservice', 'cat-proj-go', 'SERVICE', 'OK', $1, true),
			('lonely-service', 'cat-lonely', 'SERVICE', 'OK', $1, true),
			('gone-goservice', 'cat-gone', 'SERVICE', 'ARCHIVED', $1, true),
			('consumer-a', 'cat-a', 'SERVICE', 'OK', $1, true),
			('consumer-b', 'cat-b', 'SERVICE', 'OK', $1, true)
	`, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES
			($1, 'consumer-a', 'idp-service'),
			($2, 'consumer-b', 'idp-service'),
			($3, 'consumer-a', 'projects-service'),
			($4, 'consumer-a', 'lonely-service'),
			($5, 'consumer-b', 'lonely-service')
	`, ids.New(), ids.New(), ids.New(), ids.New(), ids.New())
	if err != nil {
		t.Fatal(err)
	}
	// idp-goservice keeps provider: idp-service; projects-goservice lists
	// former-providers: [projects-service]; the retired repositories claim
	// themselves; the only other claimant of lonely-service is archived.
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_provider_claim (id, repository, provider_name) VALUES
			($1, 'idp-service', 'idp-service'),
			($2, 'idp-goservice', 'idp-service'),
			($3, 'projects-service', 'projects-service'),
			($4, 'projects-goservice', 'projects-goservice'),
			($5, 'projects-goservice', 'projects-service'),
			($6, 'lonely-service', 'lonely-service'),
			($7, 'gone-goservice', 'lonely-service')
	`, ids.New(), ids.New(), ids.New(), ids.New(), ids.New(), ids.New(), ids.New())
	if err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{"idp-service", "cat-idp-java", "projects-service"} {
		got, err := svc.ArchiveBlockers(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		if got.Blocked || len(got.Blockers) != 0 {
			t.Errorf("%s: expected no pact blockers while a live repository serves its provider name, got %+v", target, got)
		}
	}

	lonely, err := svc.ArchiveBlockers(ctx, "lonely-service")
	if err != nil {
		t.Fatal(err)
	}
	if !lonely.Blocked || len(lonely.Blockers) != 2 || !lonely.Blockers[0].Pacts || !lonely.Blockers[1].Pacts {
		t.Fatalf("lonely-service: expected 2 pact blockers (its only other claimant is archived), got %+v", lonely)
	}

	// Once idp-goservice is archived, nobody else serves idp-service: the pacts block again.
	if _, err := pool.Exec(ctx, `UPDATE mt_repository SET status = 'ARCHIVED' WHERE name = 'idp-goservice'`); err != nil {
		t.Fatal(err)
	}
	idp, err := svc.ArchiveBlockers(ctx, "idp-service")
	if err != nil {
		t.Fatal(err)
	}
	if !idp.Blocked || len(idp.Blockers) != 2 {
		t.Fatalf("idp-service: expected 2 pact blockers once its claimant is archived, got %+v", idp)
	}
}

package scan_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

type catalog struct {
	entries []scan.CatalogEntry
	err     error
}

func (c catalog) ListRepositories(context.Context) ([]scan.CatalogEntry, error) {
	return c.entries, c.err
}

// projects answers each project's id by its slug, as qits-projects does.
type projects map[string]string

func (p projects) ProjectIDsBySlug(context.Context) (map[string]string, error) {
	if p == nil {
		return nil, errors.New("qits-projects answered 503")
	}
	return p, nil
}

// qitsProject is the one project of most tests, its id spelled as its slug.
var qitsProject = projects{"qits": "qits"}

// emptyRepos answers every repository with one commit and an empty tree.
type emptyRepos struct{}

func (emptyRepos) HeadSha(context.Context, string, string, string) (string, error) {
	return "abc123", nil
}
func (emptyRepos) ListTree(context.Context, string, string, string) ([]scan.TreeEntry, error) {
	return nil, nil
}
func (emptyRepos) ReadBlob(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}
func (emptyRepos) Contains(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

// blobRepos answers every repository with one commit and the given files.
type blobRepos struct{ files map[string]string }

func (blobRepos) HeadSha(context.Context, string, string, string) (string, error) {
	return "abc123", nil
}
func (b blobRepos) ListTree(context.Context, string, string, string) ([]scan.TreeEntry, error) {
	var out []scan.TreeEntry
	for p := range b.files {
		out = append(out, scan.TreeEntry{Path: p, Type: "blob"})
	}
	return out, nil
}
func (b blobRepos) ReadBlob(_ context.Context, _, _, _, p string) (string, bool, error) {
	c, ok := b.files[p]
	return c, ok, nil
}
func (blobRepos) Contains(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

// seeded is a row before the scan: its status and whether it has a pin and a group.
type seeded struct {
	name, project, archetype, status string
}

func seed(t *testing.T, pool *db.Pool, rows []seeded) {
	t.Helper()
	ctx := context.Background()
	for _, r := range rows {
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_repository (name, project, catalog_id, archetype, status, message, dependency_bumps)
			VALUES ($1, $2, $3, $4, $5, 'before', true)`, r.name, r.project, "cat-"+r.name, r.archetype, r.status); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			VALUES ($1, $2, 'pom.xml', 'maven', 'eu.wohlben:lib', '1.0.0', 'INTERNAL', 'dep')`, ids.New(), r.name); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_group (id, repository, name, ordinal, patterns, source)
			VALUES ($1, $2, 'configured', 0, '[]', 'CONFIGURED')`, ids.New(), r.name); err != nil {
			t.Fatal(err)
		}
	}
}

type state struct {
	status, message string
	pins, groups    int
}

func read(t *testing.T, pool *db.Pool, name string) state {
	t.Helper()
	ctx := context.Background()
	var s state
	var msg *string
	if err := pool.QueryRow(ctx, `SELECT status, message FROM mt_repository WHERE name = $1`, name).Scan(&s.status, &msg); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if msg != nil {
		s.message = *msg
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mt_pin WHERE repository = $1`, name).Scan(&s.pins)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mt_group WHERE repository = $1`, name).Scan(&s.groups)
	return s
}

// runScan requests a scan and runs it to the end, in this goroutine.
func runScan(t *testing.T, pool *db.Pool, cat scan.CatalogReader, onlyRepo string) {
	t.Helper()
	q := store.New(pool)
	now := func(_ string, fn func(context.Context)) { fn(context.Background()) }
	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: cat, GitHost: emptyRepos{}, Submit: now}
	if _, err := svc.Request(context.Background(), "INTERNAL", onlyRepo, "MANUAL"); err != nil {
		t.Fatal(err)
	}
}

func listed(names ...string) []scan.CatalogEntry {
	out := make([]scan.CatalogEntry, 0, len(names))
	for _, n := range names {
		out = append(out, scan.CatalogEntry{Name: n, ProjectSlug: "qits", CatalogID: "cat-" + n, Archetype: "SERVICE", MainBranch: "main", Declared: true})
	}
	return out
}

func TestFullScanMarksUnlistedRowsAbsent(t *testing.T) {
	pool := testkit.OpenDB(t)
	seed(t, pool, []seeded{
		{"qits-live-service", "qits", "SERVICE", "OK"},
		{"qits-maintenance-service", "qits", "SERVICE", "OK"},
		{"qits-gone-unreachable", "qits", "SERVICE", "UNREACHABLE"},
		{"qits-retired-archived", "qits", "SERVICE", "ARCHIVED"},
		{"qits-retired-undeclared", "qits", "SERVICE", "UNDECLARED"},
		{"qits-retired-absent", "qits", "SERVICE", "ABSENT"},
		{"other-project-service", "other", "SERVICE", "OK"},
		{"other-qits", "other", "PROJECT", "OK"},
	})

	runScan(t, pool, catalog{entries: listed("qits-live-service", "other-project-service", "other-qits")}, "")

	for _, name := range []string{"qits-maintenance-service", "qits-gone-unreachable"} {
		if got := read(t, pool, name); got != (state{"ABSENT", "the catalog no longer lists this repository", 0, 0}) {
			t.Errorf("%s: %+v, want ABSENT with no pins or groups", name, got)
		}
	}
	for _, name := range []string{"qits-retired-archived", "qits-retired-undeclared", "qits-retired-absent"} {
		got := read(t, pool, name)
		if got.message != "before" || got.pins != 1 || got.groups != 1 {
			t.Errorf("%s: %+v, want the row untouched", name, got)
		}
	}
	for _, name := range []string{"qits-live-service", "other-project-service", "other-qits"} {
		if got := read(t, pool, name); got.status != "OK" {
			t.Errorf("%s: %+v, want OK", name, got)
		}
	}
}

func TestScanOfOneRepositoryMarksNothingAbsent(t *testing.T) {
	pool := testkit.OpenDB(t)
	seed(t, pool, []seeded{
		{"qits-live-service", "qits", "SERVICE", "OK"},
		{"qits-maintenance-service", "qits", "SERVICE", "OK"},
	})

	runScan(t, pool, catalog{entries: listed("qits-live-service")}, "qits-live-service")

	if got := read(t, pool, "qits-maintenance-service"); got != (state{"OK", "before", 1, 1}) {
		t.Errorf("qits-maintenance-service: %+v, want the row untouched", got)
	}
}

func TestFailedOrEmptyCatalogMarksNothingAbsent(t *testing.T) {
	for name, cat := range map[string]catalog{
		"failed": {err: errors.New("githost catalog answered 503")},
		"empty":  {entries: []scan.CatalogEntry{}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			seed(t, pool, []seeded{{"qits-maintenance-service", "qits", "SERVICE", "OK"}})

			runScan(t, pool, cat, "")

			if got := read(t, pool, "qits-maintenance-service"); got != (state{"OK", "before", 1, 1}) {
				t.Errorf("qits-maintenance-service: %+v, want the row untouched", got)
			}
		})
	}
}

func pom(props, deps string) string {
	return `<project><properties>` + props + `</properties><dependencies>` + deps + `</dependencies></project>`
}

func dep(version string) string {
	return `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-x-golden-masters</artifactId><version>` + version + `</version></dependency>`
}

type pinRow struct{ path, location string }

// scanPins scans one repository holding the given files and returns its maven pins.
func scanPins(t *testing.T, files map[string]string) []pinRow {
	t.Helper()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	now := func(_ string, fn func(context.Context)) { fn(context.Background()) }
	svc := scan.Service{
		Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: catalog{entries: listed("qits-x-service")},
		GitHost:   blobRepos{files: files},
		Ownership: manifest.OwnershipRules{MavenGroups: []string{"eu.wohlben.qits"}},
		Submit:    now,
	}
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(context.Background(),
		`SELECT manifest_path, location FROM mt_pin WHERE repository = 'qits-x-service' AND ecosystem = 'maven' ORDER BY manifest_path, location`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []pinRow
	for rows.Next() {
		var r pinRow
		if err := rows.Scan(&r.path, &r.location); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestPropertyPinNamesThePomThatDefinesTheProperty(t *testing.T) {
	prop := "qits.x-golden-masters.version"
	root := pom("<"+prop+">1</"+prop+">", "")

	got := scanPins(t, map[string]string{"pom.xml": root, "a/pom.xml": pom("", dep("${"+prop+"}"))})
	if want := []pinRow{{"pom.xml", "property:" + prop}}; !reflect.DeepEqual(got, want) {
		t.Errorf("inherited from the root: %v, want %v", got, want)
	}

	got = scanPins(t, map[string]string{"pom.xml": root, "a/pom.xml": pom("<"+prop+">2</"+prop+">", dep("${"+prop+"}"))})
	if want := []pinRow{{"a/pom.xml", "property:" + prop}}; !reflect.DeepEqual(got, want) {
		t.Errorf("defined by the child: %v, want %v", got, want)
	}

	got = scanPins(t, map[string]string{"pom.xml": root, "a/pom.xml": pom("", dep("3"))})
	if want := []pinRow{{"a/pom.xml", "dependency:eu.wohlben.qits:qits-x-golden-masters"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("literal version: %v, want %v", got, want)
	}
}

func TestTwoChildrenReadingOneRootPropertyYieldOnePin(t *testing.T) {
	prop := "qits.x-golden-masters.version"
	got := scanPins(t, map[string]string{
		"pom.xml":   pom("<"+prop+">1</"+prop+">", ""),
		"a/pom.xml": pom("", dep("${"+prop+"}")),
		"b/pom.xml": pom("", dep("${"+prop+"}")),
	})
	if want := []pinRow{{"pom.xml", "property:" + prop}}; !reflect.DeepEqual(got, want) {
		t.Errorf("pins: %v, want one at pom.xml", got)
	}
}

// dockerPins scans one repository holding the given files and returns its docker pins.
func dockerPins(t *testing.T, pool *db.Pool, files map[string]string, run func(scan.Service) error) []pinRow {
	t.Helper()
	q := store.New(pool)
	now := func(_ string, fn func(context.Context)) { fn(context.Background()) }
	svc := scan.Service{
		Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: catalog{entries: listed("qits-x-service")},
		GitHost:   blobRepos{files: files},
		Ownership: manifest.OwnershipRules{ImagePrefixes: []string{"qits/"}, MavenGroups: []string{"eu.wohlben.qits"}},
		Submit:    now,
	}
	if err := run(svc); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(context.Background(),
		`SELECT manifest_path, location FROM mt_pin WHERE repository = 'qits-x-service' ORDER BY manifest_path, location`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []pinRow
	for rows.Next() {
		var r pinRow
		if err := rows.Scan(&r.path, &r.location); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

const argBase = "ARG WORKSPACE_BASE=registry.qits.${QITS_DOMAIN}/qits/workspace-base:2026.1208.72342\nFROM ${WORKSPACE_BASE}\n"

func TestTestTreesAndVendoredCodeHoldNoManifests(t *testing.T) {
	got := dockerPins(t, testkit.OpenDB(t), map[string]string{
		"docker/Dockerfile": argBase,
		"src/test/resources/estate/qits-agents-daemon/files/docker/Dockerfile.fixture": argBase,
		"cli/src/test/resources/reactor/pom.xml":                                       pom("", dep("1")),
		"internal/x/testdata/Dockerfile":                                               argBase,
		"vendor/example.com/m/Dockerfile":                                              argBase,
		"web/node_modules/x/package.json":                                              `{"dependencies":{"@qits/x":"1.0.0"}}`,
	}, func(s scan.Service) error {
		_, err := s.Request(context.Background(), "INTERNAL", "", "MANUAL")
		return err
	})
	if want := []pinRow{{"docker/Dockerfile", "arg:WORKSPACE_BASE"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("pins: %v, want only the repository's own Dockerfile", got)
	}
}

func TestReadsNameDotDockerfileManifests(t *testing.T) {
	got := dockerPins(t, testkit.OpenDB(t), map[string]string{
		"release-tools.Dockerfile":                "ARG QITS_DOMAIN\nARG QITS_RELEASE_IMAGE=registry.qits.${QITS_DOMAIN}/qits/qits-release:2026.1217.155608\nFROM ${QITS_RELEASE_IMAGE} AS qits-release\n",
		"docker/Dockerfile":                       argBase,
		"docker/Dockerfile.projects":              argBase,
		"src/test/resources/x/fixture.Dockerfile": argBase,
	}, func(s scan.Service) error {
		_, err := s.Request(context.Background(), "INTERNAL", "", "MANUAL")
		return err
	})
	want := []pinRow{
		{"docker/Dockerfile", "arg:WORKSPACE_BASE"},
		{"docker/Dockerfile.projects", "arg:WORKSPACE_BASE"},
		{"release-tools.Dockerfile", "arg:QITS_RELEASE_IMAGE"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pins: %v, want %v", got, want)
	}
}

func TestIsDockerfile(t *testing.T) {
	for name, want := range map[string]bool{
		"Dockerfile":                   true,
		"Dockerfile.projects":          true,
		"release-tools.Dockerfile":     true,
		"Dockerfile.":                  false,
		".Dockerfile":                  false,
		"dockerfile":                   false,
		"Dockerfile_x":                 false,
		"SeedDockerfile.java":          false,
		"dockerfile_test.go":           false,
		"release-tools.Dockerfile.bak": false,
	} {
		if got := scan.IsDockerfile(name); got != want {
			t.Errorf("IsDockerfile(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestNotAManifest(t *testing.T) {
	for p, want := range map[string]bool{
		"Dockerfile":                            false,
		"docker/Dockerfile.projects":            false,
		"service/pom.xml":                       false,
		"test/pom.xml":                          false,
		"src/test":                              false,
		"src/main/resources/x/package.json":     false,
		"src/test/resources/x/Dockerfile":       true,
		"a/src/test/pom.xml":                    true,
		"internal/manifest/testdata/go.mod":     true,
		"vendor/golang.org/x/sys/go.mod":        true,
		"web/node_modules/@qits/x/package.json": true,
	} {
		if got := scan.NotAManifest(p); got != want {
			t.Errorf("NotAManifest(%q) = %v, want %v", p, got, want)
		}
	}
}

// A pin stored by an older parser keeps its location until a scan rewrites
// it, and the boot scan is that scan (qits-4066).
func TestBootScanRewritesAStalePinLocation(t *testing.T) {
	pool := testkit.OpenDB(t)
	seed(t, pool, []seeded{{name: "qits-x-service", project: "qits", archetype: "SERVICE", status: "OK"}})
	if _, err := pool.Exec(context.Background(), `
		UPDATE mt_pin SET manifest_path = 'docker/Dockerfile', ecosystem = 'docker', name = 'qits/workspace-base',
		       version = '2026.1208.72342', location = 'FROM:qits/workspace-base'
		 WHERE repository = 'qits-x-service'`); err != nil {
		t.Fatal(err)
	}
	got := dockerPins(t, pool, map[string]string{"docker/Dockerfile": argBase}, func(s scan.Service) error {
		_, err := s.RequestAtBoot(context.Background())
		return err
	})
	if want := []pinRow{{"docker/Dockerfile", "arg:WORKSPACE_BASE"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("pins after the boot scan: %v, want %v", got, want)
	}
	var trigger string
	if err := pool.QueryRow(context.Background(), `SELECT trigger FROM mt_scan`).Scan(&trigger); err != nil {
		t.Fatal(err)
	}
	if trigger != "BOOT" {
		t.Errorf("trigger %q, want BOOT", trigger)
	}
}

// TestScanStoresProviderClaims records the provider names a repository serves:
// contracts.provider (default: itself) and contracts.former-providers (qits-4195).
func TestScanStoresProviderClaims(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	q := store.New(pool)
	now := func(_ string, fn func(context.Context)) { fn(context.Background()) }
	scanWith := func(files map[string]string) []string {
		t.Helper()
		svc := scan.Service{
			Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: catalog{entries: listed("qits-x-goservice")},
			GitHost: blobRepos{files: files}, Submit: now,
		}
		if _, err := svc.Request(ctx, "INTERNAL", "", "MANUAL"); err != nil {
			t.Fatal(err)
		}
		rows, err := pool.Query(ctx, `SELECT provider_name FROM mt_provider_claim WHERE repository = 'qits-x-goservice' ORDER BY provider_name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}

	got := scanWith(map[string]string{".config/qits/release.yml": "contracts:\n  provider: qits-x-goservice\n  former-providers: [qits-x-service]\n"})
	if want := []string{"qits-x-goservice", "qits-x-service"}; !reflect.DeepEqual(got, want) {
		t.Errorf("claims = %v, want %v", got, want)
	}

	// Replaced wholesale on the next scan.
	got = scanWith(map[string]string{".config/qits/release.yml": "contracts:\n  provider: qits-x-service\n"})
	if want := []string{"qits-x-service"}; !reflect.DeepEqual(got, want) {
		t.Errorf("claims after rescan = %v, want %v", got, want)
	}

	got = scanWith(map[string]string{})
	if want := []string{"qits-x-goservice"}; !reflect.DeepEqual(got, want) {
		t.Errorf("claims without release.yml = %v, want %v", got, want)
	}
}

type containsRepos struct {
	headSha string
	answers map[string]struct {
		ok  bool
		err error
	}
	calls []string
}

func (c *containsRepos) HeadSha(context.Context, string, string, string) (string, error) {
	return c.headSha, nil
}
func (c *containsRepos) ListTree(context.Context, string, string, string) ([]scan.TreeEntry, error) {
	return nil, nil
}
func (c *containsRepos) ReadBlob(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}
func (c *containsRepos) Contains(_ context.Context, project, repo, commit, in string) (bool, error) {
	key := project + "/" + repo + ":" + commit + ":" + in
	c.calls = append(c.calls, key)
	ans, ok := c.answers[key]
	if !ok {
		return false, errors.New("unexpected contains call: " + key)
	}
	return ans.ok, ans.err
}

func TestScanMarksReleasesOnMain(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	q := store.New(pool)

	const (
		repo      = "qits-x-goservice"
		catalogID = "cat-x"
		headSha   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		ancestor  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		sideSha   = "cccccccccccccccccccccccccccccccccccccccc"
		errSha    = "dddddddddddddddddddddddddddddddddddddddd"
		doneSha   = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	)

	nowTime := time.Now().UTC()
	for _, r := range []struct {
		ver, sha string
		onMain   bool
	}{
		{"2026.1220.1", "  " + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" + " ", false}, // matches headSha via SameGitlinkSha
		{"2026.1220.2", ancestor, false},                                                // contained in headSha
		{"2026.1220.3", sideSha, false},                                                 // not contained
		{"2026.1220.4", errSha, false},                                                  // githost error -> fail closed
		{"2026.1220.5", doneSha, true},                                                  // already on_main -> skipped
	} {
		if _, err := q.UpsertRelease(ctx, store.UpsertReleaseParams{
			ID: ids.New().String(), Repository: repo, Version: r.ver, Sha: r.sha, OccurredAt: nowTime, OnMain: r.onMain,
		}); err != nil {
			t.Fatal(err)
		}
	}

	gh := &containsRepos{
		headSha: headSha,
		answers: map[string]struct {
			ok  bool
			err error
		}{
			"qits/" + repo + ":" + ancestor + ":" + headSha: {ok: true},
			"qits/" + repo + ":" + sideSha + ":" + headSha:  {ok: false},
			"qits/" + repo + ":" + errSha + ":" + headSha:   {err: errors.New("githost contains answered 404")},
		},
	}
	entry := scan.CatalogEntry{
		Name: repo, ProjectSlug: "qits", CatalogID: catalogID, Archetype: "SERVICE", MainBranch: "main", Declared: true,
	}
	syncSubmit := func(_ string, fn func(context.Context)) { fn(ctx) }
	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: catalog{entries: []scan.CatalogEntry{entry}}, GitHost: gh, Submit: syncSubmit}
	if _, err := svc.Request(ctx, "INTERNAL", repo, "MANUAL"); err != nil {
		t.Fatal(err)
	}

	rels, err := q.ListReleasesByRepository(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool, len(rels))
	for _, r := range rels {
		got[r.Version] = r.OnMain
	}
	want := map[string]bool{
		"2026.1220.1": true,
		"2026.1220.2": true,
		"2026.1220.3": false,
		"2026.1220.4": false,
		"2026.1220.5": true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("on_main after scan = %v, want %v", got, want)
	}
	if len(gh.calls) != 3 {
		t.Errorf("expected 3 Contains calls (skipping headSha match and already on_main), got %d: %v", len(gh.calls), gh.calls)
	}
}

// TestScanRecordsDeploymentFiles records each deployment file's application
// and memory limit, with the floor and opt-out maintenance.yml sets for it,
// replaced wholesale on the next scan (qits-3831).
func TestScanRecordsDeploymentFiles(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	q := store.New(pool)
	now := func(_ string, fn func(context.Context)) { fn(context.Background()) }
	scanWith := func(files map[string]string) []store.MtDeploymentFile {
		t.Helper()
		svc := scan.Service{
			Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: catalog{entries: listed("qits-x-oci")},
			GitHost: blobRepos{files: files}, Submit: now,
		}
		if _, err := svc.Request(ctx, "INTERNAL", "", "MANUAL"); err != nil {
			t.Fatal(err)
		}
		rows, err := q.ListDeploymentFiles(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}

	rows := scanWith(map[string]string{
		".config/qits/deployments.yml":         "memory: 256m\n",
		".config/qits/deployments.private.yml": "application: qits-x-private\nmemory: 1g\n",
		".config/qits/maintenance.yml":         "memory-limit:\n  floor: 192m\n  floors: { qits-x-private: 7x }\n",
		".config/qits/release.yml":             "archetype: oci\n",
	})
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want two deployment files", rows)
	}
	variant, main := rows[0], rows[1] // ordered by path: deployments.private.yml first
	if main.Path != ".config/qits/deployments.yml" || main.Application != "qits-x-oci" || str(main.Memory) != "256m" ||
		str(main.Floor) != "192m" || !main.MemoryLimitEnabled || main.Problem != nil || str(main.HeadSha) != "abc123" {
		t.Errorf("main file row = %+v", main)
	}
	if variant.Application != "qits-x-private" || str(variant.Memory) != "1g" || variant.Floor != nil ||
		variant.Problem == nil {
		t.Errorf("variant row = %+v, want its bad floor skipped with a problem", variant)
	}

	rows = scanWith(map[string]string{
		".config/qits/deployments.yml": "application: qits-x\n",
		".config/qits/maintenance.yml": "memory-limit: { enabled: false, reason: sized by hand }\n",
	})
	if len(rows) != 1 || rows[0].Application != "qits-x" || rows[0].Memory != nil || rows[0].MemoryLimitEnabled ||
		str(rows[0].MemoryLimitReason) != "sized by hand" {
		t.Errorf("rows after rescan = %+v", rows)
	}
}

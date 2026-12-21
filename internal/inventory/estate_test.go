package inventory_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

var (
	estateNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	errBoom   = errors.New("boom")
)

// failingDB fails exactly the sqlc query named fail and passes every other one
// through to the real database, so each error branch can be reached on its own.
type failingDB struct {
	store.DBTX
	fail string
}

func (f failingDB) hit(sql string) bool {
	return f.fail != "" && strings.Contains(sql, "-- name: "+f.fail+" ")
}

func (f failingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.hit(sql) {
		return pgconn.CommandTag{}, errBoom
	}
	return f.DBTX.Exec(ctx, sql, args...)
}

func (f failingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if f.hit(sql) {
		return nil, errBoom
	}
	return f.DBTX.Query(ctx, sql, args...)
}

func (f failingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.hit(sql) {
		return errRow{}
	}
	return f.DBTX.QueryRow(ctx, sql, args...)
}

type errRow struct{}

func (errRow) Scan(...any) error { return errBoom }

type fakeDeployed struct {
	byApp map[string][]string
	err   error
}

func (f fakeDeployed) ByApplication(context.Context) (map[string][]string, error) {
	return f.byApp, f.err
}

type fakeDeployedPacts struct {
	pins []inventory.DeployedPactPin
	err  error
	got  map[string][]string
}

func (f *fakeDeployedPacts) DeployedPactPins(_ context.Context, byApp map[string][]string) ([]inventory.DeployedPactPin, error) {
	f.got = byApp
	return f.pins, f.err
}

type fakeHealer struct {
	state   inventory.LedgerHealState
	retryAt time.Time
	asked   []string
}

func (f *fakeHealer) Request(project, repository, version string) inventory.LedgerHeal {
	f.asked = append(f.asked, project+"/"+repository+"@"+version)
	return inventory.LedgerHeal{State: f.state, RetryAt: f.retryAt}
}

func exec(t *testing.T, pool *db.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("seed %q: %v", sql, err)
	}
}

func id() string { return uuid.NewString() }

// seedEstate writes an estate that reaches every query of the inventory reads:
// pact adoptions, branches, gitlink and main pins, kept and retired releases,
// gitlink trees, carried images and daemons.
func seedEstate(t *testing.T, pool *db.Pool) {
	t.Helper()
	for _, r := range []struct{ name, status string }{
		{"prov", "OK"}, {"cons", "OK"}, {"old-repo", "ARCHIVED"},
	} {
		exec(t, pool, `INSERT INTO mt_repository (name, project, status, head_sha, last_scan_at) VALUES ($1, 'qits', $2, '1111111aaaaaaaa', $3)`,
			r.name, r.status, estateNow)
	}
	exec(t, pool, `INSERT INTO mt_group (id, repository, name, ordinal, patterns, source, kind) VALUES
		($1, 'prov', 'dependencies', 0, '[]', 'DEFAULT', 'INTERNAL'),
		($2, 'prov', 'external', 1, '[]', 'DEFAULT', 'EXTERNAL')`, id(), id())
	exec(t, pool, `INSERT INTO mt_branch (id, repository, group_name, branch, state, head_sha, updated_at)
		VALUES ($1, 'prov', 'dependencies', 'maintenance/deps-x', 'OPEN', 'beef', $2)`, id(), estateNow)
	for _, p := range []struct{ repo, eco, name, ver, kind, path, loc string }{
		{"prov", "maven", "eu.wohlben.qits:other-pacts-prov", "1.0", "INTERNAL", "pom.xml", "dep:other"},
		{"prov", "maven", "eu.wohlben.qits:lib-y", "1.2", "INTERNAL", "pom.xml", ""},
		{"prov", "docker", "hub/library/postgres", "18.4", "EXTERNAL", "docker/Dockerfile", "from"},
		{"cons", "npm", "shared", "1.0", "EXTERNAL", "package.json", "dep"},
		{"cons", "docker", "shared", "1.0", "EXTERNAL", "Dockerfile", "from"},
	} {
		exec(t, pool, `INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id(), p.repo, p.path, p.eco, p.name, p.ver, p.kind, p.loc)
	}
	exec(t, pool, `INSERT INTO mt_latest (id, ecosystem, name, latest, checked_at, source_url, error) VALUES
		($1, 'maven', 'eu.wohlben.qits:lib-y', '1.3', $4, NULL, NULL),
		($2, 'maven', 'eu.wohlben.qits:cons-pacts-prov', '2026.1.1', $4, NULL, NULL),
		($3, 'gitlink', 'prov', '2026.6.1', $4, 'sha:1111111aaaaaaaa', NULL),
		($5, 'npm', 'shared', NULL, $4, NULL, 'registry said no')`, id(), id(), id(), estateNow, id())
	exec(t, pool, `INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES ($1, 'cons', 'prov')`, id())
	exec(t, pool, `INSERT INTO mt_gitlink_pin (id, repository, gitlink_path, submodule, sha, ecosystem, name, version, manifest_path)
		VALUES ($1, 'prov', 'webui', 'ui-sub', 'cafe1234', 'npm', '@qits/ui', '1.0', 'webui/package.json')`, id())
	exec(t, pool, `INSERT INTO mt_main_pin (id, repository, sha, ecosystem, name, version, manifest_path, via, kind)
		VALUES ($1, 'prov', '1111111aaaaaaaa', 'maven', 'eu.wohlben.qits:lib-z', '3.0', 'pom.xml', 'main 1111111', 'INTERNAL')`, id())
	for _, a := range []struct{ eco, name, ver, repo string }{
		{"docker", "qits/prov-app", "2026.5.1", "prov"},
		{"docker", "mirror/prov-app", "2026.5.1", "prov"},
		{"maven", "eu.wohlben.qits:lib-y", "1.2", "lib-repo"},
		{"docker", "qits/lib-daemon", "1.2", "lib-repo"},
		{"daemon", "lib-daemon-d", "1.2", "lib-repo"},
	} {
		exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, $2, $3, $4, $5, $6, 'INGESTED')`, id(), a.eco, a.name, a.ver, a.repo, estateNow)
	}
	r1, r2, r3 := id(), id(), id()
	exec(t, pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES
		($1, 'prov', '2026.5.1', 'aaa', $4, TRUE),
		($2, 'prov', '2026.7.1', 'bbb', $4, FALSE),
		($3, 'old-repo', '2026.1.1', 'ccc', $4, FALSE)`, r1, r2, r3, estateNow)
	for _, rp := range []struct {
		rel, eco, name string
		ver            *string
	}{
		{r1, "maven", "eu.wohlben.qits:lib-y", strp("1.2")},
		{r1, "gitlink", "ui-sub", strp("cafe1234")},
		{r1, "pypi", "foo", strp("1.0")},
		{r1, "maven", "eu.wohlben.qits:nover", nil},
		{r2, "gitlink", "ui-sub", strp("cafe1234")},
		{r2, "gitlink", "missing-sub", strp("0000aaa")},
		{r3, "maven", "eu.wohlben.qits:retired", strp("1")},
	} {
		exec(t, pool, `INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version) VALUES ($1, $2, $3, $4, $5)`,
			id(), rp.rel, rp.eco, rp.name, rp.ver)
	}
	exec(t, pool, `INSERT INTO mt_gitlink_tree (id, submodule, sha, pins, read_at)
		VALUES ($1, 'ui-sub', 'cafe1234', '[{"name":"@qits/ui-kit","version":"3.0"}]', $2)`, id(), estateNow)
}

func strp(s string) *string { return &s }

func estateDeployed() fakeDeployed {
	return fakeDeployed{byApp: map[string][]string{
		"prov-app":  {"2026.5.1", "2026.6.1", "abcdef1"},
		"ghost-app": {"9.9"},
	}}
}

func estatePacts() *fakeDeployedPacts {
	return &fakeDeployedPacts{pins: []inventory.DeployedPactPin{
		{ConsumerRepository: "cons", GroupID: "eu.wohlben.qits", ArtifactID: "cons-pacts-prov", PactVersion: "2026.1.1", DeployedVersions: []string{"2026.5.1"}, Provider: "prov"},
		{ConsumerRepository: "cons", GroupID: "eu.wohlben.qits", ArtifactID: "cons-pacts-other", PactVersion: "2026.1.2", Provider: "other"},
	}}
}

func newService(pool *db.Pool, fail string) inventory.Service {
	q := store.New(failingDB{DBTX: pool, fail: fail})
	return inventory.Service{
		Q:             q,
		Graph:         graph.Service{Q: q},
		Deployed:      estateDeployed(),
		DeployedPacts: estatePacts(),
		Clock:         func() time.Time { return estateNow },
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestRepositoriesOnEmptyInventoryIsEmptyList(t *testing.T) {
	svc := newService(testkit.OpenDB(t), "")
	repos, err := svc.Repositories(context.Background())
	if err != nil || repos == nil || len(repos) != 0 {
		t.Fatalf("want empty non-nil list, got %#v, %v", repos, err)
	}
}

func TestRepositoriesCountsBehindPinsPactAdoptionsAndBranches(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	svc := newService(pool, "")

	repos, err := svc.Repositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]inventory.RepositoryDTO{}
	for _, r := range repos {
		byName[r.Name] = r
	}
	if len(repos) != 3 {
		t.Fatalf("want 3 repositories, got %d", len(repos))
	}
	prov := byName["prov"]
	// lib-y 1.2 -> 1.3 plus the owed cons-pacts-prov adoption.
	if prov.Pending != 2 {
		t.Fatalf("prov pending = %d, want 2: %+v", prov.Pending, prov.Groups)
	}
	if len(prov.Groups) != 2 {
		t.Fatalf("groups: %+v", prov.Groups)
	}
	deps, ext := prov.Groups[0], prov.Groups[1]
	if deps.Name != "dependencies" || deps.Branch != "maintenance/deps-x" || deps.State != "OPEN" || deps.HeadSha == nil || *deps.HeadSha != "beef" || deps.Pending != 2 {
		t.Fatalf("dependencies group: %+v", deps)
	}
	if ext.Branch != "maintenance/external" || ext.State != "NONE" || ext.HeadSha != nil || ext.Pending != 0 {
		t.Fatalf("external group: %+v", ext)
	}
	if prov.LastScanAt == nil || !prov.LastScanAt.Equal(estateNow) || prov.LastScanAt.Location() != time.UTC {
		t.Fatalf("lastScanAt: %v", prov.LastScanAt)
	}
	if byName["cons"].Pending != 0 || len(byName["cons"].Groups) != 0 {
		t.Fatalf("cons: %+v", byName["cons"])
	}
}

func TestRepositoryDetailCarriesPactAdoptionAndPinShapes(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	svc := newService(pool, "")

	d, err := svc.Repository(context.Background(), "prov")
	if err != nil {
		t.Fatal(err)
	}
	if d.Pending != 2 || len(d.Pins) != 3 || len(d.Groups) != 2 {
		t.Fatalf("detail: pending=%d pins=%d groups=%d", d.Pending, len(d.Pins), len(d.Groups))
	}
	if d.Groups[0].State != "OPEN" {
		t.Fatalf("branch not joined: %+v", d.Groups[0])
	}
	pins := map[string]inventory.PinDTO{}
	for _, p := range d.Pins {
		pins[p.Name] = p
		if p.Scope != "DIRECT" {
			t.Fatalf("scope: %+v", p)
		}
	}
	lib := pins["eu.wohlben.qits:lib-y"]
	if !lib.Pending || lib.Location != nil || lib.Latest == nil || *lib.Latest != "1.3" || lib.Group == nil || *lib.Group != "dependencies" {
		t.Fatalf("lib-y: %+v", lib)
	}
	pg := pins["hub/library/postgres"]
	if pg.Pending || pg.Location == nil || *pg.Location != "from" || pg.Group == nil || *pg.Group != "external" {
		t.Fatalf("postgres: %+v", pg)
	}
	if d.Transitives == nil {
		t.Fatal("transitives must be a list")
	}

	cons, err := svc.Repository(context.Background(), "cons")
	if err != nil {
		t.Fatal(err)
	}
	var npm inventory.PinDTO
	for _, p := range cons.Pins {
		if p.Ecosystem == "npm" {
			npm = p
		}
	}
	if npm.LatestError == nil || *npm.LatestError != "registry said no" || npm.Pending || npm.Group != nil {
		t.Fatalf("npm pin with latest error: %+v", npm)
	}

	_, err = svc.Repository(context.Background(), "nope")
	var de *inventory.DomainError
	if !errors.As(err, &de) || !errors.Is(err, inventory.ErrNotFound) || de.Error() != "no repository 'nope' in the inventory" {
		t.Fatalf("want not-found domain error, got %v", err)
	}
}

func TestDependenciesDefaultGlobSortsByNameThenEcosystem(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	svc := newService(pool, "")

	deps, err := svc.Dependencies(context.Background(), "  ", "")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, d := range deps {
		keys = append(keys, d.Ecosystem+" "+d.Name)
	}
	want := []string{
		"maven eu.wohlben.qits:lib-y",
		"maven eu.wohlben.qits:other-pacts-prov",
		"docker hub/library/postgres",
		"docker shared",
		"npm shared",
	}
	if strings.Join(keys, "|") != strings.Join(want, "|") {
		t.Fatalf("order:\n got %v\nwant %v", keys, want)
	}
	if deps[4].Error == nil || *deps[4].Error != "registry said no" {
		t.Fatalf("npm shared error: %+v", deps[4])
	}

	ext, err := svc.Dependencies(context.Background(), "*", " EXTERNAL ")
	if err != nil {
		t.Fatal(err)
	}
	if len(ext) != 3 {
		t.Fatalf("external only: %+v", ext)
	}
}

func TestPinsKeepSetFromEveryLedger(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	svc := newService(pool, "")
	dp := estatePacts()
	svc.DeployedPacts = dp

	src, err := svc.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !src.GeneratedAt.Equal(estateNow) || len(src.Repositories) != 3 {
		t.Fatalf("header: %v %+v", src.GeneratedAt, src.Repositories)
	}
	if len(dp.got["prov-app"]) != 3 {
		t.Fatalf("deployed pacts did not receive the deployed map: %v", dp.got)
	}
	var got []string
	for _, p := range src.Pins {
		via := "<nil>"
		if p.Via != nil {
			via = *p.Via
		}
		got = append(got, p.Ecosystem+" "+p.Name+" "+p.Version+" "+p.Repository+" "+p.ManifestPath+" | "+via)
	}
	want := []string{
		"daemon lib-daemon-d 1.2 prov pom.xml | maven eu.wohlben.qits:lib-y",
		"daemon lib-daemon-d 1.2 prov refs/tags/2026.5.1 | maven eu.wohlben.qits:lib-y",
		"docker qits/lib-daemon 1.2 prov pom.xml | maven eu.wohlben.qits:lib-y",
		"docker qits/lib-daemon 1.2 prov refs/tags/2026.5.1 | maven eu.wohlben.qits:lib-y",
		"maven eu.wohlben.qits:cons-pacts-other 2026.1.2 cons refs/tags/ | deployed pact of cons  against other",
		"maven eu.wohlben.qits:cons-pacts-prov 2026.1.1 cons refs/tags/2026.5.1 | deployed pact of cons 2026.5.1 against prov",
		"maven eu.wohlben.qits:lib-y 1.2 prov pom.xml | <nil>",
		"maven eu.wohlben.qits:lib-y 1.2 prov refs/tags/2026.5.1 | release 2026.5.1 (deployed or rollback)",
		"maven eu.wohlben.qits:lib-z 3.0 prov pom.xml | main 1111111",
		"maven eu.wohlben.qits:other-pacts-prov 1.0 prov pom.xml | <nil>",
		"npm @qits/ui 1.0 prov webui/package.json | gitlink:webui@cafe1234",
		"npm @qits/ui-kit 3.0 prov refs/tags/2026.5.1 | release 2026.5.1 (deployed or rollback), gitlink:ui-sub@cafe1234",
		"npm @qits/ui-kit 3.0 prov refs/tags/2026.7.1 | release 2026.7.1 (not on main yet), gitlink:ui-sub@cafe1234",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("pins:\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPinsWithoutDeployedReaderKeepsOnlyUnmergedReleases(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	svc := newService(pool, "")
	svc.Deployed = nil
	svc.DeployedPacts = nil
	svc.Clock = nil

	before := time.Now().UTC()
	src, err := svc.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if src.GeneratedAt.Before(before) || src.GeneratedAt.Location() != time.UTC {
		t.Fatalf("generatedAt from the wall clock: %v", src.GeneratedAt)
	}
	for _, p := range src.Pins {
		if p.Via != nil && strings.Contains(*p.Via, "2026.5.1") {
			t.Fatalf("on-main release kept without a deployment: %+v", p)
		}
		if p.Repository == "old-repo" {
			t.Fatalf("retired release kept: %+v", p)
		}
		if strings.HasPrefix(p.Name, "eu.wohlben.qits:cons-pacts") {
			t.Fatalf("deployed pacts without a source: %+v", p)
		}
	}
}

func TestPinsAndImagesRefuseWhenDeploymentsDoNotAnswer(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	svc := newService(pool, "")
	svc.Deployed = fakeDeployed{err: errors.New("dial tcp: refused")}

	if _, err := svc.Pins(context.Background()); !errors.Is(err, inventory.ErrDeploymentsUnanswered) || err.Error() != "dial tcp: refused" {
		t.Fatalf("Pins: %v", err)
	}
	if _, err := svc.Images(context.Background()); !errors.Is(err, inventory.ErrDeploymentsUnanswered) {
		t.Fatalf("Images: %v", err)
	}
}

func TestPinsRefuseUnrecordedDeploymentsNamingTheHealState(t *testing.T) {
	cases := []struct {
		name  string
		heal  *fakeHealer
		sense string
	}{
		{"no healer", nil, "being recorded from its tag now"},
		{"in flight", &fakeHealer{state: inventory.HealInFlight}, "being recorded from its tag now"},
		{"not held", &fakeHealer{state: inventory.HealNotHeld}, "the git host holds no tag refs/tags/2026.9.9"},
		{"failed", &fakeHealer{state: inventory.HealFailed}, "its tag could not be read; it is asked again shortly"},
		{"failed, with its retry", &fakeHealer{state: inventory.HealFailed, retryAt: time.Date(2026, 12, 21, 13, 45, 0, 0, time.UTC)},
			"its tag could not be read; it is asked again on the first read from 2026-12-21T13:45:00Z"},
		{"unaddressable", &fakeHealer{state: inventory.HealUnaddressable}, "its inventory row names no project"},
		{"unknown", &fakeHealer{state: "WHATEVER"}, "being recorded from its tag now"},
	}
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newService(pool, "")
			svc.Deployed = fakeDeployed{byApp: map[string][]string{"prov-app": {"2026.5.1", "2026.9.9"}}}
			if tc.heal != nil {
				svc.Heal = tc.heal
			}
			_, err := svc.Pins(context.Background())
			if !errors.Is(err, inventory.ErrUnrecordedDeployment) {
				t.Fatalf("want ErrUnrecordedDeployment, got %v", err)
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "deployed release(s) not yet recorded in the ledger: prov-app 2026.9.9 (repository prov: ") || !strings.Contains(msg, tc.sense) {
				t.Fatalf("message: %s", msg)
			}
			if tc.heal != nil && (len(tc.heal.asked) != 1 || tc.heal.asked[0] != "qits/prov@2026.9.9") {
				t.Fatalf("heal asked: %v", tc.heal.asked)
			}
			if _, err := svc.Images(context.Background()); !errors.Is(err, inventory.ErrUnrecordedDeployment) {
				t.Fatalf("Images: %v", err)
			}
		})
	}
}

func TestPinsMainReleaseCoverageNeedsMatchingGitlinkHead(t *testing.T) {
	cases := []struct {
		name    string
		latest  string // SQL for the gitlink mt_latest row of prov, "" for none
		mainPin bool
		ok      bool
	}{
		{"main pin sha matches", `'2026.6.1', 'sha:1111111aaaaaaaa', NULL`, true, true},
		{"repository head matches without main pins", `'2026.6.1', 'sha:1111111', NULL`, false, true},
		{"repository head differs", `'2026.6.1', 'sha:2222222', NULL`, false, false},
		{"main pin sha differs", `'2026.6.1', 'sha:2222222', NULL`, true, false},
		{"latest is another version", `'2026.6.2', 'sha:1111111aaaaaaaa', NULL`, true, false},
		{"latest errored", `'2026.6.1', 'sha:1111111aaaaaaaa', 'boom'`, true, false},
		{"source is not a sha", `'2026.6.1', 'https://example', NULL`, true, false},
		{"no latest row", ``, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			exec(t, pool, `INSERT INTO mt_repository (name, project, status, head_sha) VALUES ('prov', 'qits', 'OK', '1111111aaaaaaaa')`)
			exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
				VALUES ($1, 'docker', 'qits/prov-app', '2026.6.1', 'prov', $2, 'INGESTED')`, id(), estateNow)
			if tc.latest != "" {
				exec(t, pool, `INSERT INTO mt_latest (id, ecosystem, name, latest, source_url, error, checked_at)
					VALUES ($1, 'gitlink', 'prov', `+tc.latest+`, $2)`, id(), estateNow)
			}
			if tc.mainPin {
				exec(t, pool, `INSERT INTO mt_main_pin (id, repository, sha, ecosystem, name, version, manifest_path, kind)
					VALUES ($1, 'prov', '1111111aaaaaaaa', 'maven', 'eu.wohlben.qits:lib-z', '3.0', 'pom.xml', 'INTERNAL')`, id())
			}
			svc := newService(pool, "")
			svc.Deployed = fakeDeployed{byApp: map[string][]string{"prov-app": {"2026.6.1"}}}
			svc.DeployedPacts = nil
			_, err := svc.Pins(context.Background())
			if tc.ok && err != nil {
				t.Fatalf("want covered, got %v", err)
			}
			if !tc.ok && !errors.Is(err, inventory.ErrUnrecordedDeployment) {
				t.Fatalf("want ErrUnrecordedDeployment, got %v", err)
			}
		})
	}
}

func TestPinsWithRepositoriesButNoPinsIsEmpty(t *testing.T) {
	pool := testkit.OpenDB(t)
	exec(t, pool, `INSERT INTO mt_repository (name, status) VALUES ('bare', 'OK')`)
	svc := newService(pool, "")
	svc.Deployed = nil
	svc.DeployedPacts = nil
	src, err := svc.Pins(context.Background())
	if err != nil || len(src.Pins) != 0 || len(src.Repositories) != 1 {
		t.Fatalf("got %+v, %v", src, err)
	}
}

func TestImagesRefusals(t *testing.T) {
	ctx := context.Background()
	svc := newService(testkit.OpenDB(t), "")
	if _, err := svc.Images(ctx); !errors.Is(err, inventory.ErrEmptyInventory) {
		t.Fatalf("empty inventory: %v", err)
	}

	pool := testkit.OpenDB(t)
	exec(t, pool, `INSERT INTO mt_repository (name, status) VALUES ('bare', 'OK')`)
	svc = newService(pool, "")
	svc.Deployed = nil
	_, err := svc.Images(ctx)
	var de *inventory.DomainError
	if !errors.As(err, &de) || !errors.Is(err, inventory.ErrEmptyImageKeepSet) || de.Message != "no external docker image pins in the inventory" {
		t.Fatalf("empty keep-set: %v", err)
	}
}

func TestImagesWithDeployedEstate(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	imgs, err := newService(pool, "").Images(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, i := range imgs {
		names = append(names, i.Name+":"+i.Version)
	}
	if strings.Join(names, ",") != "hub/library/postgres:18.4,shared:1.0" {
		t.Fatalf("images: %v", names)
	}
}

func TestDeployedPactsFailurePropagates(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	svc := newService(pool, "")
	svc.DeployedPacts = &fakeDeployedPacts{err: errBoom}
	if _, err := svc.Pins(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
}

// TestStoreFailuresPropagate fails each query the reads issue, one at a time,
// against an estate that reaches all of them, and expects the error back.
func TestStoreFailuresPropagate(t *testing.T) {
	pool := testkit.OpenDB(t)
	seedEstate(t, pool)
	exec(t, pool, `INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, status, started_at)
		VALUES ('7b0e3a0c-1d6c-4a3e-9a51-0f4f3c7e1a01', 'prov', 'dependencies', 'maintenance/dependencies', 'dev', 'SCAN', 'RUNNING', $1)`, estateNow)
	ctx := context.Background()
	calls := map[string]func(inventory.Service) error{
		"Repositories": func(s inventory.Service) error { _, err := s.Repositories(ctx); return err },
		"Repository":   func(s inventory.Service) error { _, err := s.Repository(ctx, "prov"); return err },
		"Dependencies": func(s inventory.Service) error { _, err := s.Dependencies(ctx, "*", ""); return err },
		"Pins":         func(s inventory.Service) error { _, err := s.Pins(ctx); return err },
		"Images":       func(s inventory.Service) error { _, err := s.Images(ctx); return err },
		"Bumps":        func(s inventory.Service) error { _, err := s.Bumps(ctx, "", 0); return err },
		"PendingBumps": func(s inventory.Service) error { _, err := s.PendingBumps(ctx, 0); return err },
		"Bump": func(s inventory.Service) error {
			_, err := s.Bump(ctx, "7b0e3a0c-1d6c-4a3e-9a51-0f4f3c7e1a01")
			return err
		},
	}
	cases := []struct{ call, query string }{
		{"Repositories", "ListRepositories"},
		{"Repositories", "ListAllGroups"},
		{"Repositories", "ListAllBranches"},
		{"Repositories", "ListActionableBehindPins"},
		{"Repositories", "ListAllPactEdges"},
		{"Repositories", "ListExistingPactSiblingRepos"},
		{"Repositories", "ListLatestByKeys"},
		{"Repository", "GetRepository"},
		{"Repository", "ListPinsWithLatestByRepository"},
		{"Repository", "ListGroupsByRepository"},
		{"Repository", "ListBranchesByRepository"},
		{"Repository", "ListPactConsumersByProvider"},
		{"Repository", "ListLatestByKeys"},
		{"Repository", "ArtifactTransitivesForRepository"},
		{"Dependencies", "ListDependenciesFiltered"},
		{"Pins", "ListRepositories"},
		{"Pins", "ListInternalRegistryPins"},
		{"Pins", "ListAllGitlinkPins"},
		{"Pins", "ListMainPinsByKind"},
		{"Pins", "ListKeptReleases"},
		{"Pins", "ListApplicationProducers"},
		{"Pins", "ListReleasePinsByReleaseIDs"},
		{"Pins", "ListCarrierProducers"},
		{"Pins", "ListRepositorySpellings"},
		{"Pins", "ListArtifactsOfReleasesByEcosystem"},
		{"Images", "ListRepositories"},
		{"Images", "ListExternalDockerImages"},
		{"Images", "ListMainPinsByKind"},
		{"Images", "ListKeptReleases"},
		{"Bumps", "ListBumpsFiltered"},
		{"PendingBumps", "ListPendingBumps"},
		{"Bump", "GetBump"},
	}
	for _, tc := range cases {
		t.Run(tc.call+"/"+tc.query, func(t *testing.T) {
			if err := calls[tc.call](newService(pool, tc.query)); !errors.Is(err, errBoom) {
				t.Fatalf("want the store failure, got %v", err)
			}
		})
	}
}

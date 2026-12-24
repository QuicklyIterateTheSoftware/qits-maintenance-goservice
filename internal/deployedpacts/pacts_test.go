package deployedpacts_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// --- fakes -------------------------------------------------------------------

type fakeDeployed struct {
	byApp map[string][]string
	err   error
	calls int
}

func (f *fakeDeployed) ByApplication(context.Context) (map[string][]string, error) {
	f.calls++
	return f.byApp, f.err
}

type fakeRunners struct {
	byImage map[string][]string
	err     error
}

func (f *fakeRunners) RunnerVersions(context.Context) (map[string][]string, error) {
	return f.byImage, f.err
}

type fakeJars struct {
	mu       sync.Mutex
	jars     map[string][]byte // artifactID:version
	failures map[string]string // artifactID:version -> failure
	fallback []byte
	calls    map[string]int
}

func newFakeJars() *fakeJars {
	return &fakeJars{jars: map[string][]byte{}, failures: map[string]string{}, calls: map[string]int{}}
}

func (f *fakeJars) DownloadJar(_ context.Context, groupID, artifactID, ver string) deployedpacts.JarDownload {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := artifactID + ":" + ver
	f.calls[key]++
	url := "http://maven.test/" + strings.ReplaceAll(groupID, ".", "/") + "/" + artifactID + "/" + ver + "/" + artifactID + "-" + ver + ".jar"
	if b, ok := f.jars[key]; ok {
		return deployedpacts.JarDownload{OK: true, Body: b, URL: url}
	}
	if msg, ok := f.failures[key]; ok {
		return deployedpacts.JarDownload{URL: url, Failure: msg}
	}
	if f.fallback != nil {
		return deployedpacts.JarDownload{OK: true, Body: f.fallback, URL: url}
	}
	return deployedpacts.JarDownload{URL: url, NotFound: true}
}

type fakeGit struct {
	blobs map[string]deployedpacts.BlobLookup // repo@ref
	calls []string
}

func (f *fakeGit) ReadBlob(_ context.Context, project, repo, ref, path string) deployedpacts.BlobLookup {
	f.calls = append(f.calls, project+"/"+repo+"@"+ref+":"+path)
	return f.blobs[repo+"@"+ref]
}

// failingDB fails every statement whose sqlc name is in fail, and delegates the rest.
type failingDB struct {
	store.DBTX
	fail map[string]bool
}

var errBoom = errors.New("boom")

func (f failingDB) failing(sql string) bool {
	for name := range f.fail {
		if strings.Contains(sql, "-- name: "+name+" ") {
			return true
		}
	}
	return false
}

func (f failingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.failing(sql) {
		return pgconn.CommandTag{}, errBoom
	}
	return f.DBTX.Exec(ctx, sql, args...)
}

func (f failingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if f.failing(sql) {
		return nil, errBoom
	}
	return f.DBTX.Query(ctx, sql, args...)
}

type errRow struct{}

func (errRow) Scan(...any) error { return errBoom }

func (f failingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.failing(sql) {
		return errRow{}
	}
	return f.DBTX.QueryRow(ctx, sql, args...)
}

// --- seeding -----------------------------------------------------------------

var released = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

type fixture struct {
	t        *testing.T
	ctx      context.Context
	pool     store.DBTX
	q        *store.Queries
	deployed *fakeDeployed
	jars     *fakeJars
	git      *fakeGit
	svc      *deployedpacts.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := testkit.OpenDB(t)
	f := &fixture{
		t:        t,
		ctx:      context.Background(),
		pool:     pool,
		q:        store.New(pool),
		deployed: &fakeDeployed{byApp: map[string][]string{}},
		jars:     newFakeJars(),
		git:      &fakeGit{blobs: map[string]deployedpacts.BlobLookup{}},
	}
	f.svc = &deployedpacts.Service{
		Q:        f.q,
		Deployed: f.deployed,
		Jars:     f.jars,
		GitHost:  f.git,
		Clock:    func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.FixedZone("x", 3600)) },
	}
	return f
}

// failOn swaps the service's queries for ones failing the named statements.
func (f *fixture) failOn(names ...string) {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	f.svc.Q = store.New(failingDB{DBTX: f.pool, fail: m})
}

func sp(s string) *string { return &s }

func (f *fixture) artifact(eco, name, ver string, repo *string, at time.Time) {
	f.t.Helper()
	if _, err := f.q.UpsertArtifact(f.ctx, store.UpsertArtifactParams{
		ID: uuid.NewString(), Ecosystem: eco, Name: name, Version: ver, Repository: repo, OccurredAt: at,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) repo(name string, project, catalog *string, status string) {
	f.t.Helper()
	if err := f.q.UpsertRepository(f.ctx, store.UpsertRepositoryParams{
		Name: name, Project: project, CatalogID: catalog, Status: status, DependencyBumps: true,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) edges(consumer string, providers ...string) {
	f.t.Helper()
	for _, p := range providers {
		if err := f.q.InsertPactEdge(f.ctx, store.InsertPactEdgeParams{ID: uuid.NewString(), ConsumerRepository: consumer, ProviderRepository: p}); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) pin(repo, eco, name, ver, kind string) {
	f.t.Helper()
	if err := f.q.InsertPin(f.ctx, store.InsertPinParams{
		ID: uuid.NewString(), Repository: repo, ManifestPath: "pom.xml", Ecosystem: eco, Name: name, Version: ver, Kind: kind, Location: "dependencies",
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) releaseProviders(repo, ver string, providers ...string) {
	f.t.Helper()
	raw, _ := json.Marshal(providers)
	if err := f.q.UpsertReleasePactProviders(f.ctx, store.UpsertReleasePactProvidersParams{
		ID: uuid.NewString(), Repository: repo, Version: ver, Providers: string(raw), ReadAt: released,
	}); err != nil {
		f.t.Fatal(err)
	}
}

// deploy records repo's docker image qits/<app> and reports versions as deployed for app.
func (f *fixture) deploy(repo, app string, versions ...string) {
	f.artifact("docker", "qits/"+app, versions[0], sp(repo), released)
	f.deployed.byApp[app] = append(f.deployed.byApp[app], versions...)
}

func buildJar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(n, "/") {
			if _, err := w.Write([]byte(files[n])); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type row struct{ trigger, method, path, op, state string }

func uiRow(app, inter, route, method, path, op, st string) row {
	trig := `{"kind":"ui","app":"` + app + `","interaction":"` + inter + `"`
	if route != "" {
		trig += `,"route":"` + route + `"`
	}
	return row{trig + `}`, method, path, op, st}
}

func opRow(trigOp, method, path, op, st string) row {
	return row{`{"kind":"operation","operationId":"` + trigOp + `"}`, method, path, op, st}
}

func evRow(ev, method, path, op, st string) row {
	return row{`{"kind":"event","event":"` + ev + `"}`, method, path, op, st}
}

func pactJSON(cons, prov string, rows []row) string {
	var ints []string
	for _, r := range rows {
		ints = append(ints,
			`{"type":"Synchronous/HTTP","description":"`+r.op+` in `+r.state+`",`+
				`"comments":{"references":{"qits-call":{"app":"`+prov+`","operationId":"`+r.op+`"},"qits-trigger":`+r.trigger+`}},`+
				`"providerStates":[{"name":"`+r.state+`"}],`+
				`"request":{"method":"`+r.method+`","path":"`+r.path+`"},"response":{"status":200}}`)
	}
	return `{"consumer":{"name":"` + cons + `"},"provider":{"name":"` + prov + `"},"interactions":[` + strings.Join(ints, ",") + `],"metadata":{"pactSpecification":{"version":"4.0"}}}`
}

func (f *fixture) seedPact(cons, prov, ver string, rows []row) {
	artID := cons + "-pacts-" + prov
	f.artifact("maven", "eu.wohlben.qits:"+artID, ver, sp(cons), released)
	f.jars.jars[artID+":"+ver] = buildJar(f.t, map[string]string{"pacts/" + cons + "_" + prov + ".json": pactJSON(cons, prov, rows)})
}

func (f *fixture) seedGM(repo, artID, ver, idx string) {
	f.artifact("maven", "eu.wohlben.qits:"+artID, ver, sp(repo), released)
	f.jars.jars[artID+":"+ver] = buildJar(f.t, map[string]string{"golden-masters/index.json": idx})
}

func asJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func requireDomainError(t *testing.T, err error, kind error, msg string) {
	t.Helper()
	var de *deployedpacts.DomainError
	if !errors.As(err, &de) || !errors.Is(err, kind) {
		t.Fatalf("err = %v, want DomainError of kind %v", err, kind)
	}
	if msg != "" && de.Error() != msg {
		t.Fatalf("message = %q, want %q", de.Error(), msg)
	}
}

// --- Providers ---------------------------------------------------------------

func TestProviders(t *testing.T) {
	f := newFixture(t)
	f.artifact("maven", "eu.wohlben.qits:qits-landing-app-pacts-qits-ci-service", "2026.1201.1", sp("qits-landing-app"), released)
	f.artifact("maven", "eu.wohlben.qits:qits-workspaces-service-pacts-qits-ci-service", "2026.1201.1", sp("x"), released)
	f.artifact("maven", "eu.wohlben.qits:x-pacts-y-pacts-z", "1", nil, released)
	f.artifact("maven", "eu.wohlben.qits:-pacts-leading", "1", nil, released)
	f.artifact("maven", "eu.wohlben.qits:blank-pacts- ", "1", nil, released)
	f.artifact("maven", "org.other:a-pacts-b", "1", nil, released)
	f.artifact("docker", "eu.wohlben.qits:c-pacts-docker", "1", nil, released)

	got, err := f.svc.Providers(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"qits-ci-service", "y-pacts-z", "z"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Providers = %v, want %v", got, want)
	}

	f.failOn("ListArtifactNamesContaining")
	if _, err := f.svc.Providers(f.ctx); !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}
}

// --- Of ----------------------------------------------------------------------

const ciProvider = "qits-ci-service"

// seedOf seeds a provider whose deployed consumers publish pacts, exercising
// floor selection, release.yml declaration checks, retirements and pin carriers.
func seedOf(f *fixture) {
	const landing = "qits-landing-app"
	f.repo(landing, sp("p-1"), sp("cat-landing"), "OK")
	// The git host is asked by the project's slug.
	if err := f.q.UpsertProjects(f.ctx, store.UpsertProjectsParams{Ids: []string{"p-1"}, Slugs: []string{"qits"}}); err != nil {
		f.t.Fatal(err)
	}
	// pact versions of landing (one recorded under its catalog spelling, one not calver)
	f.artifact("maven", "eu.wohlben.qits:"+landing+"-pacts-"+ciProvider, "2026.1101.1", sp(landing), released)
	f.artifact("maven", "eu.wohlben.qits:"+landing+"-pacts-"+ciProvider, "2026.1201.1", sp("cat-landing"), released)
	f.artifact("maven", "eu.wohlben.qits:"+landing+"-pacts-"+ciProvider, "1.0-SNAPSHOT", sp(landing), released)
	f.deploy(landing, landing,
		"2026.1201.100", // newest pact, declared by its release.yml read from githost
		"2026.1115.5",   // older pact, declared by the stored row
		"2026.1116.1",   // stored row: declares another provider only
		"2026.1202.1",   // release.yml absent: declares nothing
		"2026.1203.1",   // release.yml unparseable: kept
		"2026.1204.1",   // githost error: kept
		"2026.1001.1",   // older than every pact
		"latest",        // not calver
	)
	f.releaseProviders(landing, "2026.1115.5", ciProvider)
	f.releaseProviders(landing, "2026.1116.1", "qits-other-service")
	f.git.blobs[landing+"@refs/tags/2026.1201.100"] = deployedpacts.BlobLookup{Found: true, Content: "contracts:\n  pacts:\n    qits-ci-service: {}\n    qits-projects-service: {}\n"}
	f.git.blobs[landing+"@refs/tags/2026.1202.1"] = deployedpacts.BlobLookup{Absent: true}
	f.git.blobs[landing+"@refs/tags/2026.1203.1"] = deployedpacts.BlobLookup{Found: true, Content: "contracts: [unclosed"}
	f.git.blobs[landing+"@refs/tags/2026.1204.1"] = deployedpacts.BlobLookup{Error: "HTTP 502"}

	// qits-projects-service is not deployed as an application of its own: it is
	// carried by an internal maven pin on its api artifact.
	const projects = "qits-projects-service"
	f.artifact("maven", "eu.wohlben.qits:"+projects+"-pacts-"+ciProvider, "2026.1101.1", sp(projects), released)
	f.artifact("maven", "eu.wohlben.qits:qits-projects-api", "2026.1120.3", sp(projects), released)
	f.artifact("docker", "qits/qits-projects", "2026.1120.3", sp(projects), released)
	f.artifact("npm", "@qits/projects-client", "2026.1121.1", sp(projects), released)
	f.artifact("docker", "qits/qits-projects-npm", "2026.1121.1", sp(projects), released)
	f.pin("qits-release-service", "maven", "eu.wohlben.qits:qits-projects-api", "2026.1120.3", "INTERNAL")
	f.pin("qits-release-service", "npm", "@qits/projects-client", "2026.1121.1", "INTERNAL")
	f.pin("qits-release-service", "docker", "qits/qits-projects", "2026.1001.1", "INTERNAL")
	f.pin("qits-release-service", "maven", "eu.wohlben.qits:unproduced", "2026.1001.1", "INTERNAL")

	// a retired consumer, and a consumer whose pact was published by a retired repository
	f.repo("qits-retired-app", nil, nil, "ARCHIVED")
	f.artifact("maven", "eu.wohlben.qits:qits-retired-app-pacts-"+ciProvider, "2026.1101.1", sp("qits-retired-app"), released)
	f.deploy("qits-retired-app", "qits-retired-app", "2026.1201.1")
	f.repo("gone-repo", nil, sp("cat-gone"), "ABSENT")
	f.artifact("maven", "eu.wohlben.qits:ghost-pacts-"+ciProvider, "2026.1101.1", sp("cat-gone"), released)
	f.deploy("ghost", "ghost", "2026.1201.1")
	// a pact for some other provider, and a non-group artifact with the same suffix
	f.artifact("maven", "eu.wohlben.qits:"+landing+"-pacts-qits-other-service", "2026.1101.1", sp(landing), released)
	f.artifact("maven", "org.other:"+landing+"-pacts-"+ciProvider, "2026.1101.1", sp(landing), released)
}

func TestOf(t *testing.T) {
	f := newFixture(t)
	seedOf(f)

	got, err := f.svc.Of(f.ctx, "  "+ciProvider+" ")
	if err != nil {
		t.Fatal(err)
	}
	want := deployedpacts.DeployedPactsDTO{
		Provider: ciProvider,
		Pacts: []deployedpacts.DeployedPactDTO{
			{ConsumerRepository: "qits-landing-app", GroupID: "eu.wohlben.qits", ArtifactID: "qits-landing-app-pacts-qits-ci-service", PactVersion: "2026.1101.1", DeployedVersions: []string{"2026.1115.5"}},
			{ConsumerRepository: "qits-landing-app", GroupID: "eu.wohlben.qits", ArtifactID: "qits-landing-app-pacts-qits-ci-service", PactVersion: "2026.1201.1", DeployedVersions: []string{"2026.1204.1", "2026.1203.1", "2026.1201.100"}},
			{ConsumerRepository: "qits-projects-service", GroupID: "eu.wohlben.qits", ArtifactID: "qits-projects-service-pacts-qits-ci-service", PactVersion: "2026.1101.1", DeployedVersions: []string{"2026.1121.1", "2026.1120.3"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Of =\n%+v\nwant\n%+v", got, want)
	}

	// The release.yml answers read from githost are remembered, absent ones as [].
	rows, err := f.q.ListReleasePactProviders(f.ctx, "qits-landing-app")
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string]string{}
	for _, r := range rows {
		stored[r.Version] = r.Providers
	}
	wantStored := map[string]string{
		"2026.1115.5":   `["qits-ci-service"]`,
		"2026.1116.1":   `["qits-other-service"]`,
		"2026.1201.100": `["qits-ci-service","qits-projects-service"]`,
		"2026.1202.1":   `[]`,
	}
	if !reflect.DeepEqual(stored, wantStored) {
		t.Fatalf("stored = %v, want %v", stored, wantStored)
	}
	var readAt time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT read_at FROM mt_release_pact_providers WHERE repository = $1 AND version = $2`, "qits-landing-app", "2026.1202.1").Scan(&readAt); err != nil {
		t.Fatal(err)
	}
	if !readAt.Equal(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("read_at = %v", readAt)
	}
	wantGit := []string{
		"qits/qits-landing-app@refs/tags/2026.1201.100:.config/qits/release.yml",
		"qits/qits-landing-app@refs/tags/2026.1202.1:.config/qits/release.yml",
		"qits/qits-landing-app@refs/tags/2026.1203.1:.config/qits/release.yml",
		"qits/qits-landing-app@refs/tags/2026.1204.1:.config/qits/release.yml",
	}
	sort.Strings(f.git.calls)
	if !reflect.DeepEqual(f.git.calls, wantGit) {
		t.Fatalf("githost reads = %v", f.git.calls)
	}

	// A second answer reads the remembered rows instead of githost.
	f.git.calls = nil
	again, err := f.svc.Of(f.ctx, ciProvider)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, want) {
		t.Fatalf("second Of differs: %+v", again)
	}
	if len(f.git.calls) != 2 { // only the unparseable and erroring tags are asked again
		t.Fatalf("githost reads on second answer = %v", f.git.calls)
	}
}

func TestOfWithoutGitHostTreatsEveryReleaseAsDeclaring(t *testing.T) {
	f := newFixture(t)
	f.svc.GitHost = nil
	f.artifact("maven", "eu.wohlben.qits:qits-landing-app-pacts-"+ciProvider, "2026.1101.1", sp("qits-landing-app"), released)
	f.deploy("qits-landing-app", "qits-landing-app", "2026.1201.1")
	got, err := f.svc.Of(f.ctx, ciProvider)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Pacts) != 1 || !reflect.DeepEqual(got.Pacts[0].DeployedVersions, []string{"2026.1201.1"}) {
		t.Fatalf("got %+v", got)
	}
}

func TestOfRepositoryWithoutProjectIsDeclaring(t *testing.T) {
	f := newFixture(t)
	f.repo("qits-landing-app", nil, nil, "OK")
	f.artifact("maven", "eu.wohlben.qits:qits-landing-app-pacts-"+ciProvider, "2026.1101.1", sp("qits-landing-app"), released)
	f.deploy("qits-landing-app", "qits-landing-app", "2026.1201.1")
	got, err := f.svc.Of(f.ctx, ciProvider)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Pacts) != 1 || len(f.git.calls) != 0 {
		t.Fatalf("got %+v, githost calls %v", got, f.git.calls)
	}
}

func TestOfEdgeCases(t *testing.T) {
	t.Run("provider required", func(t *testing.T) {
		f := newFixture(t)
		_, err := f.svc.Of(f.ctx, "   ")
		requireDomainError(t, err, deployedpacts.ErrBadRequest, "provider names the provider repository, and is required")
	})
	t.Run("no pacts never asks deployments", func(t *testing.T) {
		f := newFixture(t)
		f.deployed.err = errors.New("down")
		got, err := f.svc.Of(f.ctx, "qits-nobody")
		if err != nil {
			t.Fatal(err)
		}
		if got.Provider != "qits-nobody" || got.Pacts == nil || len(got.Pacts) != 0 || f.deployed.calls != 0 {
			t.Fatalf("got %+v calls %d", got, f.deployed.calls)
		}
	})
	t.Run("deployments unanswered", func(t *testing.T) {
		f := newFixture(t)
		seedOf(f)
		f.deployed.err = errors.New("dial tcp: refused")
		_, err := f.svc.Of(f.ctx, ciProvider)
		requireDomainError(t, err, deployedpacts.ErrDeploymentsDown, "dial tcp: refused")
	})
	t.Run("no deployed reader means nothing deployed", func(t *testing.T) {
		f := newFixture(t)
		seedOf(f)
		f.svc.Deployed = nil
		got, err := f.svc.Of(f.ctx, ciProvider)
		if err != nil {
			t.Fatal(err)
		}
		// only the pin-carried versions remain
		if len(got.Pacts) != 1 || got.Pacts[0].ConsumerRepository != "qits-projects-service" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("pacts but none deployed", func(t *testing.T) {
		f := newFixture(t)
		f.artifact("maven", "eu.wohlben.qits:a-pacts-"+ciProvider, "2026.1101.1", sp("a"), released)
		got, err := f.svc.Of(f.ctx, ciProvider)
		if err != nil {
			t.Fatal(err)
		}
		if got.Pacts == nil || len(got.Pacts) != 0 {
			t.Fatalf("got %+v", got)
		}
	})
	for _, q := range []string{"ListRepositories", "ListArtifactsNamedWithSuffix", "ListApplicationProducers", "ListInternalRegistryPins", "ListCarrierProducers", "ListRepositorySpellings", "ListArtifactsOfReleasesByEcosystem", "ListUndeployedReleases"} {
		t.Run("store failure "+q, func(t *testing.T) {
			f := newFixture(t)
			seedOf(f)
			f.failOn(q)
			if _, err := f.svc.Of(f.ctx, ciProvider); !errors.Is(err, errBoom) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("unreadable stored declarations and repository lookups are tolerated", func(t *testing.T) {
		f := newFixture(t)
		seedOf(f)
		f.failOn("ListReleasePactProviders", "GetRepository", "UpsertReleasePactProviders")
		got, err := f.svc.Of(f.ctx, ciProvider)
		if err != nil {
			t.Fatal(err)
		}
		// every landing release counts as declaring when nothing can be read
		if len(got.Pacts) != 3 || len(got.Pacts[0].DeployedVersions) != 2 || len(got.Pacts[1].DeployedVersions) != 4 {
			t.Fatalf("got %+v", got)
		}
	})
}

// --- DeployedPactPins ----------------------------------------------------------

func TestDeployedPactPins(t *testing.T) {
	f := newFixture(t)
	seedOf(f)
	f.artifact("maven", "eu.wohlben.qits:qits-landing-app-pacts-qits-projects-service", "2026.1201.1", sp("qits-landing-app"), released)

	got, err := f.svc.DeployedPactPins(f.ctx, f.deployed.byApp)
	if err != nil {
		t.Fatal(err)
	}
	if f.deployed.calls != 0 {
		t.Errorf("DeployedPactPins must use the versions it is handed, asked deployments %d times", f.deployed.calls)
	}
	var summary []string
	for _, p := range got {
		summary = append(summary, fmt.Sprintf("%s<-%s@%s %v", p.Provider, p.ConsumerRepository, p.PactVersion, p.DeployedVersions))
		if p.GroupID != "eu.wohlben.qits" || p.ArtifactID != p.ConsumerRepository+"-pacts-"+p.Provider {
			t.Errorf("bad coordinate %+v", p)
		}
	}
	want := []string{
		"qits-ci-service<-qits-landing-app@2026.1101.1 [2026.1115.5]",
		"qits-ci-service<-qits-landing-app@2026.1201.1 [2026.1204.1 2026.1203.1 2026.1201.100]",
		"qits-ci-service<-qits-projects-service@2026.1101.1 [2026.1121.1 2026.1120.3]",
		// 2026.1116.1 declares only qits-other-service; 2026.1201.100 does not declare it
		"qits-other-service<-qits-landing-app@2026.1101.1 [2026.1204.1 2026.1203.1 2026.1116.1]",
		"qits-projects-service<-qits-landing-app@2026.1201.1 [2026.1204.1 2026.1203.1 2026.1201.100]",
	}
	if !reflect.DeepEqual(summary, want) {
		t.Fatalf("pins =\n%s\nwant\n%s", strings.Join(summary, "\n"), strings.Join(want, "\n"))
	}
	var _ []inventory.DeployedPactPin = got
}

func TestDeployedPactPinsEdgeCases(t *testing.T) {
	t.Run("no providers", func(t *testing.T) {
		f := newFixture(t)
		got, err := f.svc.DeployedPactPins(f.ctx, nil)
		if err != nil || got != nil {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("providers unreadable", func(t *testing.T) {
		f := newFixture(t)
		f.failOn("ListArtifactNamesContaining")
		if _, err := f.svc.DeployedPactPins(f.ctx, nil); !errors.Is(err, errBoom) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("deployed repositories unreadable", func(t *testing.T) {
		f := newFixture(t)
		seedOf(f)
		f.failOn("ListApplicationProducers")
		if _, err := f.svc.DeployedPactPins(f.ctx, f.deployed.byApp); !errors.Is(err, errBoom) {
			t.Fatalf("err = %v", err)
		}
	})
}

// --- Interactions --------------------------------------------------------------

func TestInteractions(t *testing.T) {
	f := newFixture(t)
	seedOf(f)
	f.edges("qits-landing-app", ciProvider) // qits-projects-service declares no edge any more

	older := `{"consumer":{"name":"qits-landing-app"},"provider":{"name":"qits-ci-service"},"interactions":[
	  {"description":"listRuns","comments":{"references":{"qits-call":{"app":"qits-ci-service","operationId":"listRuns"}}},
	   "providerStates":[{"name":"some runs","params":{"project":"qits","limit":20,"flags":{"a":true}}}],
	   "request":{"method":"get","path":"/ci/api/runs"}}
	]}`
	newer := `{"consumer":{"name":"qits-landing-app"},"provider":{"name":"qits-ci-service"},"interactions":[
	  {"description":"getRun","comments":{"references":{"qits-call":{"app":"qits-ci-service","operationId":" getRun "}}},
	   "providerStates":[{"name":"a run"}, "not a state"],
	   "request":{"method":"GET","path":"/ci/api/runs/run-1"}},
	  {"description":"getRun again","comments":{"references":{"qits-call":{"app":"qits-ci-service","operationId":"getRun"}}},
	   "providerStates":[{"name":"a run"}],
	   "request":{"method":"GET","path":"/ci/api/runs/run-1"}},
	  {"description":"health","request":{"method":"GET","path":"/ci/api/health"}},
	  {"description":"no method","request":{"path":"/x"}},
	  "garbage"
	]}`
	f.jars.jars["qits-landing-app-pacts-qits-ci-service:2026.1101.1"] = buildJar(t, map[string]string{
		"pacts/qits-landing-app_qits-ci-service.json":        older,
		"pacts/qits-landing-app_qits-other-service.json":     `{"interactions":[{"request":{"method":"GET","path":"/other"}}]}`,
		"pacts/nested/qits-landing-app_qits-ci-service.json": `not json`,
		"META-INF/MANIFEST.MF":                               "Manifest-Version: 1.0\n",
	})
	f.jars.jars["qits-landing-app-pacts-qits-ci-service:2026.1201.1"] = buildJar(t, map[string]string{
		"pacts/qits-landing-app_qits-ci-service.json": newer,
	})

	got, err := f.svc.Interactions(f.ctx, ciProvider)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"provider":"qits-ci-service","pacts":[
	  {"consumerRepository":"qits-landing-app","pactVersion":"2026.1101.1","deployedVersions":["2026.1115.5"],"interactions":[
	    {"method":"GET","path":"/ci/api/runs","operationId":"listRuns","providerStates":[{"name":"some runs","params":{"project":"qits","limit":"20","flags":"{\"a\":true}"}}]}
	  ]},
	  {"consumerRepository":"qits-landing-app","pactVersion":"2026.1201.1","deployedVersions":["2026.1204.1","2026.1203.1","2026.1201.100"],"interactions":[
	    {"method":"GET","path":"/ci/api/runs/run-1","operationId":"getRun","providerStates":[{"name":"a run","params":{}}]},
	    {"method":"GET","path":"/ci/api/health","operationId":null,"providerStates":[]}
	  ]}
	]}`
	var want any
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	if g := asJSON(t, got); !reflect.DeepEqual(g, want) {
		raw, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("Interactions =\n%s", raw)
	}

	// Read jars are cached: a second answer downloads nothing.
	before := f.jars.calls["qits-landing-app-pacts-qits-ci-service:2026.1201.1"]
	if _, err := f.svc.Interactions(f.ctx, ciProvider); err != nil {
		t.Fatal(err)
	}
	if after := f.jars.calls["qits-landing-app-pacts-qits-ci-service:2026.1201.1"]; after != before || before != 1 {
		t.Fatalf("downloads before=%d after=%d", before, after)
	}
	// ForgetCaches makes the next answer download again.
	f.svc.ForgetCaches()
	if _, err := f.svc.Interactions(f.ctx, ciProvider); err != nil {
		t.Fatal(err)
	}
	if n := f.jars.calls["qits-landing-app-pacts-qits-ci-service:2026.1201.1"]; n != 2 {
		t.Fatalf("downloads after ForgetCaches = %d", n)
	}
}

func TestInteractionsErrors(t *testing.T) {
	t.Run("bad request", func(t *testing.T) {
		f := newFixture(t)
		_, err := f.svc.Interactions(f.ctx, "")
		requireDomainError(t, err, deployedpacts.ErrBadRequest, "")
	})
	t.Run("nothing deployed", func(t *testing.T) {
		f := newFixture(t)
		got, err := f.svc.Interactions(f.ctx, ciProvider)
		if err != nil || got.Provider != ciProvider || got.Pacts == nil || len(got.Pacts) != 0 {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("missing jar", func(t *testing.T) {
		f := newFixture(t)
		seedOf(f)
		f.edges("qits-projects-service", ciProvider)
		_, err := f.svc.Interactions(f.ctx, ciProvider)
		requireDomainError(t, err, deployedpacts.ErrPactJarUnreadable,
			"could not read pact jar eu.wohlben.qits:qits-projects-service-pacts-qits-ci-service:2026.1101.1 "+
				"(http://maven.test/eu/wohlben/qits/qits-projects-service-pacts-qits-ci-service/2026.1101.1/qits-projects-service-pacts-qits-ci-service-2026.1101.1.jar): no such jar in the registry")
	})
	t.Run("edges unreadable", func(t *testing.T) {
		f := newFixture(t)
		seedOf(f)
		f.failOn("ListPactConsumersByProvider")
		if _, err := f.svc.Interactions(f.ctx, ciProvider); !errors.Is(err, errBoom) {
			t.Fatalf("err = %v", err)
		}
	})
}

// --- readJar ---------------------------------------------------------------------

func TestReadJarOutcomes(t *testing.T) {
	ctx := context.Background()
	pact := deployedpacts.DeployedPactDTO{GroupID: "eu.wohlben.qits", ArtifactID: "a-pacts-p", PactVersion: "2026.1.1"}
	cases := []struct {
		name   string
		setup  func(j *fakeJars)
		reason string
		read   bool
	}{
		{"not found", func(*fakeJars) {}, "no such jar in the registry", false},
		{"failure", func(j *fakeJars) { j.failures["a-pacts-p:2026.1.1"] = "HTTP 500" }, "HTTP 500", false},
		{"empty body", func(j *fakeJars) { j.jars["a-pacts-p:2026.1.1"] = []byte{} }, "not a readable pact jar: the body is empty", false},
		{"not a zip", func(j *fakeJars) { j.jars["a-pacts-p:2026.1.1"] = []byte("not a jar") }, "not a readable pact jar: the body is not a zip", false},
		{"bad json", func(j *fakeJars) {
			j.jars["a-pacts-p:2026.1.1"] = buildJar(t, map[string]string{"pacts/a_p.json": "{"})
		}, "not a readable pact jar: unexpected end of JSON input", false},
		{"no pact for provider", func(j *fakeJars) {
			j.jars["a-pacts-p:2026.1.1"] = buildJar(t, map[string]string{"pacts/": "", "pacts/a_q.json": "{}"})
		}, "the jar holds no pacts/*_p.json", false},
		{"empty pact", func(j *fakeJars) {
			j.jars["a-pacts-p:2026.1.1"] = buildJar(t, map[string]string{"pacts/a_p.json": "{}"})
		}, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := newFakeJars()
			c.setup(j)
			s := &deployedpacts.Service{Jars: j}
			read, reason, url := s.ReadJar(ctx, pact, "p")
			if read != c.read || reason != c.reason || !strings.HasSuffix(url, "a-pacts-p-2026.1.1.jar") {
				t.Fatalf("got (%v, %q, %q)", read, reason, url)
			}
			// failures are not cached, successes are
			s.ReadJar(ctx, pact, "p")
			wantCalls := 2
			if c.read {
				wantCalls = 1
			}
			if j.calls["a-pacts-p:2026.1.1"] != wantCalls {
				t.Fatalf("downloads = %d, want %d", j.calls["a-pacts-p:2026.1.1"], wantCalls)
			}
		})
	}
	t.Run("no fetcher", func(t *testing.T) {
		s := &deployedpacts.Service{}
		read, reason, _ := s.ReadJar(ctx, pact, "p")
		if read || reason != "no maven jar fetcher configured" {
			t.Fatalf("got (%v, %q)", read, reason)
		}
	})
}

func TestReadJarCacheIsBounded(t *testing.T) {
	ctx := context.Background()
	j := newFakeJars()
	j.fallback = buildJar(t, map[string]string{"pacts/a_p.json": `{"interactions":[]}`})
	s := &deployedpacts.Service{Jars: j}
	for i := 0; i <= deployedpacts.MaxJarCacheSize; i++ {
		s.ReadJar(ctx, deployedpacts.DeployedPactDTO{GroupID: "g", ArtifactID: "a-pacts-p", PactVersion: fmt.Sprintf("2026.1.%d", i)}, "p")
	}
	jars, order, _, _ := s.CacheSizes()
	if jars != deployedpacts.MaxJarCacheSize || order != deployedpacts.MaxJarCacheSize {
		t.Fatalf("cache = %d/%d", jars, order)
	}
	// the oldest entry was evicted; the newest is still cached
	s.ReadJar(ctx, deployedpacts.DeployedPactDTO{GroupID: "g", ArtifactID: "a-pacts-p", PactVersion: "2026.1.0"}, "p")
	s.ReadJar(ctx, deployedpacts.DeployedPactDTO{GroupID: "g", ArtifactID: "a-pacts-p", PactVersion: fmt.Sprintf("2026.1.%d", deployedpacts.MaxJarCacheSize)}, "p")
	if j.calls["a-pacts-p:2026.1.0"] != 2 || j.calls[fmt.Sprintf("a-pacts-p:2026.1.%d", deployedpacts.MaxJarCacheSize)] != 1 {
		t.Fatalf("calls: oldest=%d newest=%d", j.calls["a-pacts-p:2026.1.0"], j.calls[fmt.Sprintf("a-pacts-p:2026.1.%d", deployedpacts.MaxJarCacheSize)])
	}
	s.ForgetCaches()
	if jars, order, idx, idxOrder := s.CacheSizes(); jars+order+idx+idxOrder != 0 {
		t.Fatal("ForgetCaches left entries behind")
	}
}

// --- parsePactJar ----------------------------------------------------------------

func TestParsePactJarTriggers(t *testing.T) {
	pj := `{"interactions":[
	  {"comments":{"references":{"qits-call":{"operationId":"getRun"},"qits-trigger":{"kind":"ui","app":"qits-landing-app","interaction":"show-run","route":"runs/:id"},"qits-via":{"repository":"qits-landing-kotlinapp"}}},
	   "providerStates":[{"name":"a run","params":{"id":"run-1"}}],"request":{"method":"GET","path":"/ci/api/runs/run-1"}},
	  {"comments":{"references":{"qits-call":{"operationId":"getRun"},"qits-trigger":{"kind":"ui","app":"qits-landing-app","interaction":"show-run","route":"runs/:id"},"qits-via":{"repository":"qits-landing-kotlinapp"}}},
	   "providerStates":[{"name":"a run","params":{"id":"run-1"}}],"request":{"method":"GET","path":"/ci/api/runs/run-1"}},
	  {"comments":{"references":{"qits-call":{"operationId":"getRun"},"qits-trigger":{"kind":"event","event":"RunFinished"}}},
	   "providerStates":[{"name":"a run","params":{"id":"run-1"}}],"request":{"method":"GET","path":"/ci/api/runs/run-1"}}
	]}`
	jar := buildJar(t, map[string]string{
		"pacts/b_qits-ci-service.json": pj,
		"pacts/a_qits-ci-service.json": `{"interactions":[{"request":{"method":"delete","path":"/ci/api/runs/run-1"}}]}`,
	})
	inter, traced, err := deployedpacts.ParsePactJar(jar, "qits-ci-service")
	if err != nil {
		t.Fatal(err)
	}
	// files are read in name order, identical interactions are reported once
	if len(inter) != 2 || inter[0].Method != "DELETE" || inter[1].Path != "/ci/api/runs/run-1" || *inter[1].OperationID != "getRun" {
		t.Fatalf("interactions = %+v", inter)
	}
	if len(traced) != 3 {
		t.Fatalf("traced = %+v", traced)
	}
	if traced[0].HasTrigger || traced[0].Via != nil {
		t.Errorf("traced[0] = %+v", traced[0])
	}
	ui := traced[1]
	if !ui.HasTrigger || ui.TriggerKind != "ui" || ui.TriggerApp != "qits-landing-app" || ui.Interact != "show-run" || ui.Route != "runs/:id" || ui.Via == nil || *ui.Via != "qits-landing-kotlinapp" {
		t.Errorf("ui = %+v", ui)
	}
	if ev := traced[2]; ev.TriggerKind != "event" || ev.Event != "RunFinished" || ev.Via != nil {
		t.Errorf("event = %+v", ev)
	}
}

// --- golden masters index ---------------------------------------------------------

func TestParseGoldenMasterIndex(t *testing.T) {
	const coord = "eu.wohlben.qits:qits-projects-golden-masters:2026.1201.2"
	idx := `{"formatVersion":1,"provider":"qits-projects","publishesRecorded":true,"states":[
	  {"name":"a refined ticket","operations":[{"operationId":"moveWorkStatus","publishes":["WorkStatusChanged"," "]},{"operationId":" "},{"operationId":"getWork"}]},
	  {"name":"a refined ticket","operations":[{"operationId":"moveWorkStatus","publishes":["EntityCommented","WorkStatusChanged"]}]},
	  {"name":"  ","operations":[{"operationId":"ignored"}]}
	]}`
	got, err := deployedpacts.ParseGoldenMasterIndex(coord, buildJar(t, map[string]string{"golden-masters/": "", "golden-masters/index.json": idx}))
	if err != nil {
		t.Fatal(err)
	}
	want := deployedpacts.GMIndex{
		Coordinate:        coord,
		PublishesRecorded: true,
		Operations: map[string]map[string][]string{
			"a refined ticket": {"moveWorkStatus": {"EntityCommented", "WorkStatusChanged"}, "getWork": {}},
		},
		Read: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	if _, err := deployedpacts.ParseGoldenMasterIndex(coord, nil); err == nil || err.Error() != "the body is empty" {
		t.Errorf("empty: %v", err)
	}
	if _, err := deployedpacts.ParseGoldenMasterIndex(coord, []byte("nope")); err == nil || err.Error() != "the body is not a zip" {
		t.Errorf("not zip: %v", err)
	}
	if _, err := deployedpacts.ParseGoldenMasterIndex(coord, buildJar(t, map[string]string{"golden-masters/index.json": "["})); err == nil {
		t.Error("bad json must fail")
	}
	missing, err := deployedpacts.ParseGoldenMasterIndex(coord, buildJar(t, map[string]string{"other.txt": "x"}))
	if err != nil || missing.Read || missing.Reason != "the golden masters "+coord+" could not be read: the jar holds no golden-masters/index.json" {
		t.Errorf("missing: %+v %v", missing, err)
	}
}

func TestReadGoldenMasterIndex(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	f.repo("qits-projects-service", nil, sp("cat-projects"), "OK")
	f.repo("qits-projects-old", nil, sp("cat-projects"), "ARCHIVED")
	at := func(d int) time.Time { return released.Add(time.Duration(d) * time.Hour) }
	rowOf := func(name, ver, repo string, occurred time.Time) store.ListArtifactsNamedWithSuffixRow {
		return store.ListArtifactsNamedWithSuffixRow{Name: name, Version: ver, Repository: sp(repo), OccurredAt: occurred}
	}
	rows := []store.ListArtifactsNamedWithSuffixRow{
		rowOf("eu.wohlben.qits:qits-projects-golden-masters", "2026.1201.1", "qits-projects-service", at(0)),
		rowOf("eu.wohlben.qits:qits-projects-golden-masters", "2026.1201.3", "qits-projects-old", at(1)),
		rowOf("eu.wohlben.qits:qits-projects-golden-masters", "2026.1201.2", "cat-projects", at(1)),
		rowOf("eu.wohlben.qits:qits-projects-b-golden-masters", "2026.1201.3", "qits-projects-service", at(1)),
		rowOf("eu.wohlben.qits:qits-ci-golden-masters", "2026.1301.1", "qits-ci-service", at(5)),
		rowOf("eu.wohlben.qits:-golden-masters", "2026.1301.1", "qits-projects-service", at(5)),
		rowOf("org.other:qits-projects-golden-masters", "2026.1301.1", "qits-projects-service", at(5)),
		{Name: "eu.wohlben.qits:x-golden-masters", Version: "2026.1301.1", OccurredAt: at(5)},
	}
	// newest by time, then version, then name; a retired spelling of the
	// provider counts as the provider
	const coord = "eu.wohlben.qits:qits-projects-golden-masters:2026.1201.3"
	f.jars.jars["qits-projects-golden-masters:2026.1201.3"] = buildJar(t, map[string]string{"golden-masters/index.json": `{"states":[]}`})
	got := f.svc.ReadGoldenMasterIndex(ctx, "qits-projects-service", rows)
	if !got.Read || got.Coordinate != coord || got.PublishesRecorded {
		t.Fatalf("got %+v", got)
	}
	// cached after a successful read
	f.svc.ReadGoldenMasterIndex(ctx, "qits-projects-service", rows)
	if n := f.jars.calls["qits-projects-golden-masters:2026.1201.3"]; n != 1 {
		t.Fatalf("downloads = %d", n)
	}

	if none := f.svc.ReadGoldenMasterIndex(ctx, "qits-nobody", rows); none.Read || none.Coordinate != "" || none.Reason != "" {
		t.Fatalf("none = %+v", none)
	}

	one := []store.ListArtifactsNamedWithSuffixRow{rowOf("eu.wohlben.qits:qits-ci-golden-masters", "2026.1301.1", "qits-ci-service", at(5))}
	const ciCoord = "eu.wohlben.qits:qits-ci-golden-masters:2026.1301.1"
	cases := []struct {
		name   string
		setup  func(s *deployedpacts.Service, j *fakeJars)
		reason string
	}{
		{"not found", func(*deployedpacts.Service, *fakeJars) {}, "the golden masters " + ciCoord + " could not be read: no such jar in the registry"},
		{"failure", func(_ *deployedpacts.Service, j *fakeJars) {
			j.failures["qits-ci-golden-masters:2026.1301.1"] = "HTTP 503"
		}, "the golden masters " + ciCoord + " could not be read: HTTP 503"},
		{"not a jar", func(_ *deployedpacts.Service, j *fakeJars) {
			j.jars["qits-ci-golden-masters:2026.1301.1"] = []byte("not a jar")
		}, "the golden masters " + ciCoord + " could not be read: not a readable golden-masters jar: the body is not a zip"},
		{"no fetcher", func(s *deployedpacts.Service, _ *fakeJars) { s.Jars = nil }, "the golden masters " + ciCoord + " could not be read: no jar fetcher configured"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := newFakeJars()
			s := &deployedpacts.Service{Q: f.q, Jars: j}
			c.setup(s, j)
			got := s.ReadGoldenMasterIndex(ctx, "qits-ci-service", one)
			if got.Read || got.Coordinate != ciCoord || got.Reason != c.reason {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestReadGoldenMasterIndexCacheIsBounded(t *testing.T) {
	f := newFixture(t)
	f.jars.fallback = buildJar(t, map[string]string{"golden-masters/index.json": `{"publishesRecorded":true,"states":[]}`})
	rowFor := func(i int) []store.ListArtifactsNamedWithSuffixRow {
		return []store.ListArtifactsNamedWithSuffixRow{{Name: "eu.wohlben.qits:p-golden-masters", Version: fmt.Sprintf("2026.1.%d", i), Repository: sp("p"), OccurredAt: released}}
	}
	for i := 0; i <= deployedpacts.MaxIndexCacheSize; i++ {
		if idx := f.svc.ReadGoldenMasterIndex(f.ctx, "p", rowFor(i)); !idx.Read {
			t.Fatalf("index %d unread: %+v", i, idx)
		}
	}
	_, _, idx, order := f.svc.CacheSizes()
	if idx != deployedpacts.MaxIndexCacheSize || order != deployedpacts.MaxIndexCacheSize {
		t.Fatalf("cache = %d/%d", idx, order)
	}
	f.svc.ReadGoldenMasterIndex(f.ctx, "p", rowFor(0))
	if n := f.jars.calls["p-golden-masters:2026.1.0"]; n != 2 {
		t.Fatalf("evicted index downloads = %d", n)
	}
}

// --- Traces --------------------------------------------------------------------------

// seedTraceScenario mirrors the "a consumer whose ui interaction reaches two
// providers and an event" provider state, whose recorded answer lives in
// golden-masters/.
func seedTraceScenario(f *fixture) {
	const (
		consumer   = "qits-landing-app"
		projects   = "qits-projects-service"
		ci         = "qits-ci-service"
		githost    = "qits-githost-service"
		workspaces = "qits-workspaces-service"
		docs       = "qits-docs-service"

		interaction      = "transition-work-status"
		otherInteraction = "show-run"
		route            = "projects/:slug/work/:id"
		pactVer          = "2026.1201.1"
		deployed         = "2026.1201.100"
		gmVer            = "2026.1201.2"
	)
	for _, a := range []struct{ repo, app string }{
		{consumer, "qits-landing-app"}, {projects, "qits-projects"}, {ci, "qits-ci"}, {githost, "qits-githost"}, {workspaces, "qits-workspaces"},
	} {
		f.deploy(a.repo, a.app, deployed)
	}
	f.edges(consumer, projects, ci, docs)
	f.edges(projects, ci, githost)
	f.edges(ci, projects)
	f.edges(workspaces, ci)

	f.seedPact(consumer, projects, pactVer, []row{
		uiRow(consumer, interaction, route, "POST", "/projects/api/work/qits-1/status", "moveWorkStatus", "a refined ticket"),
		uiRow(consumer, interaction, route, "POST", "/projects/api/work/qits-1/status", "moveWorkStatus", "a ticket in review"),
		uiRow(consumer, "show-work", route, "GET", "/projects/api/work/qits-1", "getWork", "a refined ticket"),
	})
	f.seedPact(consumer, ci, pactVer, []row{
		uiRow(consumer, interaction, "", "GET", "/ci/api/runs", "listRuns", "some runs"),
		uiRow(consumer, otherInteraction, "projects/:slug/ci/runs/:id", "GET", "/ci/api/runs/run-1", "getRun", "a run"),
	})
	f.artifact("maven", "eu.wohlben.qits:"+consumer+"-pacts-"+docs, pactVer, sp(consumer), released)
	f.seedPact(projects, ci, pactVer, []row{opRow("moveWorkStatus", "GET", "/ci/api/runs/run-1", "getRun", "a run")})
	f.seedPact(projects, githost, pactVer, []row{opRow("moveWorkStatus", "GET", "/githost/api/branches/main", "getBranch", "a branch")})
	f.seedPact(ci, projects, pactVer, []row{opRow("getRun", "POST", "/projects/api/work/qits-1/status", "moveWorkStatus", "a refined ticket")})
	f.seedPact(workspaces, ci, pactVer, []row{evRow("WorkStatusChanged", "GET", "/ci/api/runs/run-1", "getRun", "a run")})

	f.seedGM(projects, "qits-projects-golden-masters", gmVer,
		`{"formatVersion":1,"provider":"qits-projects","publishesRecorded":true,"states":[`+
			`{"name":"a refined ticket","operations":[{"operationId":"moveWorkStatus","method":"POST","status":200,"publishes":["WorkStatusChanged"]},{"operationId":"getWork","method":"GET","status":200}]},`+
			`{"name":"a ticket in review","operations":[{"operationId":"moveWorkStatus","method":"POST","status":200,"publishes":["WorkStatusChanged","EntityCommented"]}]}]}`)
	f.seedGM(ci, "qits-ci-golden-masters", gmVer,
		`{"formatVersion":1,"provider":"qits-ci","states":[{"name":"a run","operations":[{"operationId":"getRun","method":"GET","status":200}]}]}`)
	f.artifact("maven", "eu.wohlben.qits:qits-githost-golden-masters", gmVer, sp(githost), released)
	f.jars.jars["qits-githost-golden-masters:"+gmVer] = []byte("not a jar")
}

func TestTracesMatchesGoldenMaster(t *testing.T) {
	f := newFixture(t)
	seedTraceScenario(f)

	got, err := f.svc.Traces(f.ctx, " qits-landing-app ", "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../golden-masters/a-consumer-whose-ui-interaction-reaches-two-providers-and-an-event/listUserflowTraces.json")
	if err != nil {
		t.Fatal(err)
	}
	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if g := asJSON(t, got); !reflect.DeepEqual(g, want) {
		out, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("Traces differ from the golden master; got\n%s", out)
	}

	// The interaction filter narrows to one trace; unknown interactions give none.
	one, err := f.svc.Traces(f.ctx, "qits-landing-app", " show-run ")
	if err != nil {
		t.Fatal(err)
	}
	if len(one.Traces) != 1 || one.Traces[0].Interaction != "show-run" || !reflect.DeepEqual(one.Traces[0].Routes, []string{"projects/:slug/ci/runs/:id"}) {
		t.Fatalf("filtered = %+v", one.Traces)
	}
	none, err := f.svc.Traces(f.ctx, "qits-landing-app", "no-such-interaction")
	if err != nil {
		t.Fatal(err)
	}
	if none.Traces == nil || len(none.Traces) != 0 {
		t.Fatalf("none = %+v", none)
	}
}

func TestTracesDepthCapAndMissingRecordings(t *testing.T) {
	f := newFixture(t)
	const ver = "2026.1201.1"
	const n = deployedpacts.TraceDepthCap + 2
	repo := func(i int) string { return fmt.Sprintf("svc-%02d", i) }
	op := func(i int) string { return fmt.Sprintf("op%02d", i) }
	for i := 0; i <= n; i++ {
		f.deploy(repo(i), repo(i), "2026.1201.100")
	}
	// svc-00 is the ui; each svc-i calls svc-(i+1) when its own op is served.
	f.edges(repo(0), repo(1))
	f.seedPact(repo(0), repo(1), ver, []row{
		uiRow(repo(0), "start", "", "GET", "/1", op(1), "s"),
		// a call without operation id is grouped by its request
		{trigger: `{"kind":"ui","interaction":"start"}`, method: "GET", path: "/plain", state: "s"},
	})
	// the call above carries an empty operationId reference: fix the jar so it has none
	f.jars.jars[repo(0)+"-pacts-"+repo(1)+":"+ver] = buildJar(t, map[string]string{
		"pacts/" + repo(0) + "_" + repo(1) + ".json": `{"interactions":[
		  {"comments":{"references":{"qits-call":{"operationId":"op01"},"qits-trigger":{"kind":"ui","interaction":"start"},"qits-via":{"repository":"svc-00-web"}}},
		   "providerStates":[{"name":"s"},{"name":"t"}],"request":{"method":"GET","path":"/1"}},
		  {"comments":{"references":{"qits-trigger":{"kind":"ui","interaction":"start"}}},
		   "request":{"method":"GET","path":"/plain"}},
		  {"comments":{"references":{"qits-trigger":{"kind":"ui"}}},"request":{"method":"GET","path":"/no-slug"}},
		  {"comments":{"references":{"qits-trigger":{"kind":"operation","operationId":"x"}}},"request":{"method":"GET","path":"/not-ui"}}
		]}`,
	})
	for i := 1; i < n; i++ {
		f.edges(repo(i), repo(i+1))
		f.seedPact(repo(i), repo(i+1), ver, []row{opRow(op(i), "GET", fmt.Sprintf("/%d", i+1), op(i+1), "s")})
	}
	// svc-01 records publishes but not op01 in state "t".
	f.seedGM(repo(1), "svc-01-golden-masters", ver, `{"publishesRecorded":true,"states":[{"name":"s","operations":[{"operationId":"op01"}]}]}`)

	got, err := f.svc.Traces(f.ctx, repo(0), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Traces) != 1 || got.Traces[0].Interaction != "start" || len(got.Traces[0].Routes) != 0 {
		t.Fatalf("traces = %+v", got.Traces)
	}
	calls := got.Traces[0].Calls
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	// operation-id calls sort before request-keyed ones
	first, plain := calls[0], calls[1]
	if first.OperationID == nil || *first.OperationID != "op01" || plain.OperationID != nil || plain.Path != "/plain" {
		t.Fatalf("calls order = %+v / %+v", first, plain)
	}
	if plain.Calls == nil || len(plain.Calls) != 0 || plain.Unresolved != nil {
		t.Errorf("plain = %+v", plain)
	}
	if first.Via == nil || *first.Via != "svc-00-web" || !first.EventsRecorded || !reflect.DeepEqual(first.States, []string{"s", "t"}) {
		t.Errorf("first = %+v", first)
	}
	wantMissing := "the golden masters eu.wohlben.qits:svc-01-golden-masters:" + ver + " record no op01 in 't'"
	if first.Unresolved == nil || *first.Unresolved != wantMissing {
		t.Errorf("unresolved = %v", first.Unresolved)
	}
	// walk down the chain: depth 1..TraceDepthCap resolve, the next one is cut off
	c := first
	for depth := 1; depth <= deployedpacts.TraceDepthCap; depth++ {
		if len(c.Calls) != 1 {
			t.Fatalf("depth %d: calls = %+v", depth, c.Calls)
		}
		c = c.Calls[0]
	}
	if c.Unresolved == nil || *c.Unresolved != "depth" || len(c.Calls) != 0 || c.Provider != repo(deployedpacts.TraceDepthCap+1) {
		t.Fatalf("cut-off call = %+v", c)
	}
}

func TestTracesUnreadablePactsAndErrors(t *testing.T) {
	t.Run("consumer required", func(t *testing.T) {
		f := newFixture(t)
		_, err := f.svc.Traces(f.ctx, " ", "x")
		requireDomainError(t, err, deployedpacts.ErrBadRequest, "consumer names the consumer repository, and is required")
	})
	t.Run("deployments down", func(t *testing.T) {
		f := newFixture(t)
		seedTraceScenario(f)
		f.deployed.err = errors.New("down")
		_, err := f.svc.Traces(f.ctx, "qits-landing-app", "")
		requireDomainError(t, err, deployedpacts.ErrDeploymentsDown, "down")
	})
	for _, q := range []string{"ListPactProvidersByConsumer", "ListAllPactEdges", "ListApplicationProducers"} {
		t.Run("store failure "+q, func(t *testing.T) {
			f := newFixture(t)
			seedTraceScenario(f)
			f.failOn(q)
			if _, err := f.svc.Traces(f.ctx, "qits-landing-app", ""); !errors.Is(err, errBoom) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("golden masters listing unreadable degrades to unrecorded", func(t *testing.T) {
		f := newFixture(t)
		seedTraceScenario(f)
		// ListArtifactsNamedWithSuffix is shared with Of, so fail it only for the golden-masters suffix
		f.svc.Q = store.New(suffixFailingDB{DBTX: f.pool, suffix: "-golden-masters"})
		got, err := f.svc.Traces(f.ctx, "qits-landing-app", "transition-work-status")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range got.Traces[0].Calls {
			if c.EventsRecorded || len(c.Publishes) != 0 {
				t.Fatalf("call %+v should have no recordings", c)
			}
		}
	})
	t.Run("a downstream provider's unreadable pact is reported on the call", func(t *testing.T) {
		f := newFixture(t)
		seedTraceScenario(f)
		delete(f.jars.jars, "qits-projects-service-pacts-qits-githost-service:2026.1201.1")
		got, err := f.svc.Traces(f.ctx, "qits-landing-app", "transition-work-status")
		if err != nil {
			t.Fatal(err)
		}
		const why = "the pact eu.wohlben.qits:qits-projects-service-pacts-qits-githost-service:2026.1201.1 could not be read: no such jar in the registry"
		if !sliceHas(got.Unresolved, why) {
			t.Fatalf("unreadable = %v", got.Unresolved)
		}
		var found bool
		for _, c := range got.Traces[0].Calls {
			if c.Provider == "qits-projects-service" && c.Unresolved != nil && strings.Contains(*c.Unresolved, why) {
				found = true
			}
		}
		if !found {
			out, _ := json.MarshalIndent(got.Traces[0].Calls, "", " ")
			t.Fatalf("no call reports %q:\n%s", why, out)
		}
	})
}

func sliceHas(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}

// suffixFailingDB fails ListArtifactsNamedWithSuffix only when asked for one suffix.
type suffixFailingDB struct {
	store.DBTX
	suffix string
}

func (f suffixFailingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "-- name: ListArtifactsNamedWithSuffix ") && len(args) == 2 && args[1] == f.suffix {
		return nil, errBoom
	}
	return f.DBTX.Query(ctx, sql, args...)
}

// --- helpers -----------------------------------------------------------------------------

func TestFloorCalver(t *testing.T) {
	sorted := []string{"2026.1001.1", "2026.1101.1", "2026.1201.1"}
	cases := map[string]string{
		"2026.901.1":    "",
		"2026.1001.1":   "2026.1001.1",
		"2026.1115.5":   "2026.1101.1",
		"2026.1201.100": "2026.1201.1",
		"2027.1.1":      "2026.1201.1",
	}
	for target, want := range cases {
		if got := deployedpacts.FloorCalver(sorted, target); got != want {
			t.Errorf("floorCalver(%q) = %q, want %q", target, got, want)
		}
	}
	if got := deployedpacts.FloorCalver(nil, "2026.1.1"); got != "" {
		t.Errorf("empty list: %q", got)
	}
}

func TestParseTriggerEventName(t *testing.T) {
	cases := map[string]string{
		"WorkStatusChanged":                     "WorkStatusChanged",
		"  WorkStatusChanged  when status=done": "WorkStatusChanged",
		"*":                                     "",
		"* anything":                            "",
		"   ":                                   "",
	}
	for in, want := range cases {
		if got := deployedpacts.ParseTriggerEventName(in); got != want {
			t.Errorf("parseTriggerEventName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSmallHelpers(t *testing.T) {
	m := map[string]any{"a": map[string]any{"b": map[string]any{"c": "x"}}, "s": "str"}
	if got := deployedpacts.MapAt(m, "a", "b"); got["c"] != "x" {
		t.Errorf("MapAt = %v", got)
	}
	if got := deployedpacts.MapAt(m, "s", "b"); got != nil {
		t.Errorf("MapAt through non-map = %v", got)
	}
	if got := deployedpacts.MapAt(nil, "a"); got != nil {
		t.Errorf("MapAt nil = %v", got)
	}
	if deployedpacts.StrVal(" x ") != "x" || deployedpacts.StrVal(3) != "" {
		t.Error("StrVal")
	}
	if deployedpacts.OptStr("  ") != nil || *deployedpacts.OptStr(" y ") != "y" {
		t.Error("OptStr")
	}
	a, b := "a", "b"
	cmp := []struct {
		x, y *string
		want int
	}{{nil, nil, 0}, {nil, &a, 1}, {&a, nil, -1}, {&a, &b, -1}, {&b, &a, 1}, {&a, &a, 0}}
	for _, c := range cmp {
		if got := deployedpacts.CmpOptStr(c.x, c.y); got != c.want {
			t.Errorf("CmpOptStr(%v,%v) = %d", c.x, c.y, got)
		}
	}
	if got := deployedpacts.SortedKeys(nil); got == nil || len(got) != 0 {
		t.Error("SortedKeys(nil) must be empty, not nil")
	}
	if got := deployedpacts.SortedKeys(map[string]bool{"b": true, "a": true}); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("SortedKeys = %v", got)
	}
	if !deployedpacts.SliceContains([]string{"a"}, "a") || deployedpacts.SliceContains(nil, "a") {
		t.Error("SliceContains")
	}
	de := &deployedpacts.DomainError{Kind: deployedpacts.ErrBadRequest, Message: "m"}
	if de.Error() != "m" || !errors.Is(de, deployedpacts.ErrBadRequest) {
		t.Error("DomainError")
	}
	if now := (&deployedpacts.Service{}).Now(); now.Location() != time.UTC || time.Since(now) > time.Minute {
		t.Errorf("default clock = %v", now)
	}
}

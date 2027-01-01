package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	repoName   = "contract-service"
	repoID     = "0c0a1d1e-0000-4000-8000-00000000c0de"
	headSHA    = "3f1a9c0b7d2e4f5a6b8c9d0e1f2a3b4c5d6e7f80"
	bumpSHA    = "d1e2b3a4c5d6e7f8091a2b3c4d5e6f708192a3b4"
	unknownID  = "0b0b0b0b-0000-4000-8000-00000000dead"
	artifactNm = "eu.wohlben.qits:contract-core"
)

var scannedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type client struct {
	t   *testing.T
	url string
	tok string
}

func (c client) do(method, path, body string) (int, []byte) {
	c.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, c.url+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.tok != "" {
		req.Header.Set("Authorization", "Bearer "+c.tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func (c client) get(path string) (int, []byte) { c.t.Helper(); return c.do(http.MethodGet, path, "") }

func (c client) post(path, body string) (int, []byte) {
	c.t.Helper()
	return c.do(http.MethodPost, path, body)
}

func message(t *testing.T, raw []byte) string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode error body %q: %v", raw, err)
	}
	return m["message"]
}

func exec(t *testing.T, env *testkit.Env, sql string, args ...any) {
	t.Helper()
	if _, err := env.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("seed: %v\n%s", err, sql)
	}
}

// seed records one scanned repository pinning an internal library and an
// external image, a released artifact with an SBOM, and a finished scan.
func seed(t *testing.T, env *testkit.Env) (scanID string) {
	t.Helper()
	exec(t, env, `INSERT INTO mt_project (id, slug) VALUES ('qits', 'qits'), ('00000000-0000-4000-8000-0000000000b1', 'other')`)
	exec(t, env, `
		INSERT INTO mt_repository (name, project, catalog_id, archetype, main_branch, last_scan_at, head_sha, status, dependency_bumps)
		VALUES ($1, 'qits', $2, 'SERVICE', 'main', $3, $4, 'OK', true)`, repoName, repoID, scannedAt, headSHA)
	exec(t, env, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, range, kind, location)
		VALUES ($1, $2, 'pom.xml', 'maven', $3, '2026.901.1', NULL, 'INTERNAL', 'dependencies')`,
		uuid.NewString(), repoName, artifactNm)
	exec(t, env, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, range, kind, location)
		VALUES ($1, $2, 'Dockerfile', 'docker', 'eclipse-temurin', '21-jre', NULL, 'EXTERNAL', 'FROM')`,
		uuid.NewString(), repoName)
	exec(t, env, `
		INSERT INTO mt_group (id, repository, name, ordinal, patterns, source, kind)
		VALUES ($1, $2, 'dependencies', 0, '[]', 'DEFAULT', 'INTERNAL')`, uuid.NewString(), repoName)

	artID := uuid.NewString()
	exec(t, env, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, project_id, section, occurred_at, sbom_status, ingested_at)
		VALUES ($1, 'maven', $2, '2026.901.1', $3, 'qits', 'artifacts', $4, 'INGESTED', $4)`,
		artID, artifactNm, repoName, scannedAt)
	if err := env.Graph.RefreshEdges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := env.Graph.RefreshSummary(context.Background()); err != nil {
		t.Fatal(err)
	}

	scanID = uuid.NewString()
	exec(t, env, `
		INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at, finished_at)
		VALUES ($1, 'INTERNAL', $2, 'MANUAL', 'SUCCEEDED', $3, $4)`, scanID, repoName, scannedAt, scannedAt.Add(30*time.Second))
	return scanID
}

func TestRoutesAnswerWithSeededData(t *testing.T) {
	env := testkit.Start(t)
	scanID := seed(t, env)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	writer := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:desk")}

	// A small memory report so the dry run has something to read.
	env.Peers.Answer("/observability/api/memory?days=11",
		`{"days":11,"from":"2025-12-22","until":"2026-01-01","services":[]}`)

	cases := []struct {
		path     string
		status   int
		contains string
	}{
		{"/maintenance/api/repositories", 200, repoName},
		{"/maintenance/api/repositories/" + repoName, 200, headSHA},
		{"/maintenance/api/repositories/" + repoName + "/downstream", 200, ""},
		{"/maintenance/api/repositories/" + repoName + "/dependents", 200, ""},
		{"/maintenance/api/repositories/" + repoName + "/archive-blockers", 200, ""},
		{"/maintenance/api/dependencies/dependents?ecosystem=maven&name=" + url.QueryEscape(artifactNm), 200, `"dependents":[]`},
		{"/maintenance/api/dependencies/dependents?ecosystem=maven&name=" + url.QueryEscape(artifactNm) + "&all=TRUE", 200, `"dependents":[]`},
		{"/maintenance/api/artifacts", 200, artifactNm},
		{"/maintenance/api/artifacts/versions?type=maven&name=" + url.QueryEscape(artifactNm), 200, "2026.901.1"},
		{"/maintenance/api/artifacts/versions?ecosystem=maven&name=" + url.QueryEscape(artifactNm), 200, "2026.901.1"},
		{"/maintenance/api/scans/" + scanID, 200, scanID},
		{"/maintenance/api/adoption/by-release?repository=" + repoName + "&version=2026.901.1", 200, ""},
		{"/maintenance/api/adoption/latest?project=00000000-0000-4000-8000-0000000000b1", 200, ""},
		{"/maintenance/api/dependencies", 200, artifactNm},
		{"/maintenance/api/dependencies?name=eu.wohlben.*&kind=internal", 200, artifactNm},
		{"/maintenance/api/dependencies?kind=EXTERNAL", 200, "eclipse-temurin"},
		{"/maintenance/api/pins", 200, repoName},
		{"/maintenance/api/pins/images", 200, "eclipse-temurin"},
		{"/maintenance/api/bumps/standing", 200, ""},
		{"/maintenance/api/bumps/standing?project=qits&repository=" + repoID, 200, `"standing":[`},
		{"/maintenance/api/bumps/standing?project=nobody-can-look-this-up", 503, "the projects could not be read from qits-projects"},
		{"/maintenance/api/deployed-pacts?provider=" + repoName, 200, repoName},
		{"/maintenance/api/deployed-pacts/interactions?provider=" + repoName, 200, repoName},
		{"/maintenance/api/userflows/traces?consumer=" + repoName, 200, repoName},
		{"/maintenance/api/memory-limits", 200, "evaluatedAt"},
		{"/maintenance/q/openapi", 200, "openapi"},
		{"/maintenance/q/health/started", 200, "UP"},
		{"/maintenance/q/health/ready", 200, "UP"},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			status, body := reader.get(c.path)
			if status != c.status {
				t.Fatalf("status %d, want %d: %s", status, c.status, body)
			}
			if c.contains != "" && !strings.Contains(string(body), c.contains) {
				t.Fatalf("body lacks %q: %s", c.contains, body)
			}
		})
	}

	t.Run("sbom check runs, then reads back", func(t *testing.T) {
		if status, body := reader.get("/maintenance/api/sbom-check"); status != http.StatusNotFound {
			t.Fatalf("before any run: %d %s", status, body)
		}
		status, body := writer.post("/maintenance/api/sbom-check/runs", "")
		if status != http.StatusAccepted {
			t.Fatalf("run: %d %s", status, body)
		}
		var report sbomcheck.ReportDTO
		if err := json.Unmarshal(body, &report); err != nil {
			t.Fatal(err)
		}
		status, body = reader.get("/maintenance/api/sbom-check")
		if status != http.StatusOK || !strings.Contains(string(body), "ranAt") {
			t.Fatalf("read back: %d %s", status, body)
		}
	})

	t.Run("a scan is queued", func(t *testing.T) {
		status, body := writer.post("/maintenance/api/scans", `{"scope":"internal","repository":" `+repoName+` "}`)
		if status != http.StatusAccepted {
			t.Fatalf("%d %s", status, body)
		}
		var resp map[string]string
		if err := json.Unmarshal(body, &resp); err != nil || uuid.Validate(resp["id"]) != nil {
			t.Fatalf("id: %s (%v)", body, err)
		}
		env.Work.AwaitIdle()
		if status, body := reader.get("/maintenance/api/scans/" + resp["id"]); status != 200 || !strings.Contains(string(body), "INTERNAL") {
			t.Fatalf("queued scan reads back %d %s", status, body)
		}
	})

	t.Run("an empty scan body means ALL", func(t *testing.T) {
		status, body := writer.post("/maintenance/api/scans", "")
		if status != http.StatusAccepted {
			t.Fatalf("%d %s", status, body)
		}
		env.Work.AwaitIdle()
	})

	t.Run("deployments answering garbage", func(t *testing.T) {
		env.Peers.Answer("/deployments/api/pins", "not json")
		defer env.Peers.Reset()
		for _, path := range []string{"/maintenance/api/pins", "/maintenance/api/pins/images"} {
			status, body := reader.get(path)
			if status != http.StatusServiceUnavailable || !strings.Contains(message(t, body), "qits-deployments") {
				t.Fatalf("%s: %d %s", path, status, body)
			}
		}
	})

	// The clean-up deletes nothing while an open request's pins are unknown (qits-5370).
	t.Run("an open release request nobody can read", func(t *testing.T) {
		defer env.Peers.Reset()
		const listing = "/release/api/projects/qits/release-requests"
		// In this order: the read after the loop needs the listing of cs-rr-1.
		for _, c := range []struct{ listed, says string }{
			{"not json", "project qits"},
			{`{"requests":[{"qualifiedId":"cs-rr-1","repoName":"` + repoName + `","state":"READY","mergedSha":"` + headSHA + `"}]}`, "cs-rr-1"},
		} {
			env.Peers.Answer(listing, c.listed)
			for _, path := range []string{"/maintenance/api/pins", "/maintenance/api/pins/images"} {
				status, answer := reader.get(path)
				if status != http.StatusServiceUnavailable || !strings.Contains(message(t, answer), c.says) {
					t.Fatalf("%s: %d %s", path, status, answer)
				}
			}
		}
		env.Peers.Answer("/git/qits/"+repoName+"/tree/"+headSHA+"?recursive=true", `{"entries":[{"path":"go.mod","type":"blob","sha":"b1"}]}`)
		env.Peers.AnswerBytes("/git/qits/"+repoName+"/blob/"+headSHA+"/go.mod", []byte("module x\n\nrequire qits.wohlben.eu/qits-lib v0.1.2\n"))
		status, answer := reader.get("/maintenance/api/pins")
		if status != http.StatusOK || !strings.Contains(string(answer), "the open release request cs-rr-1") || !strings.Contains(string(answer), "v0.1.2") {
			t.Fatalf("%d %s", status, answer)
		}
	})

	// qits-orchestrator retries a 503 of the keep-set, not a 500 (qits-4737).
	t.Run("qits-deployments answering garbage", func(t *testing.T) {
		env.Peers.Answer("/deployments/api/pins", "not json")
		defer env.Peers.Reset()
		status, body := reader.get("/maintenance/api/pins")
		if status != http.StatusServiceUnavailable || !strings.Contains(message(t, body), "qits-deployments") {
			t.Fatalf("%d %s", status, body)
		}
	})

	// The keep-set names the pacts of what is deployed, without qits-system (qits-6007).
	t.Run("qits-system gone", func(t *testing.T) {
		env.Peers.Answer("/system/api/pins", "not json")
		defer env.Peers.Reset()
		exec(t, env, `
			INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, 'maven', 'eu.wohlben.qits:qits-c-service-pacts-qits-p-service', '2026.1101.1', 'qits-c-service', now(), 'INGESTED')`,
			uuid.NewString())
		if status, body := reader.get("/maintenance/api/pins"); status != http.StatusOK {
			t.Fatalf("%d %s", status, body)
		}
	})

	t.Run("an ingest is queued", func(t *testing.T) {
		status, body := writer.post("/maintenance/api/artifacts/ingest",
			`{"ecosystem":"MAVEN","name":" `+artifactNm+` ","version":"2026.902.1"}`)
		if status != http.StatusAccepted {
			t.Fatalf("%d %s", status, body)
		}
		var resp map[string]string
		if err := json.Unmarshal(body, &resp); err != nil || resp["id"] == "" {
			t.Fatalf("id: %s (%v)", body, err)
		}
		env.Work.AwaitIdle()
	})
}

func TestRefusals(t *testing.T) {
	env := testkit.Start(t)
	anon := client{t: t, url: env.URL}
	agent := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	ci := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:ci-run")}
	outsider := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:nobody")}

	cases := []struct {
		name   string
		c      client
		method string
		path   string
		status int
	}{
		{"no token on a read", anon, "GET", "/maintenance/api/repositories", 401},
		{"no token on a write", anon, "POST", "/maintenance/api/scans", 401},
		{"no role on a read", outsider, "GET", "/maintenance/api/artifacts", 403},
		{"agent may not scan", agent, "POST", "/maintenance/api/scans", 403},
		{"agent may not ingest", agent, "POST", "/maintenance/api/artifacts/ingest", 403},
		{"agent may not run the sbom check", agent, "POST", "/maintenance/api/sbom-check/runs", 403},
		{"ci may not read repositories", ci, "GET", "/maintenance/api/repositories", 403},
		{"ci reads deployed pacts", ci, "GET", "/maintenance/api/deployed-pacts?provider=x", 200},
		{"probes need no token", anon, "GET", "/maintenance/q/health/started", 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := c.c.do(c.method, c.path, "")
			if status != c.status {
				t.Fatalf("status %d, want %d: %s", status, c.status, body)
			}
		})
	}
}

func TestBadInput(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	writer := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:admin")}

	cases := []struct {
		name     string
		c        client
		method   string
		path     string
		body     string
		status   int
		contains string
	}{
		{"dependents without a name", reader, "GET", "/maintenance/api/dependencies/dependents?ecosystem=maven", "", 400, "ecosystem and name"},
		{"versions without a type", reader, "GET", "/maintenance/api/artifacts/versions?name=x", "", 400, "type and name"},
		// Retired with mt_bump_dependency (qits-4320): nothing recorded a bump's changes.
		{"dependency changes are retired", reader, "GET", "/maintenance/api/dependency-changes?sha=" + bumpSHA, "", 404, ""},
		{"scan that is not a uuid", reader, "GET", "/maintenance/api/scans/nope", "", 404, "no such scan: nope"},
		{"unknown scan", reader, "GET", "/maintenance/api/scans/" + unknownID, "", 404, "no such scan"},
		{"by-release without a version", reader, "GET", "/maintenance/api/adoption/by-release?repository=x", "", 400, "both a repository and a version"},
		{"unknown repository", reader, "GET", "/maintenance/api/repositories/contract-unknown-service", "", 404, "contract-unknown-service"},
		{"unknown dependency kind", reader, "GET", "/maintenance/api/dependencies?kind=sideways", "", 400, "kind must be INTERNAL or EXTERNAL, not 'sideways'"},
		{"pins of an empty inventory", reader, "GET", "/maintenance/api/pins", "", 503, "inventory is empty"},
		{"images of an empty inventory", reader, "GET", "/maintenance/api/pins/images", "", 503, "inventory is empty"},
		// Retired with the bump table (qits-4336): qits-release runs the bumps, nothing wrote it.
		{"bumps are retired", reader, "GET", "/maintenance/api/bumps", "", 404, ""},
		{"pending bumps are retired", reader, "GET", "/maintenance/api/bumps/pending", "", 404, ""},
		{"a bump is retired", reader, "GET", "/maintenance/api/bumps/" + unknownID, "", 404, ""},
		{"deployed pacts without a provider", reader, "GET", "/maintenance/api/deployed-pacts", "", 400, "provider"},
		{"interactions without a provider", reader, "GET", "/maintenance/api/deployed-pacts/interactions", "", 400, "provider"},
		{"traces without a consumer", reader, "GET", "/maintenance/api/userflows/traces", "", 400, "consumer"},
		{"memory limits without a report", reader, "GET", "/maintenance/api/memory-limits", "", 503, "could not be made"},
		{"ingest with malformed json", writer, "POST", "/maintenance/api/artifacts/ingest", "{not json", 400, "an ingest names an ecosystem"},
		{"ingest without a body", writer, "POST", "/maintenance/api/artifacts/ingest", "", 400, "an ingest names an ecosystem"},
		{"ingest of an unknown ecosystem", writer, "POST", "/maintenance/api/artifacts/ingest", `{"ecosystem":"cargo","name":"x","version":"1"}`, 400, "unknown ecosystem 'cargo'"},
		{"ingest without a version", writer, "POST", "/maintenance/api/artifacts/ingest", `{"ecosystem":"maven","name":"x","version":"  "}`, 400, "both a name and a version"},
		{"scan of an unknown scope", writer, "POST", "/maintenance/api/scans", `{"scope":"some"}`, 400, "scope must be INTERNAL, EXTERNAL or ALL, not 'some'"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := c.c.do(c.method, c.path, c.body)
			if status != c.status {
				t.Fatalf("status %d, want %d: %s", status, c.status, body)
			}
			if c.contains != "" && !strings.Contains(message(t, body), c.contains) {
				t.Fatalf("message lacks %q: %s", c.contains, body)
			}
		})
	}

	t.Run("presence probe failing", func(t *testing.T) {
		exec(t, env, `
			INSERT INTO mt_artifact (id, ecosystem, name, version, repository, project_id, section, occurred_at, sbom_status)
			VALUES ($1, 'maven', 'eu.wohlben.qits:contract-no-sbom', '2026.1001.1', NULL, 'qits', 'artifacts', $2, 'MISSING')`,
			uuid.NewString(), scannedAt)
		prev := env.SbomCheck.Presence
		env.SbomCheck.Presence = failingPresence{}
		defer func() { env.SbomCheck.Presence = prev }()
		status, body := writer.post("/maintenance/api/sbom-check/runs", "")
		if status != http.StatusBadGateway || !strings.Contains(message(t, body), "could not check presence") {
			t.Fatalf("%d %s", status, body)
		}
	})
}

type failingPresence struct{}

func (failingPresence) PresentVersions(context.Context, string, string) (map[string]bool, error) {
	return nil, errors.New("qits-artifacts is down")
}

type failingReports struct{}

func (failingReports) MemoryReport(context.Context, int) (memlimit.Report, error) {
	return memlimit.Report{}, errors.New("unreachable")
}

// brokenDeps wires every service over a pool that is already closed, without
// an auth validator or probes, so every query fails and every route answers
// its internal-error branch.
func brokenDeps(t *testing.T) server.Deps {
	t.Helper()
	pool := testkit.OpenDB(t)
	pool.Close()
	return depsOn(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// depsOn wires every service over pool, without an auth validator or probes.
func depsOn(pool *db.Pool, log *slog.Logger) server.Deps {
	q := store.New(pool)
	g := graph.Service{Q: q, Log: log}
	sb := sbom.Service{Q: q, Graph: g, Submit: func(string, func(context.Context)) {}, Log: log}
	dp := &deployedpacts.Service{Q: q, Log: log}
	return server.Deps{
		Graph:         g,
		Reads:         reads.Service{Q: q},
		Adoption:      adoption.Service{Q: q, Graph: g, Log: log},
		Inventory:     inventory.Service{Q: q, Graph: g, DeployedPacts: dp, Log: log},
		DeployedPacts: dp,
		Sbom:          sb,
		SbomCheck:     &sbomcheck.Service{Q: q, Ingest: sb, Log: log},
		Scan:          scan.Service{Q: q, Graph: g, Submit: sb.Submit, Log: log},
		Bumps:         &bump.Dispatcher{Q: q, Cfg: config.Config{}, Log: log},
		MemoryLimits:  memlimit.Service{Files: q, Reports: failingReports{}},
		Log:           log,
	}
}

// failingDoors are the doors that log and answer a query's failure, with that
// answer's status.
var failingDoors = []struct {
	method string
	path   string
	body   string
	status int
}{
	{"GET", "/maintenance/api/repositories/x/downstream", "", 500},
	{"GET", "/maintenance/api/dependencies/dependents?ecosystem=maven&name=x", "", 500},
	{"GET", "/maintenance/api/artifacts", "", 500},
	{"GET", "/maintenance/api/artifacts/versions?type=maven&name=x", "", 500},
	{"GET", "/maintenance/api/repositories/x/dependents", "", 500},
	{"GET", "/maintenance/api/repositories/x/archive-blockers", "", 500},
	{"GET", "/maintenance/api/scans/" + unknownID, "", 500},
	{"GET", "/maintenance/api/sbom-check", "", 500},
	{"GET", "/maintenance/api/adoption/by-release?repository=x&version=1", "", 500},
	{"GET", "/maintenance/api/adoption/latest", "", 500},
	{"GET", "/maintenance/api/repositories", "", 500},
	{"GET", "/maintenance/api/repositories/x", "", 500},
	{"GET", "/maintenance/api/dependencies", "", 500},
	{"GET", "/maintenance/api/pins", "", 500},
	{"GET", "/maintenance/api/pins/images", "", 500},
	{"POST", "/maintenance/api/artifacts/ingest", `{"ecosystem":"maven","name":"g:a","version":"1"}`, 500},
	{"GET", "/maintenance/api/deployed-pacts?provider=x", "", 500},
	{"GET", "/maintenance/api/deployed-pacts/interactions?provider=x", "", 500},
	{"GET", "/maintenance/api/pact-edges", "", 500},
	{"GET", "/maintenance/api/userflows/traces?consumer=x", "", 500},
	{"POST", "/maintenance/api/sbom-check/runs", "", 500},
	{"POST", "/maintenance/api/scans", `{"scope":"ALL"}`, 500},
	{"GET", "/maintenance/api/memory-limits", "", 503},
	{"GET", "/maintenance/api/bumps/standing", "", 500},
}

func TestInternalErrors(t *testing.T) {
	srv := httptest.NewServer(server.New(brokenDeps(t)))
	defer srv.Close()
	c := client{t: t, url: srv.URL}

	cases := append(slices.Clip(failingDoors), []struct {
		method string
		path   string
		body   string
		status int
	}{
		// Without a probes registry only the started probe is mounted.
		{"GET", "/maintenance/q/health/started", "", 200},
		{"GET", "/maintenance/q/health/ready", "", 404},
	}...)
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			status, body := c.do(tc.method, tc.path, tc.body)
			if status != tc.status {
				t.Fatalf("status %d, want %d: %s", status, tc.status, body)
			}
		})
	}
}

func TestMemoryLimitsNotConfigured(t *testing.T) {
	srv := httptest.NewServer(server.New(server.Deps{Probes: &health.Registry{}}))
	defer srv.Close()
	status, body := client{t: t, url: srv.URL}.get("/maintenance/api/memory-limits")
	if status != http.StatusServiceUnavailable || !strings.Contains(message(t, body), "not configured") {
		t.Fatalf("%d %s", status, body)
	}
}

func TestRegisterOnAPlainMux(t *testing.T) {
	mux := http.NewServeMux()
	server.Register(mux, server.Deps{})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/maintenance/q/health/started", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "UP") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

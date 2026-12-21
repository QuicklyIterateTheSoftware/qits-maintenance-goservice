package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// eJReadPaths are the read doors the coordinator reads; every one answers 200
// over the seed() estate.
func eJReadPaths(bumpID, scanID string) []string {
	return []string{
		"/maintenance/api/repositories",
		"/maintenance/api/repositories/" + repoName,
		"/maintenance/api/repositories/" + repoName + "/downstream",
		"/maintenance/api/repositories/" + repoName + "/dependents",
		"/maintenance/api/repositories/" + repoName + "/archive-blockers",
		"/maintenance/api/dependencies/dependents?ecosystem=maven&name=" + url.QueryEscape(artifactNm),
		"/maintenance/api/artifacts",
		"/maintenance/api/artifacts/versions?type=maven&name=" + url.QueryEscape(artifactNm),
		"/maintenance/api/dependency-changes?sha=" + bumpSHA,
		"/maintenance/api/scans/" + scanID,
		"/maintenance/api/adoption/by-release?repository=" + repoName + "&version=2026.901.1",
		"/maintenance/api/adoption/latest?project=qits",
		"/maintenance/api/dependencies",
		"/maintenance/api/pins",
		"/maintenance/api/pins/images",
		"/maintenance/api/bumps",
		"/maintenance/api/bumps/pending",
		"/maintenance/api/bumps/" + bumpID,
		"/maintenance/api/bumps/standing",
		"/maintenance/api/deployed-pacts?provider=" + repoName,
		"/maintenance/api/deployed-pacts/interactions?provider=" + repoName,
		"/maintenance/api/userflows/traces?consumer=" + repoName,
	}
}

// TestJavaDeskAccess covers DeskAccessTest: a desk caller (and a desk admin)
// reads every door the coordinator reads, and scans and ingests like it.
func TestJavaDeskAccess(t *testing.T) {
	env := testkit.Start(t)
	bumpID, scanID := seed(t, env)
	for _, role := range []string{"qits:admin", "qits:desk", "qits:desk-admin"} {
		c := client{t: t, url: env.URL, tok: env.Idp.Mint(t, role)}
		t.Run(role+" reads everything", func(t *testing.T) {
			for _, path := range eJReadPaths(bumpID, scanID) {
				if status, body := c.get(path); status != http.StatusOK {
					t.Errorf("%s: %d %s", path, status, body)
				}
			}
		})
		t.Run(role+" scans and ingests", func(t *testing.T) {
			if status, body := c.post("/maintenance/api/scans", `{"scope":"INTERNAL"}`); status != http.StatusAccepted {
				t.Fatalf("scan: %d %s", status, body)
			}
			if status, body := c.post("/maintenance/api/artifacts/ingest",
				`{"ecosystem":"maven","name":"`+artifactNm+`","version":"2026.902.1"}`); status != http.StatusAccepted {
				t.Fatalf("ingest: %d %s", status, body)
			}
			env.Work.AwaitIdle()
		})
	}
}

// TestJavaAgentReadAccess_Boundary covers AgentReadAccessTest's boundary: the
// agent reads every read door, and a role outside every allowed set is refused
// on each of them.
func TestJavaAgentReadAccess_Boundary(t *testing.T) {
	env := testkit.Start(t)
	bumpID, scanID := seed(t, env)
	agent := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	outsider := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:viewer")}
	for _, path := range eJReadPaths(bumpID, scanID) {
		if status, body := agent.get(path); status != http.StatusOK {
			t.Errorf("agent %s: %d %s", path, status, body)
		}
		if status, _ := outsider.get(path); status != http.StatusForbidden {
			t.Errorf("outsider %s: %d, want 403", path, status)
		}
	}
}

// eJCountingIdp fronts the fake idp and counts discovery-document reads.
func eJCountingIdp(t *testing.T, idp *testkit.Idp) (string, *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(idp.URL)
	if err != nil {
		t.Fatal(err)
	}
	target.Path = ""
	proxy := httputil.NewSingleHostReverseProxy(target)
	var discovery atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration") {
			discovery.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/idp", &discovery
}

// TestJavaBearerIssuer covers BearerIssuerTest: the validator reads the idp's
// discovery document, accepts a bearer from the issuer it publishes, and
// refuses one from another issuer.
func TestJavaBearerIssuer(t *testing.T) {
	env := testkit.Start(t)
	idpURL, discovery := eJCountingIdp(t, env.Idp)
	srv := httptest.NewServer(server.New(server.Deps{
		Auth:      &auth.Validator{IdpURL: idpURL},
		Inventory: env.Inventory,
		Log:       nil,
	}))
	t.Cleanup(srv.Close)

	t.Run("a bearer from the published issuer is accepted", func(t *testing.T) {
		c := client{t: t, url: srv.URL, tok: env.Idp.Mint(t, "qits:agent")}
		if status, body := c.get("/maintenance/api/repositories"); status != http.StatusOK {
			t.Fatalf("%d %s", status, body)
		}
	})
	t.Run("the tenant read the discovery document", func(t *testing.T) {
		if discovery.Load() == 0 {
			t.Fatal("the validator never read /.well-known/openid-configuration")
		}
	})
	t.Run("a bearer from another issuer is refused", func(t *testing.T) {
		other := testkit.NewIdp(t)
		c := client{t: t, url: srv.URL, tok: other.Mint(t, "qits:admin")}
		if status, body := c.get("/maintenance/api/repositories"); status != http.StatusUnauthorized {
			t.Fatalf("%d %s, want 401", status, body)
		}
	})
}

// TestJavaMaintenanceApi_AScanIsAcceptedWithAnIdAndItsRowSaysWhatItCovered:
// the scan answers 202 with a uuid, and its row names the scope, the
// repository and the manual trigger it was asked with.
func TestJavaMaintenanceApi_AScanIsAcceptedWithAnIdAndItsRowSaysWhatItCovered(t *testing.T) {
	env := testkit.Start(t)
	writer := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:admin")}
	status, body := writer.post("/maintenance/api/scans", `{"scope":"external","repository":"qits-x-service"}`)
	if status != http.StatusAccepted {
		t.Fatalf("%d %s", status, body)
	}
	var accepted map[string]string
	if err := json.Unmarshal(body, &accepted); err != nil || uuid.Validate(accepted["id"]) != nil {
		t.Fatalf("id: %s (%v)", body, err)
	}
	env.Work.AwaitIdle()
	status, body = writer.get("/maintenance/api/scans/" + accepted["id"])
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	var row reads.ScanDTO
	if err := json.Unmarshal(body, &row); err != nil {
		t.Fatal(err)
	}
	if row.ID != accepted["id"] || row.Scope != "EXTERNAL" || row.Repository == nil || *row.Repository != "qits-x-service" ||
		row.Trigger != "MANUAL" || row.FinishedAt == nil {
		t.Fatalf("row: %+v", row)
	}
}

// TestJavaMaintenanceApi_WhoPinsThisDependencyIsAnswerableAcrossTheWholeInventory:
// one dependency pinned by two repositories is one row naming both pins.
func TestJavaMaintenanceApi_WhoPinsThisDependencyIsAnswerableAcrossTheWholeInventory(t *testing.T) {
	env := testkit.Start(t)
	for _, r := range []struct{ repo, ver, path string }{
		{"qits-a-service", "1.0", "pom.xml"},
		{"qits-b-service", "1.1", "service/pom.xml"},
	} {
		exec(t, env, `INSERT INTO mt_repository (name, project, status) VALUES ($1, 'qits', 'OK')`, r.repo)
		exec(t, env, `
			INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			VALUES ($1, $2, $3, 'maven', 'eu.wohlben.qits:shared-lib', $4, 'INTERNAL', 'dependency:x')`,
			uuid.NewString(), r.repo, r.path, r.ver)
	}
	exec(t, env, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, 'qits-a-service', 'pom.xml', 'maven', 'eu.wohlben.qits:other-lib', '1', 'INTERNAL', 'dependency:y')`,
		uuid.NewString())
	exec(t, env, `
		INSERT INTO mt_latest (id, ecosystem, name, latest, checked_at) VALUES ($1, 'maven', 'eu.wohlben.qits:shared-lib', '1.1', now())`,
		uuid.NewString())

	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	status, body := reader.get("/maintenance/api/dependencies?name=" + url.QueryEscape("*:shared-*"))
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	var deps []inventory.DependencyDTO
	if err := json.Unmarshal(body, &deps); err != nil {
		t.Fatal(err)
	}
	if len(deps) != 1 || deps[0].Name != "eu.wohlben.qits:shared-lib" || len(deps[0].Pins) != 2 {
		t.Fatalf("deps: %+v", deps)
	}
	got := map[string]inventory.DependencyPinDTO{}
	for _, p := range deps[0].Pins {
		got[p.Repository] = p
	}
	if a := got["qits-a-service"]; a.Version != "1.0" || a.ManifestPath != "pom.xml" || !a.Pending {
		t.Errorf("a: %+v", a)
	}
	if b := got["qits-b-service"]; b.Version != "1.1" || b.ManifestPath != "service/pom.xml" || b.Pending {
		t.Errorf("b: %+v", b)
	}
}

// TestJavaMaintenanceApi_TwoReadsOfAnUnchangedStoreAnswerTheSamePinsInTheSameOrder:
// the pin source is byte-identical across two reads of an unchanged store.
func TestJavaMaintenanceApi_TwoReadsOfAnUnchangedStoreAnswerTheSamePinsInTheSameOrder(t *testing.T) {
	env := testkit.Start(t)
	for _, repo := range []string{"qits-c-service", "qits-a-service", "qits-b-service"} {
		exec(t, env, `INSERT INTO mt_repository (name, project, status, last_scan_at) VALUES ($1, 'qits', 'OK', $2)`, repo, scannedAt)
		for _, n := range []string{"z-lib", "a-lib", "m-lib"} {
			exec(t, env, `
				INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
				VALUES ($1, $2, 'pom.xml', 'maven', $3, '1', 'INTERNAL', $4)`,
				uuid.NewString(), repo, "eu.wohlben.qits:"+n, "dependency:"+n)
		}
	}
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	status, first := reader.get("/maintenance/api/pins")
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, first)
	}
	var src inventory.PinSourceDTO
	if err := json.Unmarshal(first, &src); err != nil {
		t.Fatal(err)
	}
	if len(src.Pins) != 9 {
		t.Fatalf("pins: %+v", src.Pins)
	}
	// generatedAt is the clock of the read; the pins and the repositories are
	// the store's, and must not move between two reads of it.
	stable := func(raw []byte) string {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return string(m["repositories"]) + string(m["pins"])
	}
	for i := 0; i < 3; i++ {
		if _, again := reader.get("/maintenance/api/pins"); stable(again) != stable(first) {
			t.Fatalf("read %d differs:\n%s\nvs\n%s", i+2, again, first)
		}
	}
}

// TestJavaMaintenanceApi_TheRetiredBranchesBumpsAndScreenshotBaselinesDoorsAnswer404:
// none of the retired doors is served.
func TestJavaMaintenanceApi_TheRetiredBranchesBumpsAndScreenshotBaselinesDoorsAnswer404(t *testing.T) {
	env := testkit.Start(t)
	admin := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:admin")}
	for _, c := range []struct{ method, path string }{
		{"GET", "/maintenance/api/branches"},
		{"GET", "/maintenance/api/repositories/x/branches"},
		{"POST", "/maintenance/api/repositories/x/bumps"},
		{"POST", "/maintenance/api/branches/x/bumps"},
		{"GET", "/maintenance/api/screenshot-baselines"},
		{"GET", "/maintenance/api/screenshot-baselines/qits-x-frontend"},
		{"POST", "/maintenance/api/screenshot-baselines"},
	} {
		if status, body := admin.do(c.method, c.path, ""); status != http.StatusNotFound {
			t.Errorf("%s %s: %d %s, want 404", c.method, c.path, status, body)
		}
	}
}

package server_test

// Scenario parity with the retired Java SbomApiTest, SbomCheckApiTest and
// ArchiveBlockersApiTest (qits-4301), driven over HTTP against server.New.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

var eJSNow = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

func eJSDecode[T any](t *testing.T, status int, raw []byte) T {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, raw)
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return v
}

func eJSGet[T any](t *testing.T, c client, path string) T {
	t.Helper()
	status, raw := c.get(path)
	return eJSDecode[T](t, status, raw)
}

func eJSRepo(t *testing.T, env *testkit.Env, name, catalogID, archetype, status string) {
	t.Helper()
	exec(t, env, `
		INSERT INTO mt_repository (name, project, catalog_id, archetype, main_branch, last_scan_at, status, dependency_bumps)
		VALUES ($1, 'qits', NULLIF($2, ''), $3, 'main', $4, $5, true)`, name, catalogID, archetype, eJSNow, status)
}

// eJSArtifact records one released artifact; occurred orders releases.
func eJSArtifact(t *testing.T, env *testkit.Env, eco, name, ver, repo string, occurred time.Time, status string) string {
	t.Helper()
	id := uuid.NewString()
	exec(t, env, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, project_id, section, occurred_at, sbom_status)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), 'qits', 'artifacts', $6, $7)`, id, eco, name, ver, repo, occurred, status)
	return id
}

func eJSComponent(t *testing.T, env *testkit.Env, artifactID, eco, name, ver string, direct bool) {
	t.Helper()
	exec(t, env, `
		INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct)
		VALUES ($1, $2, $3, $4, $5, $6)`, uuid.NewString(), artifactID, eco, name, ver, direct)
}

func eJSPin(t *testing.T, env *testkit.Env, repo, manifest, eco, name, ver, kind string) {
	t.Helper()
	exec(t, env, `
		INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'dep')`, uuid.NewString(), repo, manifest, eco, name, ver, kind)
}

func eJSRefresh(t *testing.T, env *testkit.Env) {
	t.Helper()
	if err := env.Graph.RefreshEdges(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := env.Graph.RefreshSummary(context.Background()); err != nil {
		t.Fatal(err)
	}
}

const eJSCore = "eu.wohlben.qits:contract-core"

// SbomApiTest: whoShipsACopyOfThisIsAnsweredFromWhatWasReleasedRatherThanFromManifests,
// aDaemonBinaryThatCarriesALibraryIsAmongItsDependents.
func TestJavaSbomApi_DependentsComeFromReleasesIncludingDaemons(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}

	eJSRepo(t, env, "core-lib", "", "LIBRARY", "OK")
	eJSRepo(t, env, "app-service", "", "SERVICE", "OK")
	eJSRepo(t, env, "runner-daemon", "", "DAEMON", "OK")
	eJSRepo(t, env, "pinner-service", "", "SERVICE", "OK")
	eJSArtifact(t, env, "maven", eJSCore, "2026.1217.1", "core-lib", eJSNow, "INGESTED")
	app := eJSArtifact(t, env, "docker", "qits/app-service", "2026.1217.2", "app-service", eJSNow, "INGESTED")
	eJSComponent(t, env, app, "maven", eJSCore, "2026.1217.1", true)
	daemon := eJSArtifact(t, env, "daemon", "runner-daemon", "2026.1217.3", "runner-daemon", eJSNow, "INGESTED")
	eJSComponent(t, env, daemon, "maven", eJSCore, "2026.1210.1", false)
	// A manifest pin with no released copy behind it ships nothing.
	eJSPin(t, env, "pinner-service", "pom.xml", "maven", eJSCore, "2026.1217.1", "INTERNAL")
	eJSRefresh(t, env)

	got := eJSGet[graph.DependentsResponse](t, reader,
		"/maintenance/api/dependencies/dependents?ecosystem=maven&name="+url.QueryEscape(eJSCore))
	shippers := map[string]graph.Dependent{}
	for _, d := range got.Dependents {
		shippers[d.ArtifactEcosystem+" "+d.ArtifactName] = d
	}
	if len(shippers) != 2 {
		t.Fatalf("want the image and the daemon, got %+v", got.Dependents)
	}
	img, ok := shippers["docker qits/app-service"]
	if !ok || !img.Direct || img.EmbeddedVersion == nil || *img.EmbeddedVersion != "2026.1217.1" {
		t.Fatalf("image: %+v", img)
	}
	d, ok := shippers["daemon runner-daemon"]
	if !ok || d.Direct || d.EmbeddedVersion == nil || *d.EmbeddedVersion != "2026.1210.1" ||
		d.Repository == nil || *d.Repository != "runner-daemon" {
		t.Fatalf("daemon: %+v", d)
	}
	for _, dep := range got.Dependents {
		if dep.Repository != nil && *dep.Repository == "pinner-service" {
			t.Fatalf("a manifest pin answered as a shipped copy: %+v", dep)
		}
	}
}

// SbomApiTest: anUnknownEcosystemIsRefusedRatherThanAnsweredWithNothing,
// aVersionListingNamingNoNameOrAnUnknownEcosystemIsRefused.
func TestJavaSbomApi_UnknownEcosystemIsRefused(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	cases := []struct {
		name, path, contains string
	}{
		{"dependents of an unknown ecosystem", "/maintenance/api/dependencies/dependents?ecosystem=cargo&name=x", "unknown ecosystem 'cargo'"},
		{"versions of an unknown type", "/maintenance/api/artifacts/versions?type=cargo&name=x", "unknown ecosystem 'cargo'"},
		{"versions of an unknown ecosystem", "/maintenance/api/artifacts/versions?ecosystem=cargo&name=x", "unknown ecosystem 'cargo'"},
		{"versions naming no name", "/maintenance/api/artifacts/versions?type=maven", "type and name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := reader.get(c.path)
			if status != http.StatusBadRequest || !strings.Contains(message(t, body), c.contains) {
				t.Fatalf("%d %s", status, body)
			}
		})
	}
	// Every known ecosystem, in any case, is still answered.
	for _, eco := range []string{"maven", "NPM", "docker", "go", "gitlink", "daemon"} {
		if status, body := reader.get("/maintenance/api/dependencies/dependents?ecosystem=" + eco + "&name=x"); status != http.StatusOK {
			t.Fatalf("dependents %s: %d %s", eco, status, body)
		}
	}
	for _, typ := range []string{"maven", "npm", "DOCKER", "go", "daemon"} {
		if status, body := reader.get("/maintenance/api/artifacts/versions?type=" + typ + "&name=x"); status != http.StatusOK {
			t.Fatalf("versions %s: %d %s", typ, status, body)
		}
	}
}

// SbomApiTest: aManualIngestIsAcceptedWithTheArtifactRowsIdAndTheRowIsCreated.
func TestJavaSbomApi_ManualIngestCreatesTheRowItAnswersWith(t *testing.T) {
	env := testkit.Start(t)
	writer := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:admin")}
	status, body := writer.post("/maintenance/api/artifacts/ingest",
		`{"ecosystem":"maven","name":"`+eJSCore+`","version":"2026.1217.9"}`)
	if status != http.StatusAccepted {
		t.Fatalf("%d %s", status, body)
	}
	var resp map[string]string
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	env.Work.AwaitIdle()
	var eco, name, ver string
	if err := env.Pool.QueryRow(context.Background(),
		`SELECT ecosystem, name, version FROM mt_artifact WHERE id = $1`, resp["id"]).Scan(&eco, &name, &ver); err != nil {
		t.Fatalf("row %s: %v", resp["id"], err)
	}
	if eco != "maven" || name != eJSCore || ver != "2026.1217.9" {
		t.Fatalf("row = %s %s %s", eco, name, ver)
	}
}

// SbomApiTest: everyVersionOfOneArtifactIsListedNewestFirstWithItsSbomStatus,
// aDaemonBinarysVersionsAreListedUnderItsArtifactType,
// aGoModulesVersionsAreListedByItsModulePathOrItsDeclaredName.
func TestJavaSbomApi_VersionListings(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	eJSRepo(t, env, "core-lib", "", "LIBRARY", "OK")
	eJSArtifact(t, env, "maven", eJSCore, "2026.1215.1", "core-lib", eJSNow.Add(-48*time.Hour), "INGESTED")
	eJSArtifact(t, env, "maven", eJSCore, "2026.1217.1", "core-lib", eJSNow, "PENDING")
	eJSArtifact(t, env, "maven", eJSCore, "2026.1216.1", "core-lib", eJSNow.Add(-24*time.Hour), "FAILED")
	eJSArtifact(t, env, "daemon", "runner-daemon", "2026.1217.4", "", eJSNow, "INGESTED")
	eJSArtifact(t, env, "go", "qits.wohlben.eu/qits-system-golib", "2026.1217.5", "", eJSNow, "MISSING")

	versions := func(path string) []graph.ArtifactVersion {
		t.Helper()
		return eJSGet[[]graph.ArtifactVersion](t, reader, path)
	}

	got := versions("/maintenance/api/artifacts/versions?type=maven&name=" + url.QueryEscape(eJSCore))
	var order []string
	for _, v := range got {
		order = append(order, v.Version+"="+v.SbomStatus)
	}
	if want := "2026.1217.1=PENDING,2026.1216.1=FAILED,2026.1215.1=INGESTED"; strings.Join(order, ",") != want {
		t.Fatalf("order = %v, want %s", order, want)
	}

	if d := versions("/maintenance/api/artifacts/versions?type=daemon&name=runner-daemon"); len(d) != 1 || d[0].Version != "2026.1217.4" {
		t.Fatalf("daemon versions: %+v", d)
	}
	if d := versions("/maintenance/api/artifacts/versions?type=maven&name=runner-daemon"); len(d) != 0 {
		t.Fatalf("daemon listed under another type: %+v", d)
	}

	for _, name := range []string{"qits.wohlben.eu/qits-system-golib", "qits-system-golib"} {
		if g := versions("/maintenance/api/artifacts/versions?type=go&name=" + url.QueryEscape(name)); len(g) != 1 || g[0].Version != "2026.1217.5" || g[0].SbomStatus != "MISSING" {
			t.Fatalf("go module by %q: %+v", name, g)
		}
	}
}

// SbomApiTest: aRepositorysBlastRadiusIsGroupedByTheArtifactItPublishes,
// anArtifactRowStillHoldingTheFramesRowIdIsFoundAndNamedByTheRepositoryItBelongsTo,
// aRepositorySpellingTheCatalogDoesNotKnowIsServedExactlyAsItWasStored,
// aRepositoryThatHasReleasedNothingAnswersWithAnEmptyListRatherThanAFourOhFour.
func TestJavaSbomApi_RepositoryBlastRadius(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	const catalogID = "0c0a1d1e-0000-4000-8000-0000000c0de1"
	eJSRepo(t, env, "core-lib", catalogID, "LIBRARY", "OK")
	eJSRepo(t, env, "app-service", "", "SERVICE", "OK")
	eJSRepo(t, env, "quiet-service", "", "SERVICE", "OK")
	// One artifact row names the repository, the other still holds the frame's catalog id.
	eJSArtifact(t, env, "maven", eJSCore, "2026.1217.1", "core-lib", eJSNow, "INGESTED")
	eJSArtifact(t, env, "npm", "@qits/contract-core", "2026.1217.1", catalogID, eJSNow, "INGESTED")
	eJSArtifact(t, env, "maven", "eu.wohlben.qits:stray", "2026.1217.1", "Not-A-Catalog-Name", eJSNow, "INGESTED")
	app := eJSArtifact(t, env, "docker", "qits/app-service", "2026.1217.2", "app-service", eJSNow, "INGESTED")
	eJSComponent(t, env, app, "maven", eJSCore, "2026.1217.1", true)
	eJSComponent(t, env, app, "npm", "@qits/contract-core", "2026.1217.1", false)
	eJSRefresh(t, env)

	radius := eJSGet[graph.RepositoryDependentsResponse](t, reader, "/maintenance/api/repositories/core-lib/dependents")
	if len(radius.Artifacts) != 2 {
		t.Fatalf("want both published artifacts, got %+v", radius)
	}
	byArtifact := map[string]graph.RepositoryArtifactDependents{}
	for _, a := range radius.Artifacts {
		byArtifact[a.Ecosystem+" "+a.Name] = a
	}
	for _, key := range []string{"maven " + eJSCore, "npm @qits/contract-core"} {
		a, ok := byArtifact[key]
		if !ok || len(a.Dependents) != 1 || a.Dependents[0].ArtifactName != "qits/app-service" {
			t.Fatalf("%s: %+v", key, a)
		}
	}

	arts := eJSGet[[]graph.Artifact](t, reader, "/maintenance/api/artifacts")
	repoOf := map[string]string{}
	for _, a := range arts {
		if a.Repository != nil {
			repoOf[a.Name] = *a.Repository
		}
	}
	if repoOf["@qits/contract-core"] != "core-lib" {
		t.Fatalf("catalog-id row not named by its repository: %+v", repoOf)
	}
	if repoOf["eu.wohlben.qits:stray"] != "Not-A-Catalog-Name" {
		t.Fatalf("unknown spelling not served as stored: %+v", repoOf)
	}

	status, body := reader.get("/maintenance/api/repositories/quiet-service/dependents")
	quiet := eJSDecode[graph.RepositoryDependentsResponse](t, status, body)
	if quiet.Artifacts == nil || len(quiet.Artifacts) != 0 || !strings.Contains(string(body), `"artifacts":[]`) {
		t.Fatalf("released nothing: %s", body)
	}
}

// SbomApiTest: theDetailServesTheReleasesTransitivesBesideTheManifestsPins,
// aRepositoryWithNoIngestedReleaseHasNoTransitivesAndStillHasItsPins,
// theKindFilterComposesWithTheGlob.
func TestJavaSbomApi_DetailTransitivesAndDependencyFilters(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	eJSRepo(t, env, "app-service", "", "SERVICE", "OK")
	eJSRepo(t, env, "fresh-service", "", "SERVICE", "OK")
	eJSPin(t, env, "app-service", "pom.xml", "maven", eJSCore, "2026.1217.1", "INTERNAL")
	eJSPin(t, env, "app-service", "pom.xml", "maven", "eu.wohlben.qits:contract-extra", "2026.1217.1", "INTERNAL")
	eJSPin(t, env, "app-service", "Dockerfile", "docker", "eclipse-temurin", "21-jre", "EXTERNAL")
	eJSPin(t, env, "fresh-service", "pom.xml", "maven", "eu.wohlben.qits:contract-other", "2026.1217.1", "INTERNAL")
	app := eJSArtifact(t, env, "docker", "qits/app-service", "2026.1217.2", "app-service", eJSNow, "INGESTED")
	eJSComponent(t, env, app, "maven", eJSCore, "2026.1217.1", true)
	eJSComponent(t, env, app, "maven", "org.example:transitive", "1.0.0", false)
	eJSRefresh(t, env)

	detail := eJSGet[inventory.RepositoryDetailDTO](t, reader, "/maintenance/api/repositories/app-service")
	if len(detail.Pins) != 3 {
		t.Fatalf("pins: %+v", detail.Pins)
	}
	if len(detail.Transitives) != 1 || detail.Transitives[0].Name == nil || *detail.Transitives[0].Name != "org.example:transitive" {
		t.Fatalf("transitives: %+v", detail.Transitives)
	}

	status, body := reader.get("/maintenance/api/repositories/fresh-service")
	fresh := eJSDecode[inventory.RepositoryDetailDTO](t, status, body)
	if len(fresh.Pins) != 1 || len(fresh.Transitives) != 0 || !strings.Contains(string(body), `"transitives":[]`) {
		t.Fatalf("fresh: %s", body)
	}

	names := func(path string) []string {
		t.Helper()
		deps := eJSGet[[]inventory.DependencyDTO](t, reader, path)
		var out []string
		for _, d := range deps {
			out = append(out, d.Name)
		}
		return out
	}
	if got := names("/maintenance/api/dependencies?kind=EXTERNAL"); strings.Join(got, ",") != "eclipse-temurin" {
		t.Fatalf("external half: %v", got)
	}
	if got := names("/maintenance/api/dependencies?kind=INTERNAL"); len(got) != 3 {
		t.Fatalf("internal half: %v", got)
	}
	if got := names("/maintenance/api/dependencies?kind=INTERNAL&name=" + url.QueryEscape("*contract-*r")); strings.Join(got, ",") != "eu.wohlben.qits:contract-other" {
		t.Fatalf("kind and glob: %v", got)
	}
	if got := names("/maintenance/api/dependencies?kind=EXTERNAL&name=" + url.QueryEscape("eu.wohlben.*")); len(got) != 0 {
		t.Fatalf("external half matching an internal glob: %v", got)
	}
}

// SbomCheckApiTest: anAdminAgentStartsARunAndPlainAgentStillCannot.
func TestJavaSbomCheckApi_AdminAgentStartsARunAndAgentCannot(t *testing.T) {
	env := testkit.Start(t)
	agent := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	adminAgent := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:admin-agent")}
	if status, body := agent.post("/maintenance/api/sbom-check/runs", ""); status != http.StatusForbidden {
		t.Fatalf("agent: %d %s", status, body)
	}
	if status, body := adminAgent.post("/maintenance/api/sbom-check/runs", ""); status != http.StatusAccepted {
		t.Fatalf("admin agent: %d %s", status, body)
	}
	if status, body := agent.get("/maintenance/api/sbom-check"); status != http.StatusOK || !strings.Contains(string(body), "ranAt") {
		t.Fatalf("agent reads the stored report: %d %s", status, body)
	}
}

// ArchiveBlockersApiTest: liveServiceGitlinkPinningAFrontendBlocksArchivingWhileWrapperDoesNot,
// unblockedAndUnknownRepositoriesReturnBlockedFalse, enforcesAllowedRoles.
func TestJavaArchiveBlockersApi(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	eJSRepo(t, env, "contract-frontend", "", "FRONTEND", "OK")
	eJSRepo(t, env, "contract-service", "", "SERVICE", "OK")
	eJSRepo(t, env, "qits-qits", "", "PROJECT", "OK")
	eJSRepo(t, env, "lonely-service", "", "SERVICE", "OK")
	eJSPin(t, env, "contract-service", ".gitmodules", "gitlink", "contract-frontend", "abc123", "INTERNAL")
	eJSPin(t, env, "qits-qits", ".gitmodules", "gitlink", "contract-frontend", "abc123", "INTERNAL")
	eJSPin(t, env, "qits-qits", ".gitmodules", "gitlink", "lonely-service", "def456", "INTERNAL")

	blockers := func(name string) graph.ArchiveBlockersResponse {
		t.Helper()
		return eJSGet[graph.ArchiveBlockersResponse](t, reader, "/maintenance/api/repositories/"+name+"/archive-blockers")
	}

	t.Run("a live service's gitlink blocks, the wrapper's does not", func(t *testing.T) {
		got := blockers("contract-frontend")
		if !got.Blocked || len(got.Blockers) != 1 {
			t.Fatalf("%+v", got)
		}
		b := got.Blockers[0]
		if b.Repository != "contract-service" || b.Pacts || len(b.Pins) != 1 || b.Pins[0] != "contract-frontend" {
			t.Fatalf("blocker: %+v", b)
		}
	})

	t.Run("unblocked and unknown repositories are blocked false", func(t *testing.T) {
		for _, name := range []string{"lonely-service", "contract-unknown-service"} {
			status, body := reader.get("/maintenance/api/repositories/" + name + "/archive-blockers")
			got := eJSDecode[graph.ArchiveBlockersResponse](t, status, body)
			if got.Blocked || len(got.Blockers) != 0 || !strings.Contains(string(body), `"blockers":[]`) {
				t.Fatalf("%s: %s", name, body)
			}
		}
	})

	t.Run("enforces allowed roles", func(t *testing.T) {
		path := "/maintenance/api/repositories/contract-frontend/archive-blockers"
		for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:desk", "qits:system", "qits:agent"} {
			c := client{t: t, url: env.URL, tok: env.Idp.Mint(t, role)}
			if status, body := c.get(path); status != http.StatusOK {
				t.Fatalf("%s: %d %s", role, status, body)
			}
		}
		for _, role := range []string{"qits:ci-run", "qits:nobody"} {
			c := client{t: t, url: env.URL, tok: env.Idp.Mint(t, role)}
			if status, body := c.get(path); status != http.StatusForbidden {
				t.Fatalf("%s: %d %s", role, status, body)
			}
		}
		if status, body := (client{t: t, url: env.URL}).get(path); status != http.StatusUnauthorized {
			t.Fatalf("anonymous: %d %s", status, body)
		}
	})
}

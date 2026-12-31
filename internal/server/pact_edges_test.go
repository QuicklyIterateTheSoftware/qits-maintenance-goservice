package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestListPactEdgesAPI(t *testing.T) {
	const (
		qitsID  = "00000000-0000-4000-8000-000000000201"
		nodesID = "00000000-0000-4000-8000-000000000202"
		otherID = "00000000-0000-4000-8000-000000000203"
	)
	env := testkit.Start(t)
	exec(t, env, `INSERT INTO mt_project (id, slug) VALUES ($1, 'qits'), ($2, 'nodes'), ($3, 'other')`, qitsID, nodesID, otherID)
	env.Peers.Answer("/projects/api/projects", `{"entries":[`+
		`{"project":{"slug":"qits","name":"Qits Platform"}},`+
		`{"project":{"slug":"nodes","name":"Nodes"}},`+
		`{"project":{"slug":"other","name":"Other"}},`+
		`{"project":{"slug":"empty","name":"Empty"}},`+
		`{"project":{"slug":"dup-a","name":"Twin"}},`+
		`{"project":{"slug":"dup-b","name":"Twin"}}]}`)

	addRepo := func(name string, project any, status string) {
		exec(t, env, `INSERT INTO mt_repository (name, project, archetype, status, dependency_bumps)
			VALUES ($1, $2, 'SERVICE', $3, true)`, name, project, status)
	}
	addRepo("qits-landing-app", qitsID, "OK")
	addRepo("qits-idp-goservice", qitsID, "OK")
	addRepo("qits-projects-goservice", qitsID, "OK")
	addRepo("qits-deployments-goservice", qitsID, "OK")
	addRepo("qits-retired-service", qitsID, "ARCHIVED")
	addRepo("nodes-control-goservice", nodesID, "OK")
	addRepo("other-app", otherID, "OK")
	addRepo("other-svc", otherID, "OK")
	addRepo("orphan-repo", nil, "OK")

	// Seed non-Pact dependencies (pins, dependency edges, SBOM) that must never appear.
	exec(t, env, `INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, 'qits-landing-app', 'package.json', 'npm', '@qits/ui', '1.0.0', 'INTERNAL', 'dep')`, uuid.NewString())
	exec(t, env, `INSERT INTO mt_dependency_edge (upstream_repository, downstream_repository, source)
		VALUES ('other-svc', 'qits-landing-app', 'sbom')`)
	artID := uuid.NewString()
	exec(t, env, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'docker', 'qits/qits-landing', '1.0.0', 'qits-landing-app', $2, 'INGESTED')`, artID, scannedAt)
	exec(t, env, `INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct)
		VALUES ($1, $2, 'npm', '@qits/ui', '1.0.0', true)`, uuid.NewString(), artID)

	// Provider claims including former-providers.
	for _, c := range [][2]string{
		{"qits-idp-goservice", "qits-idp-service"},
		{"qits-idp-goservice", "qits-idp-goservice"},
		{"qits-projects-goservice", "qits-projects-goservice"},
		{"qits-projects-goservice", "qits-projects-service"},
		{"qits-deployments-goservice", "qits-deployments-goservice"},
		{"qits-deployments-goservice", "qits-deployments-service"},
		{"nodes-control-goservice", "nodes-control-goservice"},
	} {
		exec(t, env, `INSERT INTO mt_provider_claim (id, repository, provider_name) VALUES ($1, $2, $3)`,
			uuid.NewString(), c[0], c[1])
	}

	// Pact edges: aliased, cross-project, bidirectional, self-edge, retired, other project, null project.
	for _, e := range [][2]string{
		{"qits-landing-app", "qits-idp-service"},
		{"qits-landing-app", "nodes-control-goservice"},
		{"qits-landing-app", "qits-retired-service"},
		{"qits-retired-service", "qits-idp-service"},
		{"qits-projects-goservice", "qits-deployments-service"},
		{"qits-deployments-goservice", "qits-projects-service"},
		{"qits-projects-goservice", "qits-projects-goservice"},
		{"qits-projects-goservice", "qits-projects-service"},
		{"other-app", "other-svc"},
		{"orphan-repo", "other-svc"},
	} {
		exec(t, env, `INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES ($1, $2, $3)`,
			uuid.NewString(), e[0], e[1])
	}

	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}

	decode := func(path string) apigen.PactEdgesDto {
		t.Helper()
		status, body := reader.get(path)
		if status != http.StatusOK {
			t.Fatalf("GET %s: status %d: %s", path, status, body)
		}
		var dto apigen.PactEdgesDto
		if err := json.Unmarshal(body, &dto); err != nil {
			t.Fatalf("GET %s: decode %s: %v", path, body, err)
		}
		return dto
	}

	// 1. Unfiltered (omitted and blank ?project=): project is null, all 6 resolved edges returned.
	for _, path := range []string{"/maintenance/api/pact-edges", "/maintenance/api/pact-edges?project="} {
		dto := decode(path)
		if dto.Project != nil {
			t.Fatalf("%s: project = %q, want nil", path, *dto.Project)
		}
		if len(dto.Edges) != 6 {
			t.Fatalf("%s: got %d edges, want 6: %+v", path, len(dto.Edges), dto.Edges)
		}
		if dto.Edges[0].ConsumerRepository != "orphan-repo" || dto.Edges[0].ConsumerProject != nil {
			t.Errorf("%s: edge[0] = %+v, want orphan-repo with nil consumerProject", path, dto.Edges[0])
		}
	}

	// 2. Filtered by slug, by project name, and by legacy UUID -> all resolve project to slug "qits".
	for _, path := range []string{
		"/maintenance/api/pact-edges?project=qits",
		"/maintenance/api/pact-edges?project=Qits+Platform",
		"/maintenance/api/pact-edges?project=" + qitsID,
	} {
		dto := decode(path)
		if dto.Project == nil || *dto.Project != "qits" {
			t.Fatalf("%s: project = %v, want qits", path, dto.Project)
		}
		if len(dto.Edges) != 4 {
			t.Fatalf("%s: got %d edges, want 4: %+v", path, len(dto.Edges), dto.Edges)
		}
		// Sorted by consumerRepository ASC, providerRepository ASC:
		// 0: qits-deployments-goservice -> qits-projects-goservice (bidirectional + former-provider)
		// 1: qits-landing-app -> nodes-control-goservice (cross-project)
		// 2: qits-landing-app -> qits-idp-goservice (alias)
		// 3: qits-projects-goservice -> qits-deployments-goservice (bidirectional + former-provider)
		if dto.Edges[0].ConsumerRepository != "qits-deployments-goservice" ||
			dto.Edges[0].ProviderRepository != "qits-projects-goservice" ||
			dto.Edges[0].ProviderName != "qits-projects-service" {
			t.Errorf("%s: edge[0] = %+v", path, dto.Edges[0])
		}
		if dto.Edges[1].ConsumerRepository != "qits-landing-app" ||
			dto.Edges[1].ProviderRepository != "nodes-control-goservice" ||
			dto.Edges[1].ProviderProject == nil || *dto.Edges[1].ProviderProject != "nodes" {
			t.Errorf("%s: edge[1] = %+v", path, dto.Edges[1])
		}
		if dto.Edges[2].ConsumerRepository != "qits-landing-app" ||
			dto.Edges[2].ProviderRepository != "qits-idp-goservice" ||
			dto.Edges[2].ProviderName != "qits-idp-service" {
			t.Errorf("%s: edge[2] = %+v", path, dto.Edges[2])
		}
		if dto.Edges[3].ConsumerRepository != "qits-projects-goservice" ||
			dto.Edges[3].ProviderRepository != "qits-deployments-goservice" ||
			dto.Edges[3].ProviderName != "qits-deployments-service" {
			t.Errorf("%s: edge[3] = %+v", path, dto.Edges[3])
		}
	}

	// 3. Cross-project edge also visible from the provider project's side.
	nodesDto := decode("/maintenance/api/pact-edges?project=nodes")
	if nodesDto.Project == nil || *nodesDto.Project != "nodes" || len(nodesDto.Edges) != 1 ||
		nodesDto.Edges[0].ConsumerRepository != "qits-landing-app" {
		t.Fatalf("nodes filter = %+v", nodesDto)
	}

	// 4. Empty project returns [] (never null).
	status, body := reader.get("/maintenance/api/pact-edges?project=empty")
	if status != http.StatusOK || strings.TrimSpace(string(body)) != `{"project":"empty","edges":[]}` {
		t.Fatalf("empty project: %d %s", status, body)
	}

	// 5. Refusals: unknown project 404, invalid name 404, unknown UUID 404, ambiguous name 409.
	for _, tc := range []struct {
		path   string
		status int
		has    string
	}{
		{"/maintenance/api/pact-edges?project=nobody", http.StatusNotFound, "no project nobody"},
		{"/maintenance/api/pact-edges?project=a%2Fb", http.StatusNotFound, "no such project"},
		{"/maintenance/api/pact-edges?project=" + uuid.NewString(), http.StatusNotFound, "give its slug"},
		{"/maintenance/api/pact-edges?project=Twin", http.StatusConflict, "dup-a, dup-b"},
	} {
		st, b := reader.get(tc.path)
		if st != tc.status || !strings.Contains(string(b), tc.has) {
			t.Errorf("%s: got %d %s, want %d containing %q", tc.path, st, b, tc.status, tc.has)
		}
	}

	// 6. Roles: ReadRoles allowed (200), unauthenticated (401), other roles forbidden (403).
	if st, _ := (client{t: t, url: env.URL}).get("/maintenance/api/pact-edges"); st != http.StatusUnauthorized {
		t.Errorf("unauthenticated: got %d, want 401", st)
	}
	for _, role := range server.ReadRoles {
		c := client{t: t, url: env.URL, tok: env.Idp.Mint(t, role)}
		if st, b := c.get("/maintenance/api/pact-edges?project=qits"); st != http.StatusOK {
			t.Errorf("role %s: got %d %s, want 200", role, st, b)
		}
	}
	for _, role := range []string{"qits:viewer", "qits:reader", "qits:ci-run"} {
		c := client{t: t, url: env.URL, tok: env.Idp.Mint(t, role)}
		if st, b := c.get("/maintenance/api/pact-edges?project=qits"); st != http.StatusForbidden {
			t.Errorf("role %s: got %d %s, want 403", role, st, b)
		}
	}

	// 7. Upstream qits-projects failures -> 503.
	env.Peers.Answer("/projects/api/projects", `{}`)
	if st, b := reader.get("/maintenance/api/pact-edges?project=qits"); st != http.StatusServiceUnavailable || !strings.Contains(string(b), "try again shortly") {
		t.Errorf("qits-projects broken: %d %s", st, b)
	}
	srv := httptest.NewServer(server.New(brokenDeps(t)))
	defer srv.Close()
	if st, b := (client{t: t, url: srv.URL}).get("/maintenance/api/pact-edges?project=qits"); st != http.StatusServiceUnavailable || !strings.Contains(string(b), "not configured") {
		t.Errorf("without qits-projects: %d %s", st, b)
	}
}

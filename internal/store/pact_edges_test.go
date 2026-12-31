package store_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestListPactEdges(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	q := store.New(pool)

	const (
		qitsUUID  = "00000000-0000-4000-8000-000000000101"
		nodesUUID = "00000000-0000-4000-8000-000000000102"
		otherUUID = "00000000-0000-4000-8000-000000000103"
	)

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec failed: %v\nSQL: %s", err, sql)
		}
	}

	exec(`INSERT INTO mt_project (id, slug) VALUES ($1, 'qits'), ($2, 'nodes'), ($3, 'other')`, qitsUUID, nodesUUID, otherUUID)

	addRepo := func(name string, project *string, status string) {
		exec(`INSERT INTO mt_repository (name, project, archetype, status, dependency_bumps) VALUES ($1, $2, 'SERVICE', $3, true)`,
			name, project, status)
	}
	str := func(s string) *string { return &s }

	// Live repositories across projects (including legacy UUID, slug-only, unmapped fallback, and NULL project).
	addRepo("qits-landing-app", str(qitsUUID), "OK")
	addRepo("qits-idp-goservice", str(qitsUUID), "OK")
	addRepo("qits-deployments-goservice", str("qits"), "OK")
	addRepo("qits-projects-goservice", str(qitsUUID), "OK")
	addRepo("qits-direct-provider", str(qitsUUID), "OK")
	addRepo("nodes-control-goservice", str(nodesUUID), "OK")
	addRepo("other-consumer", str(otherUUID), "OK")
	addRepo("other-provider", str(otherUUID), "OK")
	addRepo("unmapped-project-repo", str("raw-proj"), "OK")
	addRepo("no-project-repo", nil, "OK")

	// Retired repositories of every retired status.
	addRepo("retired-absent", str(qitsUUID), "ABSENT")
	addRepo("retired-undeclared", str(qitsUUID), "UNDECLARED")
	addRepo("retired-archived", str(qitsUUID), "ARCHIVED")
	addRepo("qits-idp-service", str(qitsUUID), "ARCHIVED") // retired legacy name claimed by qits-idp-goservice

	// Non-Pact data (pins, dependency edges, SBOM artifacts & components): must NEVER appear.
	exec(`INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, 'qits-landing-app', 'package.json', 'npm', '@qits/ui', '1.0.0', 'INTERNAL', 'dep')`, uid())
	exec(`INSERT INTO mt_dependency_edge (upstream_repository, downstream_repository, source)
		VALUES ('qits-direct-provider', 'qits-landing-app', 'pin'), ('qits-direct-provider', 'qits-projects-goservice', 'sbom')`)
	artID := uid()
	exec(`INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'docker', 'qits/qits-landing', '1.0.0', 'qits-landing-app', $2, 'INGESTED')`, artID, t0)
	exec(`INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct)
		VALUES ($1, $2, 'npm', '@qits/ui', '1.0.0', true)`, uid(), artID)

	// Provider claims (current + former-providers + retired claimant).
	addClaim := func(repo, name string) {
		exec(`INSERT INTO mt_provider_claim (id, repository, provider_name) VALUES ($1, $2, $3)`, uid(), repo, name)
	}
	addClaim("qits-idp-goservice", "qits-idp-service")
	addClaim("qits-idp-goservice", "qits-idp-goservice")
	addClaim("qits-deployments-goservice", "qits-deployments-goservice")
	addClaim("qits-deployments-goservice", "qits-deployments-service") // former-provider
	addClaim("qits-projects-goservice", "qits-projects-goservice")
	addClaim("qits-projects-goservice", "qits-projects-service") // former-provider
	addClaim("nodes-control-goservice", "nodes-control-goservice")
	addClaim("retired-archived", "retired-only-provider") // retired claimant: must be ignored

	// Pact edges.
	addEdge := func(consumer, provider string) {
		exec(`INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES ($1, $2, $3)`, uid(), consumer, provider)
	}
	// Aliased provider (retired legacy repo claimed by live goservice).
	addEdge("qits-landing-app", "qits-idp-service")
	// Cross-project edge (qits -> nodes).
	addEdge("qits-landing-app", "nodes-control-goservice")
	// Direct live repository fallback (no mt_provider_claim row for qits-direct-provider).
	addEdge("qits-landing-app", "qits-direct-provider")
	// Duplicate via both current and former-provider names -> deduplicated with MIN(provider_name).
	addEdge("qits-projects-goservice", "qits-deployments-service")
	addEdge("qits-projects-goservice", "qits-deployments-goservice")
	// Bidirectional pair with qits-projects-goservice.
	addEdge("qits-deployments-goservice", "qits-projects-service")
	// Self-edges (direct and via former-provider alias) -> must be excluded.
	addEdge("qits-projects-goservice", "qits-projects-goservice")
	addEdge("qits-projects-goservice", "qits-projects-service")
	// Retired consumers -> must be excluded.
	addEdge("retired-absent", "qits-idp-service")
	addEdge("retired-undeclared", "qits-idp-service")
	addEdge("retired-archived", "qits-idp-service")
	// Retired providers without a live claimant -> must be excluded.
	addEdge("qits-landing-app", "retired-absent")
	addEdge("qits-landing-app", "retired-undeclared")
	addEdge("qits-landing-app", "retired-archived")
	addEdge("qits-landing-app", "retired-only-provider")
	addEdge("qits-landing-app", "nonexistent-provider")
	// Unrelated project edge.
	addEdge("other-consumer", "other-provider")
	// Fallback raw project & NULL project edge.
	addEdge("unmapped-project-repo", "no-project-repo")

	wantAll := []store.ListPactEdgesRow{
		{ConsumerRepository: "other-consumer", ConsumerProject: "other", ProviderRepository: "other-provider", ProviderProject: "other", ProviderName: "other-provider"},
		{ConsumerRepository: "qits-deployments-goservice", ConsumerProject: "qits", ProviderRepository: "qits-projects-goservice", ProviderProject: "qits", ProviderName: "qits-projects-service"},
		{ConsumerRepository: "qits-landing-app", ConsumerProject: "qits", ProviderRepository: "nodes-control-goservice", ProviderProject: "nodes", ProviderName: "nodes-control-goservice"},
		{ConsumerRepository: "qits-landing-app", ConsumerProject: "qits", ProviderRepository: "qits-direct-provider", ProviderProject: "qits", ProviderName: "qits-direct-provider"},
		{ConsumerRepository: "qits-landing-app", ConsumerProject: "qits", ProviderRepository: "qits-idp-goservice", ProviderProject: "qits", ProviderName: "qits-idp-service"},
		{ConsumerRepository: "qits-projects-goservice", ConsumerProject: "qits", ProviderRepository: "qits-deployments-goservice", ProviderProject: "qits", ProviderName: "qits-deployments-goservice"},
		{ConsumerRepository: "unmapped-project-repo", ConsumerProject: "raw-proj", ProviderRepository: "no-project-repo", ProviderProject: "", ProviderName: "no-project-repo"},
	}

	gotAll, err := q.ListPactEdges(ctx, "")
	ok(t, err)
	assertPactEdgeRows(t, "all", gotAll, wantAll)

	// Filter by qits UUID key: returns intra-qits (including slug-stored qits-deployments-goservice) + cross-project (qits -> nodes).
	wantQits := []store.ListPactEdgesRow{
		wantAll[1],
		wantAll[2],
		wantAll[3],
		wantAll[4],
		wantAll[5],
	}
	gotQitsUUID, err := q.ListPactEdges(ctx, qitsUUID)
	ok(t, err)
	assertPactEdgeRows(t, "qits by UUID", gotQitsUUID, wantQits)

	// Filter by qits slug directly: matches both UUID-stored and slug-stored qits repos.
	gotQitsSlug, err := q.ListPactEdges(ctx, "qits")
	ok(t, err)
	assertPactEdgeRows(t, "qits by slug", gotQitsSlug, wantQits)

	// Filter by nodes (provider side of cross-project edge).
	gotNodes, err := q.ListPactEdges(ctx, nodesUUID)
	ok(t, err)
	assertPactEdgeRows(t, "nodes", gotNodes, []store.ListPactEdgesRow{wantAll[2]})

	// Unknown project returns empty.
	gotNone, err := q.ListPactEdges(ctx, "no-such-project")
	ok(t, err)
	if len(gotNone) != 0 {
		t.Fatalf("unknown project: want 0 rows, got %+v", gotNone)
	}
}

func assertPactEdgeRows(t *testing.T, label string, got, want []store.ListPactEdgesRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d rows, want %d\ngot:  %+v\nwant: %+v", label, len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s[%d]:\n got  %+v\n want %+v", label, i, got[i], want[i])
		}
	}
}

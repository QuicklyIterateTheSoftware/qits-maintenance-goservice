package inventory_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func formatPins(pins []inventory.ArtifactPinDTO) []string {
	out := make([]string, 0, len(pins))
	for _, p := range pins {
		via := "<nil>"
		if p.Via != nil {
			via = *p.Via
		}
		out = append(out, p.Ecosystem+" "+p.Name+" "+p.Version+" "+p.Repository+" "+p.ManifestPath+" | "+via)
	}
	return out
}

func TestPinsKeepDeployedAndRollbackDaemonsOnly(t *testing.T) {
	pool := testkit.OpenDB(t)
	exec(t, pool, `INSERT INTO mt_repository (name, project, status, head_sha, last_scan_at)
		VALUES ('nodes-control-goservice', 'qits', 'OK', '1111111aaaaaaaa', $1)`, estateNow)

	versions := []string{"2026.1225.1", "2026.1228.1", "2026.1229.1", "2026.1230.1"}
	for _, ver := range versions {
		exec(t, pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
			VALUES ($1, 'nodes-control-goservice', $2, 'aaa', $3, TRUE)`, id(), ver, estateNow)
		exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, 'docker', 'qits/nodes-control', $2, 'nodes-control-goservice', $3, 'INGESTED')`, id(), ver, estateNow)
		for _, daemon := range []string{"nodes-agent-linux-amd64", "nodes-agent-linux-arm64", "nodes-join"} {
			exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
				VALUES ($1, 'daemon', $2, $3, 'nodes-control-goservice', $4, 'INGESTED')`, id(), daemon, ver, estateNow)
		}
	}

	svc := newService(pool, "")
	svc.Deployed = fakeDeployed{byApp: map[string][]string{
		"nodes-control": {"2026.1229.1", "2026.1228.1"},
	}}
	svc.DeployedPacts = nil

	src, err := svc.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := formatPins(src.Pins)
	want := []string{
		"daemon nodes-agent-linux-amd64 2026.1228.1 nodes-control-goservice refs/tags/2026.1228.1 | deployed application nodes-control",
		"daemon nodes-agent-linux-amd64 2026.1229.1 nodes-control-goservice refs/tags/2026.1229.1 | deployed application nodes-control",
		"daemon nodes-agent-linux-arm64 2026.1228.1 nodes-control-goservice refs/tags/2026.1228.1 | deployed application nodes-control",
		"daemon nodes-agent-linux-arm64 2026.1229.1 nodes-control-goservice refs/tags/2026.1229.1 | deployed application nodes-control",
		"daemon nodes-join 2026.1228.1 nodes-control-goservice refs/tags/2026.1228.1 | deployed application nodes-control",
		"daemon nodes-join 2026.1229.1 nodes-control-goservice refs/tags/2026.1229.1 | deployed application nodes-control",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("pins:\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPinsKeepDeployedDaemonsAcrossRepositoryRenameAndDedupe(t *testing.T) {
	pool := testkit.OpenDB(t)
	exec(t, pool, `INSERT INTO mt_repository (name, project, status, catalog_id, head_sha, last_scan_at) VALUES
		('nodes-control-service', 'qits', 'ARCHIVED', 'cat-nodes-control', '0000000aaaaaaaa', $1),
		('nodes-control-goservice', 'qits', 'OK', 'cat-nodes-control', '1111111aaaaaaaa', $1)`, estateNow)
	exec(t, pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES
		($1, 'nodes-control-goservice', '2026.1228.1', 'aaa', $3, TRUE),
		($2, 'nodes-control-goservice', '2026.1229.1', 'bbb', $3, TRUE)`, id(), id(), estateNow)

	// Older docker and daemon rows use the retired name or catalog_id; newer rows use the renamed repo.
	for _, a := range []struct{ eco, name, ver, repo string }{
		{"docker", "qits/nodes-control", "2026.1228.1", "nodes-control-service"},
		{"docker", "qits/nodes-control", "2026.1229.1", "nodes-control-goservice"},
		{"daemon", "nodes-agent-linux-amd64", "2026.1228.1", "nodes-control-service"},
		{"daemon", "nodes-join", "2026.1228.1", "cat-nodes-control"},
		{"daemon", "nodes-agent-linux-amd64", "2026.1229.1", "nodes-control-goservice"},
		{"daemon", "nodes-agent-linux-amd64", "2026.1225.1", "nodes-control-service"},
	} {
		exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, $2, $3, $4, $5, $6, 'INGESTED')`, id(), a.eco, a.name, a.ver, a.repo, estateNow)
	}

	svc := newService(pool, "")
	svc.Deployed = fakeDeployed{byApp: map[string][]string{
		"nodes-control": {"2026.1229.1", "2026.1228.1", "2026.1229.1"},
	}}
	svc.DeployedPacts = nil

	src, err := svc.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := formatPins(src.Pins)
	want := []string{
		"daemon nodes-agent-linux-amd64 2026.1228.1 nodes-control-goservice refs/tags/2026.1228.1 | deployed application nodes-control",
		"daemon nodes-agent-linux-amd64 2026.1229.1 nodes-control-goservice refs/tags/2026.1229.1 | deployed application nodes-control",
		"daemon nodes-join 2026.1228.1 nodes-control-goservice refs/tags/2026.1228.1 | deployed application nodes-control",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("pins:\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPinsKeepDeployedDaemonsOfRetiredRepoWhileStillDeployed(t *testing.T) {
	pool := testkit.OpenDB(t)
	exec(t, pool, `INSERT INTO mt_repository (name, project, status, head_sha, last_scan_at)
		VALUES ('legacy-svc', 'qits', 'ARCHIVED', '1111111aaaaaaaa', $1)`, estateNow)
	exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status) VALUES
		($1, 'docker', 'qits/legacy-app', '2026.1201.1', 'legacy-svc', $3, 'INGESTED'),
		($2, 'daemon', 'legacy-agent', '2026.1201.1', 'legacy-svc', $3, 'INGESTED')`, id(), id(), estateNow)

	svc := newService(pool, "")
	svc.Deployed = fakeDeployed{byApp: map[string][]string{
		"legacy-app": {"2026.1201.1"},
	}}
	svc.DeployedPacts = nil

	src, err := svc.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := formatPins(src.Pins)
	want := []string{
		"daemon legacy-agent 2026.1201.1 legacy-svc refs/tags/2026.1201.1 | deployed application legacy-app",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("pins:\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPinsDeployedAppWithoutDaemonsEmitsNoExtraPins(t *testing.T) {
	pool := testkit.OpenDB(t)
	exec(t, pool, `INSERT INTO mt_repository (name, project, status, head_sha, last_scan_at)
		VALUES ('web-svc', 'qits', 'OK', '1111111aaaaaaaa', $1)`, estateNow)
	exec(t, pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
		VALUES ($1, 'web-svc', '2026.1229.1', 'aaa', $2, TRUE)`, id(), estateNow)
	exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'docker', 'qits/web-app', '2026.1229.1', 'web-svc', $2, 'INGESTED')`, id(), estateNow)

	svc := newService(pool, "")
	svc.Deployed = fakeDeployed{byApp: map[string][]string{
		"web-app": {"2026.1229.1"},
	}}
	svc.DeployedPacts = nil

	src, err := svc.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(src.Pins) != 0 {
		t.Fatalf("want no pins, got %+v", src.Pins)
	}
}

func TestPinsDeployedDaemonsStoreErrorsFailClosed(t *testing.T) {
	pool := testkit.OpenDB(t)
	exec(t, pool, `INSERT INTO mt_repository (name, project, status, head_sha, last_scan_at)
		VALUES ('nodes-control-goservice', 'qits', 'OK', '1111111aaaaaaaa', $1)`, estateNow)
	exec(t, pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
		VALUES ($1, 'nodes-control-goservice', '2026.1229.1', 'aaa', $2, TRUE)`, id(), estateNow)
	exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status) VALUES
		($1, 'docker', 'qits/nodes-control', '2026.1229.1', 'nodes-control-goservice', $3, 'INGESTED'),
		($2, 'daemon', 'nodes-join', '2026.1229.1', 'nodes-control-goservice', $3, 'INGESTED')`, id(), id(), estateNow)

	for _, query := range []string{"ListRepositorySpellings", "ListArtifactsOfReleasesByEcosystem"} {
		t.Run(query, func(t *testing.T) {
			svc := newService(pool, query)
			svc.Deployed = fakeDeployed{byApp: map[string][]string{
				"nodes-control": {"2026.1229.1"},
			}}
			svc.DeployedPacts = nil
			if _, err := svc.Pins(context.Background()); !errors.Is(err, errBoom) {
				t.Fatalf("want %v, got %v", errBoom, err)
			}
		})
	}
}

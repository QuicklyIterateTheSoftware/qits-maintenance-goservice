package scan_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

const tunnelCatalog = `[versions]
qitsTunnel = "2026.1222.31043"

[libraries]
tunnel = { module = "eu.wohlben.qits:qits-network-access-tunnel", version.ref = "qitsTunnel" }
`

const catalogPins = `SELECT concat_ws(' ', manifest_path, ecosystem, name, version, kind, location) FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`

func TestScanStoresTheGradleCatalogPins(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{
		shas:  map[string]string{"main": "sha-head"},
		files: map[string]string{"gradle/libs.versions.toml": tunnelCatalog},
		// below a test tree: not read, so it cannot fail the scan
		blobErr: map[string]error{"testdata/gradle/libs.versions.toml": errors.New("read")},
	}
	if _, err := svcFor(pool, gh, listed("qits-x")...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	if got := repoState(t, pool, "qits-x"); got.status != "OK" {
		t.Fatalf("row = %+v", got)
	}
	want := []string{"gradle/libs.versions.toml maven eu.wohlben.qits:qits-network-access-tunnel 2026.1222.31043 INTERNAL property:qitsTunnel"}
	if got := strings1(t, pool, catalogPins); !reflect.DeepEqual(got, want) {
		t.Errorf("pins = %v, want %v", got, want)
	}
}

func TestScanWithMavenIgnoredDoesNotReadTheGradleCatalog(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{
		shas:    map[string]string{"main": "sha-head"},
		files:   map[string]string{".config/qits/maintenance.yml": "ignore: [maven]\n"},
		blobErr: map[string]error{"gradle/libs.versions.toml": errors.New("read")},
	}
	if _, err := svcFor(pool, gh, listed("qits-x")...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	if got := repoState(t, pool, "qits-x"); got.status != "OK" {
		t.Fatalf("row = %+v", got)
	}
	if got := strings1(t, pool, catalogPins); len(got) != 0 {
		t.Errorf("pins = %v", got)
	}
}

// qits-4977: a catalog pin makes its repository a downstream and an archive
// blocker of the library's publisher.
func TestScannedGradleCatalogPinReachesTheGraph(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_repository (name, project, catalog_id, archetype, status, dependency_bumps)
		VALUES ('qits-tunnel-golib', 'qits', 'cat-qits-tunnel-golib', 'LIBRARY', 'OK', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'maven', 'eu.wohlben.qits:qits-network-access-tunnel', '2026.1222.31043', 'qits-tunnel-golib', now(), 'INGESTED')`, ids.New()); err != nil {
		t.Fatal(err)
	}
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: map[string]string{"gradle/libs.versions.toml": tunnelCatalog}}
	svc := svcFor(pool, gh, listed("qits-tunnel-golib", "qits-x")...)
	if _, err := svc.Request(ctx, "INTERNAL", "qits-x", "MANUAL"); err != nil {
		t.Fatal(err)
	}

	g := graph.Service{Q: store.New(pool)}
	closure, err := g.Downstream(ctx, "qits-tunnel-golib")
	if err != nil {
		t.Fatal(err)
	}
	if len(closure.Downstream) != 1 || closure.Downstream[0].Repository != "qits-x" {
		t.Errorf("downstream = %+v", closure.Downstream)
	}
	blockers, err := g.ArchiveBlockers(ctx, "qits-tunnel-golib")
	if err != nil {
		t.Fatal(err)
	}
	if !blockers.Blocked || len(blockers.Blockers) != 1 || blockers.Blockers[0].Repository != "qits-x" {
		t.Errorf("blockers = %+v", blockers)
	}
}

package adoption_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func strPtr(s string) *string { return &s }

func TestByReleaseAndLatestCacheInPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	g := graph.Service{Q: q}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	svc := adoption.Service{
		Q:            q,
		Graph:        g,
		CacheEnabled: true,
		Clock:        func() time.Time { return now },
	}

	for _, r := range []struct {
		name, project, catID, arch string
	}{
		{"ui-lib", "qits", "00000000-0000-4000-8000-000000000001", "LIBRARY"},
		{"app-fe", "qits", "00000000-0000-4000-8000-000000000002", "FRONTEND"},
		{"app-svc", "qits", "00000000-0000-4000-8000-000000000003", "SERVICE"},
	} {
		if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{
			Name:            r.name,
			Project:         strPtr(r.project),
			CatalogID:       strPtr(r.catID),
			Archetype:       strPtr(r.arch),
			MainBranch:      strPtr("main"),
			Status:          "OK",
			DependencyBumps: true,
		}); err != nil {
			t.Fatalf("upsert repo %s: %v", r.name, err)
		}
	}

	_, err := pool.Exec(ctx, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'npm', '@qits/ui', '2026.905.1', 'ui-lib', $2, 'INGESTED')
	`, uuid.NewString(), now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("insert lib artifact: %v", err)
	}
	for _, p := range []struct{ repo, eco, name, ver string }{
		{"app-fe", "npm", "@qits/ui", "2026.905.1"},
		{"app-svc", "gitlink", "app-fe", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	} {
		if err := q.InsertPin(ctx, store.InsertPinParams{
			ID:           uuid.NewString(),
			Repository:   p.repo,
			ManifestPath: "package.json",
			Ecosystem:    p.eco,
			Name:         p.name,
			Version:      p.ver,
			Kind:         "INTERNAL",
			Location:     "dep:" + p.name,
		}); err != nil {
			t.Fatalf("insert pin: %v", err)
		}
	}
	feRelID := uuid.NewString()
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
		VALUES ($1, 'app-fe', '2026.906.1', 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', $2, true)
	`, feRelID, now.Add(-1*time.Hour))
	if err != nil {
		t.Fatalf("insert fe release: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version)
		VALUES ($1, $2, 'npm', '@qits/ui', '2026.905.1')
	`, uuid.NewString(), feRelID)
	if err != nil {
		t.Fatalf("insert fe release pin: %v", err)
	}

	if err := g.RefreshEdges(ctx); err != nil {
		t.Fatalf("refresh edges: %v", err)
	}

	journey, err := svc.ByRelease(ctx, "00000000-0000-4000-8000-000000000001", "2026.905.1")
	if err != nil {
		t.Fatalf("ByRelease: %v", err)
	}
	if journey.Repository != "ui-lib" {
		t.Fatalf("repository = %q, want ui-lib", journey.Repository)
	}
	if len(journey.Adopters) != 2 {
		t.Fatalf("adopters = %d, want 2: %+v", len(journey.Adopters), journey.Adopters)
	}
	if journey.Adopters[0].Repository != "app-fe" || journey.Adopters[0].State != adoption.StateAdopted ||
		journey.Adopters[0].AdoptedVersion == nil || *journey.Adopters[0].AdoptedVersion != "2026.906.1" {
		t.Fatalf("unexpected app-fe adopter: %+v", journey.Adopters[0])
	}
	if journey.Adopters[1].Repository != "app-svc" || journey.Adopters[1].State != adoption.StatePending {
		t.Fatalf("unexpected app-svc adopter: %+v", journey.Adopters[1])
	}

	latest, err := svc.Latest(ctx, "")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if len(latest.Repositories) != 1 || latest.Repositories[0].Adopted != 1 || latest.Repositories[0].Adopters != 2 {
		t.Fatalf("unexpected latest adoption: %+v", latest)
	}
	cached, err := q.GetLatestAdoption(ctx, "")
	if err != nil {
		t.Fatalf("expected mt_latest_adoption row in Postgres: %v", err)
	}
	if cached.InputsGeneration != 0 {
		t.Fatalf("expected generation 0, got %d", cached.InputsGeneration)
	}

	svcRelID := uuid.NewString()
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
		VALUES ($1, 'app-svc', '2026.907.1', 'cccccccccccccccccccccccccccccccccccccccc', $2, true)
	`, svcRelID, now.Add(-30*time.Minute))
	if err != nil {
		t.Fatalf("insert svc release: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version)
		VALUES ($1, $2, 'gitlink', 'app-fe', 'bbbbbbbbbbbb')
	`, uuid.NewString(), svcRelID)
	if err != nil {
		t.Fatalf("insert svc gitlink pin: %v", err)
	}
	if err := svc.MarkStale(ctx); err != nil {
		t.Fatalf("MarkStale: %v", err)
	}
	latest2, err := svc.Latest(ctx, "")
	if err != nil {
		t.Fatalf("Latest after MarkStale: %v", err)
	}
	if len(latest2.Repositories) != 1 || latest2.Repositories[0].Adopted != 2 || latest2.Repositories[0].Adopters != 2 {
		t.Fatalf("expected 2/2 adopted after gitlink adoption, got %+v", latest2)
	}
}

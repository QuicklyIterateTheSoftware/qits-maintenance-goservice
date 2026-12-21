package inventory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func strPtr(s string) *string        { return &s }
func timePtr(t time.Time) *time.Time { return &t }

func TestInventoryRepositoriesDependenciesPinsAndBumps(t *testing.T) {
	ctx := context.Background()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	g := graph.Service{Q: q}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	svc := inventory.Service{
		Q:     q,
		Graph: g,
		Clock: func() time.Time { return now },
	}

	if _, err := svc.Pins(ctx); !errors.Is(err, inventory.ErrEmptyInventory) {
		t.Fatalf("expected ErrEmptyInventory, got %v", err)
	}

	if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{
		Name:            "svc-a",
		Project:         strPtr("qits"),
		Archetype:       strPtr("SERVICE"),
		MainBranch:      strPtr("main"),
		LastScanAt:      timePtr(now),
		HeadSha:         strPtr("3f1a9c0b7d2e4f5a6b8c9d0e1f2a3b4c5d6e7f80"),
		Status:          "OK",
		DependencyBumps: true,
	}); err != nil {
		t.Fatalf("upsert repo: %v", err)
	}
	if err := q.InsertGroup(ctx, store.InsertGroupParams{
		ID:         uuid.NewString(),
		Repository: "svc-a",
		Name:       "dependencies",
		Ordinal:    0,
		Patterns:   "[]",
		Source:     "DEFAULT",
		Kind:       strPtr("INTERNAL"),
	}); err != nil {
		t.Fatalf("insert group: %v", err)
	}
	if err := q.InsertGroup(ctx, store.InsertGroupParams{
		ID:         uuid.NewString(),
		Repository: "svc-a",
		Name:       "external",
		Ordinal:    1,
		Patterns:   "[]",
		Source:     "DEFAULT",
		Kind:       strPtr("EXTERNAL"),
	}); err != nil {
		t.Fatalf("insert group: %v", err)
	}
	for _, p := range []struct{ eco, name, ver, kind, path string }{
		{"maven", "eu.wohlben.qits:qits-eventstream", "2026.811.1", "INTERNAL", "pom.xml"},
		{"docker", "hub/library/postgres", "18.4", "EXTERNAL", "docker/Dockerfile"},
	} {
		if err := q.InsertPin(ctx, store.InsertPinParams{
			ID:           uuid.NewString(),
			Repository:   "svc-a",
			ManifestPath: p.path,
			Ecosystem:    p.eco,
			Name:         p.name,
			Version:      p.ver,
			Kind:         p.kind,
			Location:     "dep:" + p.name,
		}); err != nil {
			t.Fatalf("insert pin: %v", err)
		}
	}
	if err := q.UpsertLatest(ctx, store.UpsertLatestParams{
		ID:        uuid.NewString(),
		Ecosystem: "maven",
		Name:      "eu.wohlben.qits:qits-eventstream",
		Latest:    strPtr("2026.821.3"),
		CheckedAt: now,
	}); err != nil {
		t.Fatalf("upsert latest: %v", err)
	}
	for _, a := range []struct{ eco, name string }{
		{"maven", "eu.wohlben.qits:qits-eventstream"},
		{"docker", "qits/eventstream-daemon"},
		{"daemon", "qits-eventstream-daemon"},
	} {
		_, err := pool.Exec(ctx, `
			INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, $2, $3, '2026.811.1', 'eventstream-repo', $4, 'INGESTED')
		`, uuid.NewString(), a.eco, a.name, now)
		if err != nil {
			t.Fatalf("insert artifact: %v", err)
		}
	}

	repos, err := svc.Repositories(ctx)
	if err != nil {
		t.Fatalf("Repositories: %v", err)
	}
	if len(repos) != 1 || repos[0].Pending != 1 {
		t.Fatalf("expected 1 repo with 1 pending, got %+v", repos)
	}

	detail, err := svc.Repository(ctx, "svc-a")
	if err != nil {
		t.Fatalf("Repository: %v", err)
	}
	if detail.Pending != 1 || len(detail.Pins) != 2 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if _, err := svc.Repository(ctx, "no-such"); !errors.Is(err, inventory.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	deps, err := svc.Dependencies(ctx, "*eventstream*", "INTERNAL")
	if err != nil {
		t.Fatalf("Dependencies: %v", err)
	}
	if len(deps) != 1 || !deps[0].Pins[0].Pending {
		t.Fatalf("unexpected deps: %+v", deps)
	}

	pinSrc, err := svc.Pins(ctx)
	if err != nil {
		t.Fatalf("Pins: %v", err)
	}
	if len(pinSrc.Pins) != 3 {
		t.Fatalf("expected 3 pins (maven + carried docker + carried daemon), got %d: %+v", len(pinSrc.Pins), pinSrc.Pins)
	}

	imgs, err := svc.Images(ctx)
	if err != nil {
		t.Fatalf("Images: %v", err)
	}
	if len(imgs) != 1 || imgs[0].Name != "hub/library/postgres" || imgs[0].Version != "18.4" {
		t.Fatalf("unexpected images: %+v", imgs)
	}
}

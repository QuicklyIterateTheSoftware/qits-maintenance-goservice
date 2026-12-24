package scan_test

// A scan's row always ends: on shutdown, when the queue refuses it, and when a
// process left it open (qits-4321).

import (
	"context"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// blockingCatalog blocks until its context is cancelled, as a scan caught by a
// deploy's SIGTERM does.
type blockingCatalog struct{ started chan struct{} }

func (b blockingCatalog) ListRepositories(ctx context.Context) ([]scan.CatalogEntry, error) {
	close(b.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func scanRow(t *testing.T, q *store.Queries, id string) store.MtScan {
	t.Helper()
	s, err := q.GetScan(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantEnded(t *testing.T, s store.MtScan, status, message string) {
	t.Helper()
	got := ""
	if s.Message != nil {
		got = *s.Message
	}
	if s.Status != status || got != message || s.FinishedAt == nil {
		t.Fatalf("scan = %s %q finished %v, want %s %q", s.Status, got, s.FinishedAt, status, message)
	}
}

func TestAScanInterruptedByShutdownEndsFailed(t *testing.T) {
	q := store.New(testkit.OpenDB(t))
	cat := blockingCatalog{started: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: cat, GitHost: emptyRepos{}, Open: scan.NewOpenScans(),
		Submit: func(_ string, fn func(context.Context)) {
			go func() { defer close(done); fn(ctx) }()
		}}
	id, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL")
	if err != nil {
		t.Fatal(err)
	}
	<-cat.started
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the scan did not stop")
	}
	wantEnded(t, scanRow(t, q, id), "FAILED", scan.MessageInterruptedByShutdown)
	if n := svc.FailOwnOpen(context.Background()); n != 0 {
		t.Errorf("FailOwnOpen closed %d; the scan had ended itself", n)
	}
}

func TestFailOwnOpenClosesAScanStillQueuedAtShutdown(t *testing.T) {
	q := store.New(testkit.OpenDB(t))
	var queued []func(context.Context)
	svc := scan.Service{Q: q, Graph: graph.Service{Q: q}, Projects: qitsProject, Catalog: catalog{}, GitHost: emptyRepos{}, Open: scan.NewOpenScans(),
		Submit: func(_ string, fn func(context.Context)) { queued = append(queued, fn) }}
	ctx := context.Background()
	stuck, err := svc.Request(ctx, "INTERNAL", "", "MANUAL")
	if err != nil {
		t.Fatal(err)
	}
	ran, err := svc.Request(ctx, "INTERNAL", "", "MANUAL")
	if err != nil {
		t.Fatal(err)
	}
	queued[1](ctx) // the second ran; the first never left the queue
	if n := svc.FailOwnOpen(ctx); n != 1 {
		t.Fatalf("FailOwnOpen closed %d, want 1", n)
	}
	wantEnded(t, scanRow(t, q, stuck), "FAILED", scan.MessageInterruptedByShutdown)
	if s := scanRow(t, q, ran); s.Status != "SUCCEEDED" {
		t.Fatalf("the scan that ran = %s", s.Status)
	}
}

func TestAScanTheQueueRefusesEndsFailed(t *testing.T) {
	q := store.New(testkit.OpenDB(t))
	svc := scan.Service{Q: q, Open: scan.NewOpenScans(),
		Submit:    func(string, func(context.Context)) { t.Fatal("Submit used although TrySubmit is set") },
		TrySubmit: func(string, func(context.Context)) bool { return false }}
	id, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL")
	if !errors.Is(err, scan.ErrQueueFull) || id == "" {
		t.Fatalf("Request = %q, %v; want the id and ErrQueueFull", id, err)
	}
	wantEnded(t, scanRow(t, q, id), "FAILED", scan.MessageWorkQueueFull)
	if n := svc.FailOwnOpen(context.Background()); n != 0 {
		t.Errorf("FailOwnOpen closed %d; the refused scan is not open", n)
	}
}

func TestFailInterruptedClosesWhatAGoneProcessLeftOpen(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	ctx := context.Background()
	boot := time.Now().UTC()
	old := boot.Add(-time.Hour)
	for _, p := range []store.InsertScanParams{
		{ID: "00000000-0000-4000-8000-000000000001", Scope: "ALL", Trigger: "MANUAL", Status: "RUNNING", StartedAt: old},
		{ID: "00000000-0000-4000-8000-000000000002", Scope: "ALL", Trigger: "MANUAL", Status: "FAILED", StartedAt: old, FinishedAt: &old, Message: ptr("boom")},
	} {
		if err := q.InsertScan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	svc := scan.Service{Q: q}
	n, err := svc.FailInterrupted(ctx, boot)
	if err != nil || n != 1 {
		t.Fatalf("FailInterrupted = %d, %v", n, err)
	}
	wantEnded(t, scanRow(t, q, "00000000-0000-4000-8000-000000000001"), "FAILED", scan.MessageInterruptedByRestart)
	wantEnded(t, scanRow(t, q, "00000000-0000-4000-8000-000000000002"), "FAILED", "boom")
	svc.FailInterruptedAtBoot(ctx, boot) // nothing left: no error, nothing closed
}

func ptr(s string) *string { return &s }

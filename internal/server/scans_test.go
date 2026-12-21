package server_test

// A scan's row always ends (qits-4321): one a gone process left RUNNING reads
// FAILED once the boot sweep ran, and one the work queue refuses answers 503.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestAScanAGoneProcessLeftOpenReadsFailedAfterTheBootSweep(t *testing.T) {
	env := testkit.Start(t)
	const id = "00000000-0000-4000-8000-0000000000aa"
	exec(t, env, `INSERT INTO mt_scan (id, scope, trigger, status, started_at) VALUES ($1, 'INTERNAL', 'BOOT', 'RUNNING', $2)`,
		id, time.Now().Add(-time.Hour))
	if _, err := (scan.Service{Q: store.New(env.Pool)}).FailInterrupted(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	status, body := reader.get("/maintenance/api/scans/" + id)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	var row reads.ScanDTO
	if err := json.Unmarshal(body, &row); err != nil {
		t.Fatal(err)
	}
	if row.Status != "FAILED" || row.Message == nil || *row.Message != "interrupted by restart" || row.FinishedAt == nil {
		t.Fatalf("row: %s", body)
	}
}

func TestAScanTheWorkQueueRefusesAnswers503(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(server.New(server.Deps{
		Scan: scan.Service{Q: q, TrySubmit: func(string, func(context.Context)) bool { return false }, Log: log},
		Log:  log,
	}))
	defer srv.Close()
	c := client{t: t, url: srv.URL}
	status, body := c.post("/maintenance/api/scans", `{"scope":"INTERNAL"}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(message(t, body), "work queue is full") {
		t.Fatalf("%d %s", status, body)
	}
	var open int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_scan WHERE status <> 'FAILED'`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("%d scans not FAILED (%v)", open, err)
	}
}

package peers_test

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/peers"
	observabilitygoldenmasters "qits.wohlben.eu/qits-observability-golden-masters"
)

// TestMemoryReportReadsTheGoldenMaster reads qits-observability's recorded
// memory report, nulls included, the way the decisions read it (qits-3831).
func TestMemoryReportReadsTheGoldenMaster(t *testing.T) {
	body, err := fs.ReadFile(observabilitygoldenmasters.FS, "golden-masters/daily-memory-of-two-platform-services/getMemoryReport.json")
	if err != nil {
		t.Fatal(err)
	}
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	c := &peers.Client{HTTP: srv.Client(), Cfg: config.Config{ObservabilityURL: srv.URL}}
	rep, err := c.MemoryReport(context.Background(), 11)
	if err != nil {
		t.Fatal(err)
	}
	if asked != "/observability/api/memory?days=11" {
		t.Errorf("asked %s", asked)
	}
	if rep.Until.Format("2006-01-02") != "2026-01-01" || len(rep.Services) != 2 {
		t.Fatalf("report = %+v", rep)
	}
	ex := rep.Service("qits-example")
	if ex == nil || len(ex.Versions) != 2 || len(ex.Days) != 3 {
		t.Fatalf("qits-example = %+v", ex)
	}
	if ex.Days[1].WorkingSetPeakBytes == nil || *ex.Days[1].WorkingSetPeakBytes != 250000000 || ex.Days[1].OOMKills != 1 ||
		ex.Days[1].LimitBytes == nil || *ex.Days[1].LimitBytes != 268435456 {
		t.Errorf("qits-example 2025-12-31 = %+v", ex.Days[1])
	}
	if v := ex.Versions[0]; v.FirstSeenAt == nil || v.Version != "2026.1231.120000" {
		t.Errorf("qits-example newest version = %+v", v)
	}
	other := rep.Service("qits-other")
	if other == nil || other.Days[0].WorkingSetPeakBytes != nil || other.LimitBytes != nil || other.Versions[0].FirstSeenAt != nil {
		t.Errorf("qits-other's nulls = %+v", other)
	}
}

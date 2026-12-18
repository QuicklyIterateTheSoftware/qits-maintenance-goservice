package peers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

func TestPresentVersionsAddsCalverForGoModules(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/qits.wohlben.eu/qits-integrations-golib/@v/list" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("v0.20261211.183404\nv0.20261204.81632\nv1.2.3\n"))
	}))
	t.Cleanup(srv.Close)

	c := &Client{HTTP: srv.Client(), Cfg: config.Config{GoRegistryURL: srv.URL}}
	got, err := c.PresentVersions(context.Background(), version.EcosystemGo, "qits.wohlben.eu/qits-integrations-golib")
	if err != nil {
		t.Fatalf("PresentVersions: %v", err)
	}
	for _, want := range []string{
		"v0.20261211.183404", "2026.1211.183404",
		"v0.20261204.81632", "2026.1204.81632",
		"v1.2.3",
	} {
		if !got[want] {
			t.Errorf("PresentVersions missing %q; got %v", want, got)
		}
	}
}

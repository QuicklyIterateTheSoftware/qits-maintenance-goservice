package peers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
)

// goPair serves a Go proxy list on the mirror and one on the registry and
// records the paths each was asked (qits-4349).
type goPair struct {
	mirror, registry *httptest.Server
	mu               sync.Mutex
	mirrorHits       []string
	registryHits     []string
}

func newGoPair(t *testing.T, mirrorBody, registryBody string) *goPair {
	t.Helper()
	g := &goPair{}
	g.mirror = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.mirrorHits = append(g.mirrorHits, r.URL.Path)
		g.mu.Unlock()
		_, _ = w.Write([]byte(mirrorBody))
	}))
	g.registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.registryHits = append(g.registryHits, r.URL.Path)
		g.mu.Unlock()
		_, _ = w.Write([]byte(registryBody))
	}))
	t.Cleanup(g.mirror.Close)
	t.Cleanup(g.registry.Close)
	return g
}

func (g *goPair) client() *Client {
	return &Client{HTTP: g.mirror.Client(), Cfg: config.Config{
		GoMirrorURL:   g.mirror.URL + "/golang",
		GoRegistryURL: g.registry.URL + "/go",
	}}
}

func TestLookupLatestGoExternalAsksTheMirror(t *testing.T) {
	g := newGoPair(t, "v0.30.0\nv0.33.0\nv0.31.0\n", "v9.9.9\n")
	got, src, err := g.client().LookupLatest(context.Background(), "go", "EXTERNAL", "golang.org/x/net", "")
	if err != nil || got != "v0.33.0" {
		t.Fatalf("LookupLatest = %q %v", got, err)
	}
	if want := g.mirror.URL + "/golang/golang.org/x/net/@v/list"; src != want {
		t.Errorf("source = %q, want %q", src, want)
	}
	if len(g.registryHits) != 0 {
		t.Errorf("the hosted registry was asked: %v", g.registryHits)
	}
}

func TestLookupLatestGoInternalAsksTheRegistry(t *testing.T) {
	g := newGoPair(t, "v9.9.9\n", "v0.20261211.183404\nv0.20261204.81632\n")
	got, src, err := g.client().LookupLatest(context.Background(), "go", "INTERNAL", "qits.wohlben.eu/qits-integrations-golib", "")
	if err != nil || got != "v0.20261211.183404" {
		t.Fatalf("LookupLatest = %q %v", got, err)
	}
	if want := g.registry.URL + "/go/qits.wohlben.eu/qits-integrations-golib/@v/list"; src != want {
		t.Errorf("source = %q, want %q", src, want)
	}
	if len(g.mirrorHits) != 0 {
		t.Errorf("the mirror was asked: %v", g.mirrorHits)
	}
}

func TestLookupLatestGoExternalEscapesOnTheMirror(t *testing.T) {
	g := newGoPair(t, "v1.2.0\nv1.3.2\n", "")
	if _, _, err := g.client().LookupLatest(context.Background(), "go", "EXTERNAL", "github.com/BurntSushi/toml", ""); err != nil {
		t.Fatal(err)
	}
	if len(g.mirrorHits) != 1 || g.mirrorHits[0] != "/golang/github.com/!burnt!sushi/toml/@v/list" {
		t.Errorf("mirror asked %v", g.mirrorHits)
	}
}

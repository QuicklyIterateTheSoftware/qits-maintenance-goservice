package ingress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
)

var ok = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusTeapot)
})

func do(h http.Handler, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func gate() *auth.Normalizer {
	return &auth.Normalizer{Validator: &auth.Validator{IdpURL: "http://127.0.0.1:1"}, Domain: "example.test"}
}

func TestWrapNoOptionsIsTransparent(t *testing.T) {
	h := Wrap(ok, Options{})
	if rec := do(h, "GET", "/anything", nil); rec.Code != http.StatusTeapot {
		t.Fatalf("code = %d", rec.Code)
	}
}

func TestWrapGateOpensOnlyHealthPaths(t *testing.T) {
	g := gate()
	h := Wrap(ok, Options{Gate: g})
	if len(g.HealthPaths) != len(HealthPaths) {
		t.Fatalf("gate health paths = %v", g.HealthPaths)
	}
	for _, p := range HealthPaths {
		if rec := do(h, "GET", p, nil); rec.Code != http.StatusTeapot {
			t.Errorf("%s: code = %d, want open", p, rec.Code)
		}
	}
	for _, p := range []string{"/maintenance/api/anything", "/maintenance/q/health/other"} {
		if rec := do(h, "GET", p, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: code = %d, want 401", p, rec.Code)
		}
	}
}

func TestWrapCORS(t *testing.T) {
	h := Wrap(ok, Options{CORS: true, Domain: "example.test"})
	rec := do(h, "GET", "/x", map[string]string{"Origin": "https://qits.example.test"})
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://qits.example.test" {
		t.Fatalf("allow-origin = %q", got)
	}
	rec = do(h, "GET", "/x", map[string]string{"Origin": "https://evil.example"})
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("foreign origin allowed: %q", got)
	}
}

func TestWrapCORSAnswersPreflightBeforeGate(t *testing.T) {
	h := Wrap(ok, Options{Gate: gate(), CORS: true, Domain: "example.test"})
	rec := do(h, "OPTIONS", "/maintenance/api/x", map[string]string{
		"Origin":                        "https://qits.example.test",
		"Access-Control-Request-Method": "GET",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight code = %d", rec.Code)
	}
}

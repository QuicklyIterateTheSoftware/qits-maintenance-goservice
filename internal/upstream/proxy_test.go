package upstream_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/upstream"
)

type stubToggle struct{ on bool }

func (s *stubToggle) BoolOr(context.Context, string, bool) bool { return s.on }

func TestProxyToggleGate(t *testing.T) {
	java := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", "java")
		_, _ = io.WriteString(w, "from-java:"+r.URL.Path)
	}))
	defer java.Close()

	tog := &stubToggle{on: false}
	proxy, err := upstream.New(java.URL, tog, "maintenance-go", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	goHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", "go")
		_, _ = io.WriteString(w, "from-go:"+r.URL.Path)
	})
	gated := proxy.Gate(goHandler)

	// Toggle off -> proxied to Java
	rec := httptest.NewRecorder()
	gated.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/maintenance/api/artifacts", nil))
	if rec.Header().Get("X-Backend") != "java" {
		t.Fatalf("expected java backend when toggle off, got %q (%s)", rec.Header().Get("X-Backend"), rec.Body.String())
	}

	// Toggle on -> served by Go
	tog.on = true
	rec = httptest.NewRecorder()
	gated.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/maintenance/api/artifacts", nil))
	if rec.Header().Get("X-Backend") != "go" {
		t.Fatalf("expected go backend when toggle on, got %q (%s)", rec.Header().Get("X-Backend"), rec.Body.String())
	}
}

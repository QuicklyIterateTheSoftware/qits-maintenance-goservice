package peers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
)

func TestClientContains(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/githost/api/repositories/repo-1/contains" {
			http.Error(w, "bad path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		commit := r.URL.Query().Get("commit")
		in := r.URL.Query().Get("in")
		if in != "head-sha" {
			http.Error(w, "unexpected in: "+in, http.StatusBadRequest)
			return
		}
		if project := r.URL.Query().Get("project"); project != "p" {
			http.Error(w, "unexpected project: "+project, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch commit {
		case "yes":
			_, _ = w.Write([]byte(`{"repoId":"repo-1","commit":"yes","in":"head-sha","contains":true}`))
		case "no":
			_, _ = w.Write([]byte(`{"repoId":"repo-1","commit":"no","in":"head-sha","contains":false}`))
		case "missing-field":
			_, _ = w.Write([]byte(`{"repoId":"repo-1","commit":"missing-field","in":"head-sha"}`))
		case "404":
			http.Error(w, `{"error":"no-such-commit"}`, http.StatusNotFound)
		default:
			http.Error(w, "unexpected commit", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	c := &Client{HTTP: srv.Client(), Cfg: config.Config{GithostURL: srv.URL}}
	ctx := context.Background()

	if got, err := c.Contains(ctx, "p", "repo-1", "yes", "head-sha"); err != nil || !got {
		t.Fatalf("Contains(yes) = (%v, %v), want (true, nil)", got, err)
	}
	if got, err := c.Contains(ctx, "p", "repo-1", "no", "head-sha"); err != nil || got {
		t.Fatalf("Contains(no) = (%v, %v), want (false, nil)", got, err)
	}
	if got, err := c.Contains(ctx, "p", "repo-1", "404", "head-sha"); err == nil || got {
		t.Fatalf("Contains(404) = (%v, %v), want (false, error)", got, err)
	}
	if got, err := c.Contains(ctx, "p", "repo-1", "missing-field", "head-sha"); err == nil || got {
		t.Fatalf("Contains(missing-field) = (%v, %v), want (false, error)", got, err)
	}
	if got, err := c.Contains(ctx, "p", "", "yes", "head-sha"); err == nil || got {
		t.Fatalf("Contains(empty repo) = (%v, %v), want (false, error)", got, err)
	}
}

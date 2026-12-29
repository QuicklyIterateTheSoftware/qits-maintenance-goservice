package peers_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/peers"
)

// The issue of bumps that stand still (qits-5844): filed, found by the start of its title, resolved.
func TestIssues(t *testing.T) {
	ctx := context.Background()
	status, answer := 200, ""
	var got, sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, sent = r.Method+" "+r.URL.RequestURI(), string(b)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := &peers.Client{HTTP: srv.Client(), Cfg: config.Config{ProjectsURL: srv.URL}}

	status, answer = 201, `{"qualifiedId":"qits-9"}`
	if id, err := c.OpenIssue(ctx, "qits", "T", "D"); err != nil || id != "qits-9" || got != "POST /projects/api/work" {
		t.Fatalf("open: %q, %v, by %s", id, err, got)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(sent), &body); err != nil || len(body) != 4 || body["archetype"] != "ISSUE" ||
		body["project"] != "qits" || body["title"] != "T" || body["description"] != "D" {
		t.Fatalf("sent %s", sent)
	}
	for _, bad := range []struct {
		status int
		answer string
	}{{403, `{}`}, {201, `{}`}, {201, `x`}} {
		status, answer = bad.status, bad.answer
		if id, err := c.OpenIssue(ctx, "qits", "T", "D"); err == nil {
			t.Errorf("open answered %d %s: %q and no error", status, answer, id)
		}
	}

	status, answer = 200, `{"entities":[{"title":"Other","qualifiedId":"qits-1"},{"title":"Waits since noon","qualifiedId":"qits-2"}]}`
	if id, err := c.FindOpenIssue(ctx, "Waits since "); err != nil || id != "qits-2" || got != "GET /projects/api/work?archetype=ISSUE&status=OPEN" {
		t.Fatalf("find: %q, %v, by %s", id, err, got)
	}
	if id, err := c.FindOpenIssue(ctx, "Nothing"); err != nil || id != "" {
		t.Fatalf("find none: %q, %v", id, err)
	}
	// What is no list is no "there is none": a second issue would be filed.
	for _, bad := range []struct {
		status int
		answer string
	}{{503, `{}`}, {200, `{}`}, {200, `x`}} {
		status, answer = bad.status, bad.answer
		if _, err := c.FindOpenIssue(ctx, "Waits"); err == nil {
			t.Errorf("find answered %d %s: no error", status, answer)
		}
	}

	for code, ok := range map[int]bool{200: true, 404: true, 409: true, 403: false, 500: false} {
		status, answer = code, `{}`
		if err := c.ResolveIssue(ctx, "qits-9", "over"); (err == nil) != ok {
			t.Errorf("resolve answered %d: %v", code, err)
		}
		if got != "POST /projects/api/work/qits-9/status" || sent != `{"reason":"over","target":"RESOLVED"}` {
			t.Fatalf("resolve sent %s %s", got, sent)
		}
	}

	// What a refusal says is in the error, on one line and bounded.
	calls := map[string]func() error{
		"create issue":  func() error { _, err := c.OpenIssue(ctx, "qits", "T", "D"); return err },
		"list issues":   func() error { _, err := c.FindOpenIssue(ctx, "T"); return err },
		"resolve issue": func() error { return c.ResolveIssue(ctx, "qits-9", "over") },
	}
	status = 400
	for what, call := range calls {
		for sent, want := range map[string]string{
			`{"message":"An issue's description holds\n at most 280 characters."}`: ": An issue's description holds at most 280 characters.",
			`<html>gateway`:            ": <html>gateway",
			``:                         "",
			strings.Repeat("é ", 5000): ": " + strings.Repeat("é ", 99) + "é…",
		} {
			answer = sent
			if err := call(); err == nil || err.Error() != "projects "+what+" HTTP 400"+want {
				t.Errorf("%s: %v, want …HTTP 400%s", what, err, want)
			}
		}
	}

	srv.Close()
	if _, err := c.OpenIssue(ctx, "qits", "T", "D"); err == nil {
		t.Error("open: no error from a server that is gone")
	}
	if _, err := c.FindOpenIssue(ctx, "T"); err == nil {
		t.Error("find: no error from a server that is gone")
	}
	if err := c.ResolveIssue(ctx, "qits-9", "over"); err == nil {
		t.Error("resolve: no error from a server that is gone")
	}
}

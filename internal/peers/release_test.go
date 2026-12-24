package peers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

// qits-release answers an open with the request and its placement, as its
// createReleaseRequest golden master records.
const createAnswer = `{"request":{"id":"00000000-0000-4000-8000-000000000003","qualifiedId":"csa-rr-1","state":"PENDING"},` +
	`"placement":{"outcome":"JOINED","queued":false,"detail":"main joined csa-rr-1"}}`

func releaseServer(t *testing.T, bodies *[]map[string]any) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/release/api/repositories/repo-1/release-requests" {
			http.NotFound(w, r)
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		*bodies = append(*bodies, b)
		_, _ = w.Write([]byte(createAnswer))
	}))
	t.Cleanup(srv.Close)
	return &Client{HTTP: srv.Client(), Cfg: config.Config{ReleaseURL: srv.URL}}
}

var change = []pending.Change{{Ecosystem: "maven", ManifestPath: "pom.xml", Name: "eu.wohlben.qits:lib", To: "2026.1210.1"}}

func TestAskBumpSendsNoPriorityAndReadsTheNestedRequest(t *testing.T) {
	var bodies []map[string]any
	c := releaseServer(t, &bodies)
	got := c.AskBump(context.Background(), "repo-1", "main", change)
	if got.Outcome != "REQUESTED" || got.RequestID != "csa-rr-1" || got.Placement != "JOINED" {
		t.Fatalf("outcome = %+v", got)
	}
	if _, has := bodies[0]["automatic"]; has {
		t.Fatalf("body = %v", bodies[0])
	}
	if _, has := bodies[0]["priority"]; has || bodies[0]["branch"] != "main" || bodies[0]["changes"] == nil {
		t.Fatalf("body = %v", bodies[0])
	}
}

func TestRequestMainOnlySendsLowestAndReadsTheNestedRequest(t *testing.T) {
	var bodies []map[string]any
	c := releaseServer(t, &bodies)
	got := c.RequestMainOnly(context.Background(), "repo-1", "main", change)
	if got.RequestID != "csa-rr-1" {
		t.Fatalf("outcome = %+v", got)
	}
	if _, has := bodies[0]["automatic"]; has || bodies[0]["priority"] != "LOWEST" {
		t.Fatalf("body = %v", bodies[0])
	}
}

func TestOpenMainOnlySendsLowestAutomaticAndNoChanges(t *testing.T) {
	var bodies []map[string]any
	c := releaseServer(t, &bodies)
	got := c.OpenMainOnly(context.Background(), "repo-1", "main")
	if got.Outcome != "REQUESTED" || got.RequestID != "csa-rr-1" {
		t.Fatalf("outcome = %+v", got)
	}
	want := map[string]any{"branch": "main", "priority": "LOWEST", "automatic": true}
	if !reflect.DeepEqual(bodies[0], want) {
		t.Fatalf("body = %v", bodies[0])
	}
}

func TestAskMemoryLimitPostsNoBodyToTheKindsRuns(t *testing.T) {
	var gotPath string
	var gotBody []byte
	status, answer := http.StatusAccepted, `{"id":"00000000-0000-4000-8000-000000000012"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	c := &Client{HTTP: srv.Client(), Cfg: config.Config{ReleaseURL: srv.URL}}

	got := c.AskMemoryLimit(context.Background(), "repo-1", "csa-rr-1")
	if got.Status != http.StatusAccepted || len(gotBody) != 0 ||
		gotPath != "POST /release/api/repositories/repo-1/release-requests/csa-rr-1/automations/memory-limit/runs" {
		t.Fatalf("answer %+v, request %s %q", got, gotPath, gotBody)
	}

	status, answer = http.StatusConflict, `{"message":"The automations of csa-rr-1's fold are not decided yet; ask again shortly.","code":"CONFLICT"}`
	got = c.AskMemoryLimit(context.Background(), "repo-1", "csa-rr-1")
	if got.Status != http.StatusConflict || got.Message != "The automations of csa-rr-1's fold are not decided yet; ask again shortly." {
		t.Fatalf("answer %+v", got)
	}
}

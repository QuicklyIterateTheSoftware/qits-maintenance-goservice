package testkit_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func fetch(t *testing.T, url string) (int, string, http.Header) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw), resp.Header
}

func TestIdpMintsTokensItsValidatorTrusts(t *testing.T) {
	idp := testkit.NewIdp(t)

	status, body, _ := fetch(t, idp.URL+"/.well-known/openid-configuration")
	if status != http.StatusOK {
		t.Fatalf("discovery: %d", status)
	}
	var disco map[string]string
	if err := json.Unmarshal([]byte(body), &disco); err != nil {
		t.Fatal(err)
	}
	if disco["issuer"] != idp.URL || disco["jwks_uri"] != idp.URL+"/jwks" {
		t.Fatalf("discovery document %v", disco)
	}
	if status, body, _ := fetch(t, idp.URL+"/jwks"); status != http.StatusOK || !strings.Contains(body, `"kid":"k1"`) {
		t.Fatalf("jwks: %d %s", status, body)
	}

	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := idp.Validator().Middleware("qits:desk")(ok)
	cases := []struct {
		name   string
		token  string
		status int
	}{
		{"holding the role", idp.Mint(t, "qits:agent", "qits:desk"), http.StatusNoContent},
		{"without the role", idp.Mint(t, "qits:agent"), http.StatusForbidden},
		{"another idp's token", testkit.NewIdp(t).Mint(t, "qits:desk"), http.StatusUnauthorized},
		{"no token", "", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if c.token != "" {
				req.Header.Set("Authorization", "Bearer "+c.token)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}
		})
	}
}

func TestFakePeers(t *testing.T) {
	fp := testkit.NewFakePeers(t)

	status, body, hdr := fetch(t, fp.URL+"/deployments/api/pins")
	if status != http.StatusOK || body != `{"pins":[]}` || hdr.Get("Content-Type") != "application/json" {
		t.Fatalf("default deployments pins: %d %q %v", status, body, hdr)
	}

	fp.Answer("/projects/api/things", `{"things":1}`)
	fp.Answer("/projects/api/things?page=2", `{"things":2}`)
	fp.AnswerBytes("/artifacts/blob.jar", []byte{0xca, 0xfe})

	cases := []struct {
		path   string
		status int
		body   string
		ctype  string
	}{
		{"/projects/api/things", 200, `{"things":1}`, "application/json"},
		{"/projects/api/things?page=2", 200, `{"things":2}`, "application/json"},
		{"/projects/api/things?page=3", 200, `{"things":1}`, "application/json"},
		{"/artifacts/blob.jar", 200, "\xca\xfe", "application/octet-stream"},
		{"/nowhere?x=1", 404, "unscripted peer path: /nowhere?x=1\n", ""},
	}
	for _, c := range cases {
		status, body, hdr := fetch(t, fp.URL+c.path)
		if status != c.status || body != c.body {
			t.Errorf("%s: %d %q, want %d %q", c.path, status, body, c.status, c.body)
		}
		if c.ctype != "" && hdr.Get("Content-Type") != c.ctype {
			t.Errorf("%s: content type %q", c.path, hdr.Get("Content-Type"))
		}
	}

	fp.Reset()
	if status, _, _ := fetch(t, fp.URL+"/projects/api/things"); status != http.StatusNotFound {
		t.Fatalf("after Reset a scripted path still answers %d", status)
	}
	if status, _, _ := fetch(t, fp.URL+"/deployments/api/pins"); status != http.StatusOK {
		t.Fatalf("after Reset the default is gone: %d", status)
	}
}

func TestStartServesAndResets(t *testing.T) {
	env := testkit.Start(t)
	if env.URL == "" || env.Server == nil || env.Pool == nil || env.Q == nil {
		t.Fatalf("incomplete env: %+v", env)
	}
	ctx := context.Background()

	if _, err := env.Pool.Exec(ctx, `
		INSERT INTO mt_repository (name, project, catalog_id, archetype, main_branch, status, dependency_bumps)
		VALUES ('selftest-service', 'qits', 'cat-1', 'SERVICE', 'main', 'OK', true)`); err != nil {
		t.Fatal(err)
	}

	tok := env.Idp.Mint(t, "qits:agent")
	get := func() string {
		req, _ := http.NewRequest(http.MethodGet, env.URL+"/maintenance/api/repositories", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("repositories: %d %s", resp.StatusCode, raw)
		}
		return string(raw)
	}
	if body := get(); !strings.Contains(body, "selftest-service") {
		t.Fatalf("seeded repository missing: %s", body)
	}

	var ran atomic.Int32
	for range 3 {
		env.Work.Submit("count", func(ctx context.Context) {
			if ctx.Err() == nil {
				ran.Add(1)
			}
		})
	}
	env.Peers.Answer("/scripted", "{}")

	env.Reset(t)
	if ran.Load() != 3 {
		t.Fatalf("Reset did not drain the work queue: %d ran", ran.Load())
	}
	if body := get(); strings.Contains(body, "selftest-service") {
		t.Fatalf("Reset left the repository behind: %s", body)
	}
	if status, _, _ := fetch(t, env.Peers.URL+"/scripted"); status != http.StatusNotFound {
		t.Fatalf("Reset left a scripted peer: %d", status)
	}
}

func TestOpenDBIsFreshAndMigrated(t *testing.T) {
	a := testkit.OpenDB(t)
	b := testkit.OpenDB(t)
	ctx := context.Background()
	if _, err := a.Exec(ctx, `
		INSERT INTO mt_repository (name, project, catalog_id, archetype, main_branch, status, dependency_bumps)
		VALUES ('only-in-a', 'qits', 'cat-a', 'SERVICE', 'main', 'OK', true)`); err != nil {
		t.Fatal(err)
	}
	var na, nb int
	if err := a.QueryRow(ctx, `SELECT count(*) FROM mt_repository`).Scan(&na); err != nil {
		t.Fatal(err)
	}
	if err := b.QueryRow(ctx, `SELECT count(*) FROM mt_repository`).Scan(&nb); err != nil {
		t.Fatal(err)
	}
	if na != 1 || nb != 0 {
		t.Fatalf("databases are not isolated: a=%d b=%d", na, nb)
	}
}

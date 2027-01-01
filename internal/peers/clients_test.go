package peers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// reply is one canned answer of the routing peer below.
type reply struct {
	status int
	body   string
	header map[string]string
}

// seen is one request the routing peer received.
type seen struct {
	method, uri string
	body        []byte
	header      http.Header
}

// peer is an httptest server answering "METHOD /path" (path without query)
// from a table; anything unrouted answers 418 so a wrong URL fails loudly.
type peer struct {
	mu     sync.Mutex
	routes map[string]reply
	got    []seen
	srv    *httptest.Server
}

func newPeer(t *testing.T, routes map[string]reply) *peer {
	t.Helper()
	p := &peer{routes: routes}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.got = append(p.got, seen{method: r.Method, uri: r.URL.RequestURI(), body: b, header: r.Header.Clone()})
		rep, ok := p.routes[r.Method+" "+r.URL.EscapedPath()]
		p.mu.Unlock()
		if !ok {
			http.Error(w, "unrouted "+r.Method+" "+r.URL.EscapedPath(), http.StatusTeapot)
			return
		}
		for k, v := range rep.header {
			w.Header().Set(k, v)
		}
		if rep.status == 0 {
			rep.status = http.StatusOK
		}
		w.WriteHeader(rep.status)
		_, _ = w.Write([]byte(rep.body))
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *peer) last(t *testing.T) seen {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.got) == 0 {
		t.Fatal("the peer received no request")
	}
	return p.got[len(p.got)-1]
}

// allAt configures every peer origin at base.
func allAt(base string) config.Config {
	return config.Config{
		ProjectsURL: base, ReleaseURL: base, GithostURL: base, DeploymentsURL: base,
		SystemURL: base, NodesURL: base, ArtifactsURL: base, ObservabilityURL: base,
		MavenRegistryURL: base + "/maven", NPMRegistryURL: base + "/npm", OCIRegistryURL: base + "/v2",
		GoRegistryURL: base + "/go", MavenMirrorURL: base + "/central", NPMMirrorURL: base + "/npmjs",
		GoMirrorURL: base + "/golang",
	}
}

func (p *peer) client() *Client { return &Client{HTTP: p.srv.Client(), Cfg: allAt(p.srv.URL)} }

// deadClient points every origin at a server that is already closed, so each
// call fails in transport.
func deadClient(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	return &Client{HTTP: &http.Client{Timeout: 2 * time.Second}, Cfg: allAt(base)}
}

// badURLClient has origins that do not parse as URLs, so request construction fails.
func badURLClient() *Client {
	return &Client{HTTP: http.DefaultClient, Cfg: allAt("http://bad host")}
}

var ctx = context.Background()

// --- New and the platform headers -------------------------------------------------

func TestNewTakesTheConfiguredTimeoutOrSixtySeconds(t *testing.T) {
	if c := New(config.Config{CallTimeout: 7 * time.Second}, nil); c.HTTP.Timeout != 7*time.Second {
		t.Errorf("timeout = %v, want 7s", c.HTTP.Timeout)
	}
	if c := New(config.Config{}, nil); c.HTTP.Timeout != 60*time.Second {
		t.Errorf("timeout = %v, want 60s", c.HTTP.Timeout)
	}
}

// rewrite sends every request to target, keeping path and query: it lets the
// client address a platform host (which earns the bearer) while the answer
// comes from a local test server.
type rewrite struct{ target *url.URL }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.target.Scheme, r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestNewForwardsTheServiceBearerToPlatformHostsOnly(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("OTEL_SERVICE_NAME", "qits-maintenance")
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"opaque","expires_in":3600}`))
	}))
	t.Cleanup(idp.Close)
	p := newPeer(t, map[string]reply{"GET /deployments/api/pins": {body: `{"pins":[]}`}})

	tokens := &auth.ClientCredentials{TokenURL: idp.URL + "/token", ClientID: "qits-maintenance", ClientSecret: "s"}
	target, _ := url.Parse(p.srv.URL)

	c := New(config.Config{DeploymentsURL: "https://deployments.qits.example.test"}, tokens)
	c.HTTP.Transport.(*httpx.Transport).Base = rewrite{target}
	if _, err := c.ByApplication(ctx); err != nil {
		t.Fatal(err)
	}
	h := p.last(t).header
	if h.Get("Authorization") != "Bearer opaque" {
		t.Errorf("Authorization = %q, want the service bearer", h.Get("Authorization"))
	}
	if h.Get(httpx.HeaderCaller) != "qits-maintenance" {
		t.Errorf("%s = %q, want qits-maintenance", httpx.HeaderCaller, h.Get(httpx.HeaderCaller))
	}

	// A host outside the platform never gets the bearer.
	c = New(config.Config{DeploymentsURL: p.srv.URL}, tokens)
	if _, err := c.ByApplication(ctx); err != nil {
		t.Fatal(err)
	}
	if a := p.last(t).header.Get("Authorization"); a != "" {
		t.Errorf("Authorization = %q sent to a non-platform host", a)
	}
}

// --- every caller with no origin configured --------------------------------------

func TestUnconfiguredOriginsAnswerWithoutCalling(t *testing.T) {
	c := &Client{HTTP: http.DefaultClient}
	if _, err := c.ByApplication(ctx); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("ByApplication: %v", err)
	}
	if d := c.DownloadJar(ctx, "g", "a", "1"); d.Failure != "maven registry URL is not configured" || d.OK {
		t.Errorf("DownloadJar: %+v", d)
	}
	if b := c.ReadBlob(ctx, "p", "r", "main", "f"); b.Error == "" || b.Found {
		t.Errorf("ReadBlob: %+v", b)
	}
	if _, err := c.HeadSha(ctx, "p", "r", "main"); err == nil {
		t.Error("HeadSha: no error")
	}
	if _, err := c.ListTree(ctx, "p", "r", "main"); err == nil {
		t.Error("ListTree: no error")
	}
	if _, err := c.Contains(ctx, "p", "r", "a", "b"); err == nil {
		t.Error("Contains: no error")
	}
	if _, err := c.ListRepositories(ctx); err == nil {
		t.Error("ListRepositories: no error")
	}
	if a := c.FetchSbom(ctx, "maven", "g:a", "1"); a.Outcome != sbom.OutcomeUnreachable {
		t.Errorf("FetchSbom: %+v", a)
	}
	if r := c.ReadCIRoom(ctx); r.Readable || !strings.Contains(r.Error, "not configured") {
		t.Errorf("ReadCIRoom: %+v", r)
	}
	if l := c.ListRequests(ctx, "r"); l.Readable {
		t.Errorf("ListRequests: %+v", l)
	}
	if o := c.AskBump(ctx, "r", "main", change); o.Outcome != "RETRY" || !strings.Contains(o.Message, "not configured") {
		t.Errorf("AskBump: %+v", o)
	}
	if a := c.AskMemoryLimit(ctx, "r", "q"); a.Status != 0 || !strings.Contains(a.Message, "not configured") {
		t.Errorf("AskMemoryLimit: %+v", a)
	}
	if _, err := c.MemoryReport(ctx, 1); err == nil {
		t.Error("MemoryReport: no error")
	}
}

// --- every caller when the peer cannot be reached --------------------------------

func TestTransportFailuresSurface(t *testing.T) {
	c := deadClient(t)
	if _, err := c.ByApplication(ctx); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("ByApplication: %v", err)
	}
	if d := c.DownloadJar(ctx, "g", "a", "1"); d.OK || d.Failure == "" {
		t.Errorf("DownloadJar: %+v", d)
	}
	if b := c.ReadBlob(ctx, "p", "r", "main", "f"); b.Error == "" {
		t.Errorf("ReadBlob: %+v", b)
	}
	if _, err := c.HeadSha(ctx, "p", "r", "main"); err == nil {
		t.Error("HeadSha: no error")
	}
	if _, err := c.ListTree(ctx, "p", "r", "main"); err == nil {
		t.Error("ListTree: no error")
	}
	if _, err := c.Contains(ctx, "p", "r", "a", "b"); err == nil {
		t.Error("Contains: no error")
	}
	if _, err := c.ListRepositories(ctx); err == nil {
		t.Error("ListRepositories: no error")
	}
	if a := c.FetchSbom(ctx, "npm", "x", "1"); a.Outcome != sbom.OutcomeUnreachable || a.Reason == "" {
		t.Errorf("FetchSbom: %+v", a)
	}
	for _, eco := range []string{"maven", "npm", "docker", "go"} {
		name := "x"
		switch eco {
		case "maven":
			name = "g:a"
		case "go":
			name = "example.com/x"
		}
		if _, src, err := c.LookupLatest(ctx, eco, "EXTERNAL", name, ""); err == nil || src == "" {
			t.Errorf("LookupLatest(%s): src %q err %v", eco, src, err)
		}
	}
	if _, err := c.PresentVersions(ctx, "go", "example.com/x"); err == nil {
		t.Error("PresentVersions: no error")
	}
	if _, err := c.Get(ctx, "t"); err == nil {
		t.Error("Get: no error")
	}
	if _, err := c.Create(ctx, "p", "t", "i", "d"); err == nil {
		t.Error("Create: no error")
	}
	if err := c.Comment(ctx, "t", "b"); err == nil {
		t.Error("Comment: no error")
	}
	if err := c.Drop(ctx, "t"); err == nil {
		t.Error("Drop: no error")
	}
	if r := c.ReadCIRoom(ctx); r.Readable || !strings.Contains(r.Error, "unreachable") {
		t.Errorf("ReadCIRoom: %+v", r)
	}
	if l := c.ListRequests(ctx, "r"); l.Readable {
		t.Errorf("ListRequests: %+v", l)
	}
	if o := c.OpenMainOnly(ctx, "r", "main"); o.Outcome != "RETRY" || o.Message == "" {
		t.Errorf("OpenMainOnly: %+v", o)
	}
	if a := c.AskMemoryLimit(ctx, "r", "q"); a.Status != 0 || a.Message == "" {
		t.Errorf("AskMemoryLimit: %+v", a)
	}
	if _, err := c.MemoryReport(ctx, 1); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("MemoryReport: %v", err)
	}
}

func TestUnbuildableRequestsSurface(t *testing.T) {
	c := badURLClient()
	if _, err := c.HeadSha(ctx, "p", "r", "main"); err == nil {
		t.Error("get: no error")
	}
	if err := c.Comment(ctx, "t", "b"); err == nil {
		t.Error("postJSON: no error")
	}
	if a := c.AskMemoryLimit(ctx, "r", "q"); a.Message == "" {
		t.Error("post: no error")
	}
	// A payload that does not marshal fails before any request.
	if _, _, err := c.postJSON(ctx, "http://x", map[string]any{"f": func() {}}); err == nil {
		t.Error("postJSON of a func: no error")
	}
}

// --- qits-deployments ------------------------------------------------------------

func TestByApplication(t *testing.T) {
	cases := []struct {
		name    string
		rep     reply
		want    map[string][]string
		wantErr string
	}{
		// The listPins interaction of the deployments pact.
		{"pact", reply{body: `{"pins":[{"applicationName":"contract-app-00000001","shas":["2026.101.120000"]}]}`},
			map[string][]string{"contract-app-00000001": {"2026.101.120000"}}, ""},
		{"trims and drops blanks", reply{body: `{"pins":[{"applicationName":" app ","shas":[" a ",""," "]},{"applicationName":"none","shas":[]}]}`},
			map[string][]string{"app": {"a"}}, ""},
		{"non-2xx", reply{status: 503}, nil, "answered 503"},
		{"malformed", reply{body: `{"pins":`}, nil, "no 'pins' array"},
		{"no pins", reply{body: `{}`}, nil, "no 'pins' array"},
		{"pin without shas", reply{body: `{"pins":[{"applicationName":"a"}]}`}, nil, "no 'shas' array"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeer(t, map[string]reply{"GET /deployments/api/pins": tc.rep})
			got, err := p.client().ByApplication(ctx)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if strings.Join(got[k], ",") != strings.Join(v, ",") {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// --- the hosted maven registry ---------------------------------------------------

func TestDownloadJar(t *testing.T) {
	const path = "/maven/eu/wohlben/qits/lib/1.0/lib-1.0.jar"
	for _, tc := range []struct {
		name string
		rep  reply
		ok   bool
		nf   bool
		fail string
	}{
		{"found", reply{body: "PK-jar"}, true, false, ""},
		{"missing", reply{status: 404}, false, true, ""},
		{"server error", reply{status: 500}, false, false, "HTTP 500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeer(t, map[string]reply{"GET " + path: tc.rep})
			d := p.client().DownloadJar(ctx, "eu.wohlben.qits", "lib", "1.0")
			if d.OK != tc.ok || d.NotFound != tc.nf || d.Failure != tc.fail || d.URL != p.srv.URL+path {
				t.Fatalf("download = %+v", d)
			}
			if tc.ok && string(d.Body) != "PK-jar" {
				t.Fatalf("body = %q", d.Body)
			}
		})
	}
}

// --- githost ---------------------------------------------------------------------

func TestReadBlob(t *testing.T) {
	const path = "/git/proj/repo/blob/refs%2Ftags%2F1.0/.config/qits/release.yml"
	for _, tc := range []struct {
		name string
		rep  reply
	}{
		{"found", reply{body: "kind: service"}},
		{"absent", reply{status: 404}},
		{"error", reply{status: 502}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeer(t, map[string]reply{"GET " + path: tc.rep})
			b := p.client().ReadBlob(ctx, "proj", "repo", "refs/tags/1.0", "/.config/qits/release.yml")
			switch tc.name {
			case "found":
				if !b.Found || b.Content != "kind: service" {
					t.Fatalf("lookup = %+v", b)
				}
			case "absent":
				if !b.Absent || b.Found {
					t.Fatalf("lookup = %+v", b)
				}
			case "error":
				if b.Error != "githost answered 502" {
					t.Fatalf("lookup = %+v", b)
				}
			}
		})
	}
}

func TestHeadSha(t *testing.T) {
	const path = "GET /git/proj/repo/tree/feature%2Fx"
	p := newPeer(t, map[string]reply{path: {header: map[string]string{"Git-Commit-Sha": " abc123 "}}})
	if sha, err := p.client().HeadSha(ctx, "proj", "repo", "feature/x"); err != nil || sha != "abc123" {
		t.Fatalf("HeadSha = %q, %v", sha, err)
	}
	p = newPeer(t, map[string]reply{path: {}})
	if _, err := p.client().HeadSha(ctx, "proj", "repo", "feature/x"); err == nil || !strings.Contains(err.Error(), "no Git-Commit-Sha") {
		t.Fatalf("no header: %v", err)
	}
	p = newPeer(t, map[string]reply{path: {status: 404}})
	if _, err := p.client().HeadSha(ctx, "proj", "repo", "feature/x"); err == nil || !strings.Contains(err.Error(), "404") || !errors.Is(err, scan.ErrNotHeld) {
		t.Fatalf("404: %v, want a revision the host does not hold", err)
	}
	p = newPeer(t, map[string]reply{path: {status: 503}})
	if _, err := p.client().HeadSha(ctx, "proj", "repo", "feature/x"); err == nil || errors.Is(err, scan.ErrNotHeld) {
		t.Fatalf("503: %v, want an error worth asking again", err)
	}
}

func TestListTree(t *testing.T) {
	const path = "GET /git/proj/repo/tree/main"
	p := newPeer(t, map[string]reply{path: {body: `{"entries":[{"path":"pom.xml","type":"blob","sha":"s1"},{"name":"lib","type":"commit","sha":"s2"}]}`}})
	got, err := p.client().ListTree(ctx, "proj", "repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	want := []scan.TreeEntry{{Path: "pom.xml", Type: "blob", Sha: "s1"}, {Path: "lib", Type: "commit", Sha: "s2"}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("tree = %+v", got)
	}
	if q := p.last(t).uri; !strings.HasSuffix(q, "?recursive=true") {
		t.Errorf("asked %s", q)
	}
	p = newPeer(t, map[string]reply{path: {status: 500}})
	if _, err := p.client().ListTree(ctx, "proj", "repo", "main"); err == nil || errors.Is(err, scan.ErrNotHeld) {
		t.Fatalf("non-2xx: %v, want an error worth asking again", err)
	}
	p = newPeer(t, map[string]reply{path: {status: 404}})
	if _, err := p.client().ListTree(ctx, "proj", "repo", "main"); !errors.Is(err, scan.ErrNotHeld) {
		t.Fatalf("404: %v, want a revision the host does not hold", err)
	}
	p = newPeer(t, map[string]reply{path: {body: `[`}})
	if _, err := p.client().ListTree(ctx, "proj", "repo", "main"); err == nil {
		t.Fatal("malformed: no error")
	}
}

func TestScanRepoAdapterDelegates(t *testing.T) {
	p := newPeer(t, map[string]reply{
		"GET /git/p/r/tree/main":                   {header: map[string]string{"Git-Commit-Sha": "h"}, body: `{"entries":[{"path":"a","type":"blob"}]}`},
		"GET /git/p/r/blob/main/a":                 {body: "content"},
		"GET /githost/api/repositories/r/contains": {body: `{"contains":true}`},
	})
	var a scan.RepoReader = ScanRepoAdapter{C: p.client()}
	if h, err := a.HeadSha(ctx, "p", "r", "main"); err != nil || h != "h" {
		t.Errorf("HeadSha = %q, %v", h, err)
	}
	if es, err := a.ListTree(ctx, "p", "r", "main"); err != nil || len(es) != 1 || es[0].Path != "a" {
		t.Errorf("ListTree = %+v, %v", es, err)
	}
	if s, ok, err := a.ReadBlob(ctx, "p", "r", "main", "a"); err != nil || !ok || s != "content" {
		t.Errorf("ReadBlob = %q %v %v", s, ok, err)
	}
	if ok, err := a.(ScanRepoAdapter).Contains(ctx, "p", "r", "c", "h"); err != nil || !ok {
		t.Errorf("Contains = %v, %v", ok, err)
	}
}

func TestListRepositories(t *testing.T) {
	const route = "GET /githost/api/repository-records"
	p := newPeer(t, map[string]reply{route: {body: `{"repositories":[
		{"id":" id-1 ","name":" qits-ci-service ","projectSlug":" qits-slug ","archetype":" SERVICE ","mainBranch":" trunk ","declared":false,"archived":true},
		{"id":"id-2","name":"lib","projectId":"other","projectSlug":null},
		{"id":"id-3","name":"  ","projectSlug":"qits"},
		{"id":"id-4","name":"orphan"}
	]}`}})
	got, err := p.client().ListRepositories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []scan.CatalogEntry{
		{Name: "qits-ci-service", ProjectSlug: "qits-slug", CatalogID: "id-1", Archetype: "SERVICE", MainBranch: "trunk", Declared: false, Archived: true},
		{Name: "lib", CatalogID: "id-2", MainBranch: "main", Declared: true},
		{ProjectSlug: "qits", CatalogID: "id-3", MainBranch: "main", Declared: true},
		{Name: "orphan", CatalogID: "id-4", MainBranch: "main", Declared: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("catalog = %+v", got)
	}
	for _, rep := range []reply{{status: 500}, {body: `{}`}, {body: `nope`}} {
		p := newPeer(t, map[string]reply{route: rep})
		if _, err := p.client().ListRepositories(ctx); err == nil {
			t.Errorf("%+v: no error", rep)
		}
	}
}

func TestContainsTransportAndEmptyArguments(t *testing.T) {
	p := newPeer(t, nil)
	for _, args := range [][4]string{{"p", "r", " ", "b"}, {"p", "r", "a", ""}, {" ", "r", "a", "b"}, {"p", "", "a", "b"}} {
		if _, err := p.client().Contains(ctx, args[0], args[1], args[2], args[3]); err == nil {
			t.Errorf("Contains%v: no error", args)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.got) != 0 {
		t.Errorf("asked githost %d times about nothing", len(p.got))
	}
}

// --- qits-artifacts sboms --------------------------------------------------------

func TestFetchSbom(t *testing.T) {
	cases := []struct {
		name, typ, art string
		route          string
		rep            reply
		want           sbom.Outcome
	}{
		{"found", "Maven", "g:a", "GET /artifacts/sboms/maven/g:a/-/1.0", reply{body: `{"bomFormat":"CycloneDX"}`}, sbom.OutcomeFound},
		{"go prefix stripped", "go", "qits.wohlben.eu/qits-x-golib", "GET /artifacts/sboms/go/qits-x-golib/-/1.0", reply{body: `{}`}, sbom.OutcomeFound},
		{"missing", "npm", "x", "GET /artifacts/sboms/npm/x/-/1.0", reply{status: 404}, sbom.OutcomeMissing},
		{"server error", "docker", "x", "GET /artifacts/sboms/docker/x/-/1.0", reply{status: 500}, sbom.OutcomeUnreachable},
		{"not json", "daemon", "x", "GET /artifacts/sboms/daemon/x/-/1.0", reply{body: `null`}, sbom.OutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeer(t, map[string]reply{tc.route: tc.rep})
			c := p.client()
			c.Cfg.InternalGoPrefixes = []string{"qits.wohlben.eu"}
			a := c.FetchSbom(ctx, tc.typ, tc.art, " 1.0 ")
			if a.Outcome != tc.want {
				t.Fatalf("answer = %+v (%s)", a, a.Reason)
			}
			if tc.want == sbom.OutcomeFound && string(a.Body) != tc.rep.body {
				t.Fatalf("body = %q", a.Body)
			}
			if tc.want == sbom.OutcomeUnreachable && a.Reason != "HTTP 500" {
				t.Fatalf("reason = %q", a.Reason)
			}
		})
	}
	// A type the sbom route does not key is refused without a call.
	if a := (&Client{Cfg: config.Config{ArtifactsURL: "http://unused"}}).FetchSbom(ctx, "gitlink", "x", "1"); a.Outcome != sbom.OutcomeFailed {
		t.Fatalf("gitlink: %+v", a)
	}
}

// --- registries ------------------------------------------------------------------

func TestLookupLatestPerEcosystem(t *testing.T) {
	p := newPeer(t, map[string]reply{
		"GET /central/org/example/lib/maven-metadata.xml": {body: `<metadata><versioning><versions><version>1.0</version><version>1.10</version><version>1.2</version></versions></versioning></metadata>`},
		"GET /maven/eu/wohlben/lib/maven-metadata.xml":    {body: `<metadata><versioning><versions><version>2026.1210.1</version></versions></versioning></metadata>`},
		"GET /npmjs/@scope%2Fpkg":                         {body: `{"versions":{"1.0.0":{},"2.0.0":{},"1.5.0":{}}}`},
		"GET /npm/@qits%2Fui":                             {body: `{"versions":{"2026.1.1":{}}}`},
		"GET /v2/qits/image/tags/list":                    {body: `{"tags":["1.0.0","1.2.0"]}`},
		"GET /v2/hub/library/alpine/tags/list":            {body: `{"tags":["3.19","3.20","latest"]}`},
		"GET /v2/hub/moby/buildkit/tags/list":             {body: `{"tags":["v0.12.0","v0.13.1"]}`},
		"GET /v2/hub/library/postgres/tags/list":          {body: `{"tags":["15.2","16.1"]}`},
		"GET /golang/example.com/mod/@v/list":             {body: "v1.0.0\n\nv1.3.0\n"},
	})
	c := p.client()
	for _, tc := range []struct{ eco, kind, name, want, src string }{
		{version.EcosystemMaven, "EXTERNAL", "org.example:lib", "1.10", "/central/org/example/lib/maven-metadata.xml"},
		{version.EcosystemMaven, "INTERNAL", "eu.wohlben:lib", "2026.1210.1", "/maven/eu/wohlben/lib/maven-metadata.xml"},
		{version.EcosystemNPM, "EXTERNAL", "@scope/pkg", "2.0.0", "/npmjs/@scope%2Fpkg"},
		{version.EcosystemNPM, "internal", "@qits/ui", "2026.1.1", "/npm/@qits%2Fui"},
		{version.EcosystemDocker, "EXTERNAL", "qits/image", "1.2.0", "/v2/qits/image/tags/list"},
		{version.EcosystemDocker, "EXTERNAL", "alpine", "3.20", "/v2/hub/library/alpine/tags/list"},
		{version.EcosystemDocker, "EXTERNAL", "moby/buildkit", "v0.13.1", "/v2/hub/moby/buildkit/tags/list"},
		{version.EcosystemDocker, "EXTERNAL", "hub/library/postgres", "16.1", "/v2/hub/library/postgres/tags/list"},
		{version.EcosystemGo, "EXTERNAL", "example.com/mod", "v1.3.0", "/golang/example.com/mod/@v/list"},
	} {
		// Docker ranks by the shape of the pin; the expected latest is of the same shape.
		got, src, err := c.LookupLatest(ctx, tc.eco, tc.kind, tc.name, version.DockerVariant(tc.want))
		if err != nil || got != tc.want || src != p.srv.URL+tc.src {
			t.Errorf("LookupLatest(%s %s) = %q %q %v, want %q", tc.eco, tc.name, got, src, err, tc.want)
		}
	}
}

// A Docker latest is ranked only among the tags of the shape asked for, and
// an image with no tag of it answers no latest rather than another shape's; the
// shape means nothing to the other ecosystems (qits-4344, qits-4361).
func TestLookupLatestDockerVariant(t *testing.T) {
	p := newPeer(t, map[string]reply{
		"GET /v2/hub/moby/buildkit/tags/list":             {body: `{"tags":["v0.32.0","v0.33.0","v0.33.0-rootless","v0.32.0-rootless"]}`},
		"GET /v2/hub/library/maven/tags/list":             {body: `{"tags":["3.9-eclipse-temurin-25","3.9-eclipse-temurin-25-alpine","3.9.12-eclipse-temurin-25","3.9-eclipse-temurin-21"]}`},
		"GET /v2/hub/library/alpine/tags/list":            {body: `{"tags":["3.21","3.22","3.22.2","3.23","20261128","20250101","edge","latest"]}`},
		"GET /central/org/example/lib/maven-metadata.xml": {body: `<metadata><versioning><versions><version>1.0</version><version>1.10</version></versions></versioning></metadata>`},
		"GET /npmjs/@scope%2Fpkg":                         {body: `{"versions":{"1.0.0":{},"2.0.0":{}}}`},
		"GET /golang/example.com/mod/@v/list":             {body: "v1.0.0\nv1.3.0\n"},
	})
	c := p.client()
	for _, tc := range []struct{ eco, name, variant, want, src string }{
		{version.EcosystemDocker, "moby/buildkit", version.DockerVariant("v0.30.0"), "v0.33.0", "/v2/hub/moby/buildkit/tags/list"},
		{version.EcosystemDocker, "moby/buildkit", version.DockerVariant("v0.30.0-rootless"), "v0.33.0-rootless", "/v2/hub/moby/buildkit/tags/list"},
		{version.EcosystemDocker, "maven", version.DockerVariant("3.9-eclipse-temurin-25"), "3.9-eclipse-temurin-25", "/v2/hub/library/maven/tags/list"},
		{version.EcosystemDocker, "maven", version.DockerVariant("3.9"), "", "/v2/hub/library/maven/tags/list"},
		{version.EcosystemDocker, "alpine", version.DockerVariant("3.22"), "3.23", "/v2/hub/library/alpine/tags/list"},
		{version.EcosystemDocker, "alpine", version.DockerVariant("20250101"), "20261128", "/v2/hub/library/alpine/tags/list"},
		{version.EcosystemMaven, "org.example:lib", "-alpine", "1.10", "/central/org/example/lib/maven-metadata.xml"},
		{version.EcosystemNPM, "@scope/pkg", "-alpine", "2.0.0", "/npmjs/@scope%2Fpkg"},
		{version.EcosystemGo, "example.com/mod", "-alpine", "v1.3.0", "/golang/example.com/mod/@v/list"},
	} {
		got, src, err := c.LookupLatest(ctx, tc.eco, "EXTERNAL", tc.name, tc.variant)
		if err != nil || got != tc.want || src != p.srv.URL+tc.src {
			t.Errorf("LookupLatest(%s %s %q) = %q %q %v, want %q", tc.eco, tc.name, tc.variant, got, src, err, tc.want)
		}
	}
}

func TestLookupLatestNothingKnown(t *testing.T) {
	p := newPeer(t, map[string]reply{
		"GET /central/a/b/maven-metadata.xml": {status: 404},
		"GET /npmjs/x":                        {status: 404},
		"GET /v2/hub/library/x/tags/list":     {status: 404},
		"GET /golang/example.com/x/@v/list":   {status: 404},
		"GET /central/a/c/maven-metadata.xml": {body: `<metadata/>`},
	})
	c := p.client()
	for _, q := range [][2]string{{"maven", "a:b"}, {"npm", "x"}, {"docker", "x"}, {"go", "example.com/x"}, {"maven", "a:c"}, {"gitlink", "x"}} {
		got, _, err := c.LookupLatest(ctx, q[0], "EXTERNAL", q[1], "")
		if err != nil || got != "" {
			t.Errorf("LookupLatest(%v) = %q, %v; want nothing", q, got, err)
		}
	}
}

func TestLookupLatestRegistryFailures(t *testing.T) {
	routes := map[string]reply{
		"GET /central/a/b/maven-metadata.xml": {status: 500},
		"GET /npmjs/x":                        {status: 500},
		"GET /v2/x/tags/list":                 {status: 500},
		"GET /golang/example.com/x/@v/list":   {status: 500},
		"GET /central/a/m/maven-metadata.xml": {body: `<metadata><versioning>`},
		"GET /npmjs/m":                        {body: `{`},
		"GET /v2/m/tags/list":                 {body: `{`},
	}
	c := newPeer(t, routes).client()
	for _, q := range [][2]string{
		{"maven", "a:b"}, {"npm", "x"}, {"docker", "x"}, {"go", "example.com/x"},
		{"maven", "a:m"}, {"npm", "m"}, {"docker", "m"},
		{"maven", "no-colon"},
	} {
		if _, _, err := c.LookupLatest(ctx, q[0], "EXTERNAL", q[1], ""); err == nil {
			t.Errorf("LookupLatest(%v): no error", q)
		}
	}
}

func TestPresentVersionsNonGoKeepsSpelling(t *testing.T) {
	p := newPeer(t, map[string]reply{"GET /v2/qits/img/tags/list": {body: `{"tags":["v0.20261211.183404"]}`}})
	got, err := p.client().PresentVersions(ctx, "docker", "qits/img")
	if err != nil || len(got) != 1 || !got["v0.20261211.183404"] {
		t.Fatalf("PresentVersions = %v, %v", got, err)
	}
}

// --- qits-projects ---------------------------------------------------------------

func TestTicketGet(t *testing.T) {
	const route = "GET /projects/api/work/qits-1"
	p := newPeer(t, map[string]reply{route: {body: `{"qualifiedId":"qits-1","status":"REPORTED","ticketType":"MAINTENANCE"}`}})
	got, err := p.client().Get(ctx, "qits-1")
	if err != nil || !got.Exists || got.Status != "REPORTED" || got.TicketType != "MAINTENANCE" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	p = newPeer(t, map[string]reply{route: {status: 404}})
	if got, err := p.client().Get(ctx, "qits-1"); err != nil || got.Exists {
		t.Fatalf("404: %+v, %v", got, err)
	}
	p = newPeer(t, map[string]reply{route: {status: 500}})
	if _, err := p.client().Get(ctx, "qits-1"); err == nil {
		t.Fatal("500: no error")
	}
	p = newPeer(t, map[string]reply{route: {body: `{`}})
	if _, err := p.client().Get(ctx, "qits-1"); err == nil {
		t.Fatal("malformed: no error")
	}
}

func TestTicketCreate(t *testing.T) {
	const route = "POST /projects/api/work"
	// The createWork interaction of the projects pact.
	p := newPeer(t, map[string]reply{route: {status: 201, body: `{"qualifiedId":"contract-00000001-1","status":"REPORTED"}`}})
	got, err := p.client().Create(ctx, "proj-1", "title", "impetus", "description")
	if err != nil || got.QualifiedID != "contract-00000001-1" ||
		got.Status != "REPORTED" || got.TicketType != "MAINTENANCE" || !got.Exists {
		t.Fatalf("Create = %+v, %v", got, err)
	}
	req := p.last(t)
	var body map[string]string
	if err := json.Unmarshal(req.body, &body); err != nil {
		t.Fatal(err)
	}
	if body["archetype"] != "TICKET" || body["project"] != "proj-1" || body["ticketType"] != "MAINTENANCE" ||
		body["title"] != "title" || body["impetus"] != "impetus" || body["description"] != "description" {
		t.Fatalf("body = %v", body)
	}
	if ct := req.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	for _, rep := range []reply{{status: 403}, {body: `{`}, {status: 201, body: `{"id":"00000000-0000-4000-8000-000000000002","qualifiedId":null}`}} {
		p := newPeer(t, map[string]reply{route: rep})
		if _, err := p.client().Create(ctx, "p", "t", "i", "d"); err == nil {
			t.Errorf("%+v: no error", rep)
		}
	}
}

func TestTicketCommentAndDrop(t *testing.T) {
	p := newPeer(t, map[string]reply{
		"POST /projects/api/work/contract-00000001-1/comments": {},
		"POST /projects/api/work/contract-00000001-1/status":   {},
	})
	c := p.client()
	if err := c.Comment(ctx, "contract-00000001-1", "hello"); err != nil {
		t.Fatal(err)
	}
	if b := string(p.last(t).body); b != `{"body":"hello"}` {
		t.Errorf("comment body = %s", b)
	}
	if err := c.Drop(ctx, "contract-00000001-1"); err != nil {
		t.Fatal(err)
	}
	var drop map[string]string
	_ = json.Unmarshal(p.last(t).body, &drop)
	if drop["target"] != "DROPPED" || drop["outcome"] != "OBSOLETE" {
		t.Errorf("drop body = %v", drop)
	}
	// Unrouted answers 418: both report the status.
	if err := c.Comment(ctx, "other", "x"); err == nil || !strings.Contains(err.Error(), "418") {
		t.Errorf("Comment non-2xx: %v", err)
	}
	if err := c.Drop(ctx, "other"); err == nil || !strings.Contains(err.Error(), "418") {
		t.Errorf("Drop non-2xx: %v", err)
	}
}

// --- qits-system -----------------------------------------------------------------

func TestRunnerVersions(t *testing.T) {
	cases := []struct {
		name    string
		rep     reply
		want    map[string][]string
		wantErr string
	}{
		{"running, pinned and the service pin", reply{body: `{"generatedAt":"2026-12-23T00:00:00Z","pins":[
			{"image":"qits/qits-system-runner","version":"2026.1222.1","targets":[{"name":"a","reason":"RUNNING"}]},
			{"image":"qits/qits-system-runner","version":"2026.1223.1","targets":[],"service":true},
			{"image":"qits/qits-system-runner-go","version":"2026.1223.2","targets":[{"name":"b","reason":"PINNED"},{"name":"b","reason":"RUNNING"}]}]}`},
			map[string][]string{"qits/qits-system-runner": {"2026.1222.1", "2026.1223.1"}, "qits/qits-system-runner-go": {"2026.1223.2"}}, ""},
		{"no targets", reply{body: `{"pins":[]}`}, map[string][]string{}, ""},
		{"non-2xx", reply{status: 403}, nil, "qits-system answered 403"},
		{"malformed", reply{body: `nope`}, nil, "no 'pins' array"},
		{"no pins", reply{body: `{}`}, nil, "no 'pins' array"},
		{"pin without version", reply{body: `{"pins":[{"image":"qits/qits-system-runner"}]}`}, nil, "no image or no version"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newPeer(t, map[string]reply{"GET /system/api/pins": tc.rep}).client().RunnerVersions(ctx)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v (%v), want %v", got, err, tc.want)
			}
		})
	}
	if _, err := (&Client{}).RunnerVersions(ctx); err == nil {
		t.Error("no qits-system URL: no error")
	}
}

// The nodes control service answers in the form of qits-system.
func TestNodeAgentVersions(t *testing.T) {
	const route = "GET /nodes/api/pins"
	got, err := newPeer(t, map[string]reply{route: {body: `{"generatedAt":"2026-12-24T00:00:00Z","pins":[
		{"image":"qits/nodes-control","version":"2026.1224.93000","targets":[{"name":"laptop","reason":"RUNNING"}]}]}`}}).client().NodeAgentVersions(ctx)
	if err != nil || !reflect.DeepEqual(got, map[string][]string{"qits/nodes-control": {"2026.1224.93000"}}) {
		t.Fatalf("got %v (%v)", got, err)
	}
	if _, err := newPeer(t, map[string]reply{route: {status: 502}}).client().NodeAgentVersions(ctx); err == nil ||
		!strings.Contains(err.Error(), "the nodes control service answered 502") {
		t.Errorf("err = %v", err)
	}
	if _, err := (&Client{}).NodeAgentVersions(ctx); err == nil {
		t.Error("no URL: no error")
	}
}

// --- qits-release ----------------------------------------------------------------

// The room for bumps is qits-release's answer; what is no readable one counts as
// busy, a 404 of a version before the read too (qits-5764, qits-6127).
func TestReadCIRoom(t *testing.T) {
	const route = "GET /release/api/nodes"
	for _, tc := range []struct {
		name string
		rep  reply
		want bump.CIRoomReading
	}{
		{"nodes of both homes", reply{body: `{"waiting":1,"typicalMb":4000,"beginMb":2048,"nodes":[
			{"node":"laptop","home":"NODES_CONTROL","takesRequests":true,"reason":null,"detail":null,"running":1,"waiting":0,"atMost":3,"fits":2,"freeMb":8000},
			{"node":"ws-proof","home":"NODES_CONTROL","takesRequests":false,"reason":"BUSY","detail":"x","running":2,"waiting":1,"atMost":4,"fits":0,"freeMb":0}]}`},
			bump.CIRoomReading{Readable: true, TypicalMB: 4000, BeginMB: 2048, Targets: []bump.TargetInfo{
				{Name: "laptop", TakesRequests: true, AtMost: 3, Fits: 2, Running: 1, FreeMB: 8000},
				{Name: "ws-proof", TakesRequests: false, Reason: "BUSY", AtMost: 4, Running: 2, FreeMB: 0}}}},
		{"no node", reply{body: `{"waiting":0,"typicalMb":4000,"beginMb":2048,"nodes":[]}`}, bump.CIRoomReading{Readable: true, TypicalMB: 4000, BeginMB: 2048}},
		{"unreadable there", reply{status: 503}, bump.CIRoomReading{Error: "qits-release answered 503"}},
		{"an older qits-release", reply{status: 404}, bump.CIRoomReading{Error: "qits-release answered 404"}},
		{"malformed", reply{body: `nope`}, bump.CIRoomReading{Error: "qits-release's nodes did not parse"}},
		{"no list", reply{body: `{}`}, bump.CIRoomReading{Error: "qits-release's nodes did not parse"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newPeer(t, map[string]reply{route: tc.rep}).client().ReadCIRoom(ctx)
			if got.Readable != tc.want.Readable || got.TypicalMB != tc.want.TypicalMB || got.BeginMB != tc.want.BeginMB ||
				!strings.HasPrefix(got.Error, tc.want.Error) || !slices.Equal(got.Targets, tc.want.Targets) {
				t.Fatalf("reading = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestReadBuildMemory(t *testing.T) {
	const route = "GET /release/api/build-memory"
	if got := (&Client{}).ReadBuildMemory(ctx); got.Readable || !strings.Contains(got.Error, "not configured") {
		t.Fatalf("not configured: %+v", got)
	}
	for _, tc := range []struct {
		name string
		rep  reply
		want bump.BuildMemoryReading
	}{
		{"learned repositories", reply{body: `{"typicalMb":4000,"repositories":[{"repoId":"r1","memoryMb":2560},{"repoId":"r2","memoryMb":6144},{"repoId":"zero","memoryMb":0}]}`},
			bump.BuildMemoryReading{Readable: true, TypicalMB: 4000, ByRepoID: map[string]int{"r1": 2560, "r2": 6144}}},
		{"empty list", reply{body: `{"typicalMb":4000,"repositories":[]}`},
			bump.BuildMemoryReading{Readable: true, TypicalMB: 4000, ByRepoID: map[string]int{}}},
		{"unreadable there", reply{status: 503}, bump.BuildMemoryReading{Error: "qits-release answered 503"}},
		{"malformed", reply{body: `nope`}, bump.BuildMemoryReading{Error: "qits-release's build memory did not parse"}},
		{"no list", reply{body: `{}`}, bump.BuildMemoryReading{Error: "qits-release's build memory did not parse"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newPeer(t, map[string]reply{route: tc.rep}).client().ReadBuildMemory(ctx)
			if got.Readable != tc.want.Readable || got.TypicalMB != tc.want.TypicalMB ||
				!strings.HasPrefix(got.Error, tc.want.Error) || !maps.Equal(got.ByRepoID, tc.want.ByRepoID) {
				t.Fatalf("reading = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestListRequests(t *testing.T) {
	const route = "GET /release/api/repositories/repo-1/release-requests"
	rows := `[
		{"qualifiedId":"a","state":"pending","placed":true,"createdAt":"2026-12-27T16:10:41.433450Z"},
		{"qualifiedId":"b","state":"FOLDED"},{"qualifiedId":"c","state":"READY"},{"qualifiedId":"d","state":"CONFLICTED"},{"qualifiedId":"e","state":"REJECTED"},
		{"qualifiedId":"f","state":"RELEASED"},
		{"qualifiedId":"g","state":"RELEASED","publishStatus":"failed"},
		{"qualifiedId":"h","state":"RELEASED","deployStatus":"FAILED"},
		{"qualifiedId":"i","state":"WITHDRAWN"}
	]`
	want := map[string][2]bool{ // id -> {open, inFlight}
		"a": {true, false}, "b": {true, false}, "c": {true, false}, "d": {true, false}, "e": {true, false},
		"f": {false, true}, "g": {false, false}, "h": {false, false}, "i": {false, false},
	}
	for _, body := range []string{rows, `{"requests":` + rows + `}`} {
		got := newPeer(t, map[string]reply{route: {body: body}}).client().ListRequests(ctx, "repo-1")
		if !got.Readable || len(got.Requests) != len(want) {
			t.Fatalf("listing = %+v", got)
		}
		for _, r := range got.Requests {
			if w := want[r.ID]; r.Open != w[0] || r.InFlight != w[1] || r.State != strings.ToUpper(r.State) {
				t.Errorf("%s = %+v, want open %v inFlight %v", r.ID, r, w[0], w[1])
			}
		}
		if !got.Requests[0].Placed || got.Requests[0].State != "PENDING" || got.Requests[0].OpenedAt.Unix() != 1798387841 {
			t.Errorf("first = %+v", got.Requests[0])
		}
	}
	for _, rep := range []reply{{status: 500}, {body: `nope`}} {
		if got := newPeer(t, map[string]reply{route: rep}).client().ListRequests(ctx, "repo-1"); got.Readable {
			t.Errorf("%+v: readable", rep)
		}
	}
}

func TestProjectRequests(t *testing.T) {
	const route = "GET /release/api/projects/qits/release-requests"
	got, err := newPeer(t, map[string]reply{route: {body: `{"requests":[
		{"qualifiedId":"a-rr-1","repoName":"a","state":"FOLDED","mergedSha":"beef"},
		{"qualifiedId":"b-rr-1","repoName":null,"state":"PENDING","mergedSha":null}]}`}}).client().ProjectRequests(ctx, "qits")
	want := []inventory.ReleaseRequest{
		{QualifiedID: "a-rr-1", Repository: "a", State: "FOLDED", MergedSha: "beef"}, {QualifiedID: "b-rr-1", State: "PENDING"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%+v, %v", got, err)
	}
	for _, rep := range []reply{{status: 500}, {body: `nope`}, {body: `{}`}} {
		if got, err := newPeer(t, map[string]reply{route: rep}).client().ProjectRequests(ctx, "qits"); err == nil {
			t.Errorf("%+v reads %+v", rep, got)
		}
	}
	if _, err := (&Client{HTTP: http.DefaultClient}).ProjectRequests(ctx, "qits"); err == nil {
		t.Error("no URL: want an error")
	}
	down := newPeer(t, nil)
	down.srv.Close()
	if _, err := down.client().ProjectRequests(ctx, "qits"); err == nil {
		t.Error("unreachable: want an error")
	}
}

func TestAskReleaseStatuses(t *testing.T) {
	const route = "POST /release/api/repositories/repo-1/release-requests"
	for _, tc := range []struct {
		status        int
		body, outcome string
		msg           string
	}{
		{500, "", "RETRY", "HTTP 500"},
		{429, "", "RETRY", "HTTP 429"},
		{409, " busy \n", "REFUSED", "HTTP 409: busy"},
		{201, `not json`, "REQUESTED", ""},
	} {
		got := newPeer(t, map[string]reply{route: {status: tc.status, body: tc.body}}).client().AskBump(ctx, "repo-1", "main", change)
		if got.Outcome != tc.outcome || got.Message != tc.msg || got.RequestID != "" {
			t.Errorf("HTTP %d: %+v", tc.status, got)
		}
	}
}

func TestAskMemoryLimitPactAndPlainAnswers(t *testing.T) {
	// The rerunReleaseRequestAutomation interaction of the release pact: 202, no body.
	const route = "POST /release/api/repositories/00000000-0000-4000-8000-000000000002/release-requests/00000000-0000-4000-8000-000000000011/automations/memory-limit/runs"
	got := newPeer(t, map[string]reply{route: {status: 202}}).client().
		AskMemoryLimit(ctx, "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000011")
	if got.Status != 202 || got.Message != "" {
		t.Fatalf("pact: %+v", got)
	}
	// A plain-text refusal is carried as the message, trimmed.
	got = newPeer(t, map[string]reply{route: {status: 409, body: " not now \n"}}).client().
		AskMemoryLimit(ctx, "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000011")
	if got.Status != 409 || got.Message != "not now" {
		t.Fatalf("plain: %+v", got)
	}
}

// --- qits-observability ----------------------------------------------------------

func TestMemoryReportPactAndFailures(t *testing.T) {
	const route = "GET /observability/api/memory"
	// The getMemoryReport interaction of the observability pact, trimmed to its shape.
	pact := `{"days":10,"from":"2025-12-23","until":"2026-01-01","services":[{"service":" qits-example ","peakBytes":260000000,"oomKills":1,"limitHits":7,
		"versions":[{"version":"2026.101.1","firstDay":"2026-01-01","lastDay":"2026-01-01","limitHits":3,"firstSeenAt":"not-a-time"}],
		"daily":[{"day":"2025-12-30","limitHits":3,"oomKills":0,"peakBytes":200000000}]}]}`
	rep, err := newPeer(t, map[string]reply{route: {body: pact}}).client().MemoryReport(ctx, 11)
	if err != nil {
		t.Fatal(err)
	}
	s := rep.Service("qits-example")
	if rep.Days != 10 || s == nil || *s.PeakBytes != 260000000 || s.OOMKills != 1 || s.LimitHits != 7 ||
		len(s.Versions) != 1 || s.Versions[0].FirstSeenAt != nil || s.Versions[0].LimitHits != 3 ||
		len(s.Days) != 1 || *s.Days[0].PeakBytes != 200000000 {
		t.Fatalf("report = %+v / %+v", rep, s)
	}

	for name, body := range map[string]string{
		"malformed":     `{`,
		"no services":   `{"from":"2025-12-23","until":"2026-01-01"}`,
		"bad from":      `{"from":"x","until":"2026-01-01","services":[]}`,
		"bad until":     `{"from":"2025-12-23","until":"x","services":[]}`,
		"bad firstDay":  `{"from":"2025-12-23","until":"2026-01-01","services":[{"service":"s","versions":[{"version":"v","firstDay":"x","lastDay":"2026-01-01"}]}]}`,
		"bad lastDay":   `{"from":"2025-12-23","until":"2026-01-01","services":[{"service":"s","versions":[{"version":"v","firstDay":"2026-01-01","lastDay":"x"}]}]}`,
		"bad daily day": `{"from":"2025-12-23","until":"2026-01-01","services":[{"service":"s","daily":[{"day":"x"}]}]}`,
	} {
		if _, err := newPeer(t, map[string]reply{route: {body: body}}).client().MemoryReport(ctx, 1); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := newPeer(t, map[string]reply{route: {status: 500}}).client().MemoryReport(ctx, 1); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("500: %v", err)
	}
}

func TestOCIRegistryPath(t *testing.T) {
	for in, want := range map[string]string{
		"alpine":               "hub/library/alpine",
		"moby/buildkit":        "hub/moby/buildkit",
		"qits/x":               "qits/x",
		"hub/library/postgres": "hub/library/postgres",
		"quay/quarkus/img":     "quay/quarkus/img",
		"redhat/ubi9":          "redhat/ubi9",
	} {
		if got := ociRegistryPath(in); got != want {
			t.Errorf("ociRegistryPath(%q) = %q, want %q", in, got, want)
		}
	}
}

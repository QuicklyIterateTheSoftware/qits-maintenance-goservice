package testkit

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/peers"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// Idp is a fake qits-idp signing RS256 tokens for contract and integration tests.
type Idp struct {
	URL string
	key *rsa.PrivateKey
	srv *httptest.Server
}

// NewIdp starts a fake qits-idp for the duration of t.
func NewIdp(t testing.TB) *Idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &Idp{key: key}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.srv = srv
	idp.URL = srv.URL + "/idp"
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   idp.URL,
			"jwks_uri": idp.URL + "/jwks",
		})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{
				"kty": "RSA",
				"kid": "k1",
				"use": "sig",
				"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}},
		})
	})
	return idp
}

// Validator returns an auth.Validator trusting this fake IDP.
func (i *Idp) Validator() *auth.Validator { return &auth.Validator{IdpURL: i.URL} }

// Mint signs a JWT holding roles.
func (i *Idp) Mint(t testing.TB, roles ...string) string {
	t.Helper()
	c := jwt.MapClaims{
		"iss":    i.URL,
		"aud":    auth.Audience,
		"sub":    "test-subject",
		"exp":    time.Now().Add(time.Hour).Unix(),
		"iat":    time.Now().Unix(),
		"groups": roles,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ScriptedResponse is a canned answer returned by FakePeers.
type ScriptedResponse struct {
	Status      int
	ContentType string
	Body        []byte
	Headers     map[string]string
}

// FakePeers is a thread-safe scriptable HTTP peer server (deployments, maven registry,
// release, system, projects, githost, artifacts).
type FakePeers struct {
	URL string
	srv *httptest.Server

	mu     sync.RWMutex
	routes map[string]ScriptedResponse
}

var projectRequests = regexp.MustCompile(`^/release/api/projects/[^/]+/release-requests$`)

// NewFakePeers starts a FakePeers server for t.
func NewFakePeers(t testing.TB) *FakePeers {
	t.Helper()
	fp := &FakePeers{routes: make(map[string]ScriptedResponse)}
	fp.Reset()
	srv := httptest.NewServer(http.HandlerFunc(fp.serve))
	t.Cleanup(srv.Close)
	fp.srv = srv
	fp.URL = srv.URL
	return fp
}

func (f *FakePeers) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.RLock()
	full := r.URL.Path
	if r.URL.RawQuery != "" {
		full += "?" + r.URL.RawQuery
	}
	resp, ok := f.routes[full]
	if !ok {
		resp, ok = f.routes[r.URL.Path]
	}
	f.mu.RUnlock()
	if !ok && projectRequests.MatchString(r.URL.Path) {
		// The keep-set asks for every project a test seeds: none has an open request.
		resp, ok = ScriptedResponse{ContentType: "application/json", Body: []byte(`{"requests":[]}`)}, true
	}
	if !ok {
		http.Error(w, "unscripted peer path: "+full, http.StatusNotFound)
		return
	}
	for k, v := range resp.Headers {
		w.Header().Set(k, v)
	}
	if resp.ContentType != "" {
		w.Header().Set("Content-Type", resp.ContentType)
	}
	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(resp.Body)
}

// Answer scripts a 200 OK text/json answer for path.
func (f *FakePeers) Answer(path, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[path] = ScriptedResponse{
		Status:      http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(body),
	}
}

// AnswerBytes scripts a 200 OK binary answer for path.
func (f *FakePeers) AnswerBytes(path string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[path] = ScriptedResponse{
		Status:      http.StatusOK,
		ContentType: "application/octet-stream",
		Body:        append([]byte(nil), body...),
	}
}

// Reset clears all scripted peer responses and restores Java FakePeers defaults.
func (f *FakePeers) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes = map[string]ScriptedResponse{
		"/deployments/api/pins": {
			Status:      http.StatusOK,
			ContentType: "application/json",
			Body:        []byte(`{"pins":[]}`),
		},
		"/system/api/pins": {
			Status:      http.StatusOK,
			ContentType: "application/json",
			Body:        []byte(`{"pins":[]}`),
		},
		"/nodes/api/pins": {
			Status:      http.StatusOK,
			ContentType: "application/json",
			Body:        []byte(`{"pins":[]}`),
		},
	}
}

// WorkQueue tracks background scan/ingest tasks so tests can wait for them to drain.
type WorkQueue struct {
	ctx context.Context
	wg  sync.WaitGroup
}

// Submit runs fn asynchronously while tracking it in wg.
func (w *WorkQueue) Submit(_ string, fn func(context.Context)) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		fn(w.ctx)
	}()
}

// AwaitIdle blocks until all submitted background tasks complete.
func (w *WorkQueue) AwaitIdle() {
	w.wg.Wait()
}

// MemoryLimitNow is the clock of the memory-limit decisions in tests: noon on
// the last day of the memory report the fake qits-observability answers.
var MemoryLimitNow = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// Env is a fully wired qits-maintenance-goservice instance for contract & integration tests.
type Env struct {
	Pool          *db.Pool
	Q             *store.Queries
	Idp           *Idp
	Peers         *FakePeers
	Work          *WorkQueue
	Graph         graph.Service
	Reads         reads.Service
	Adoption      adoption.Service
	Inventory     inventory.Service
	DeployedPacts *deployedpacts.Service
	Sbom          sbom.Service
	SbomCheck     *sbomcheck.Service
	Scan          scan.Service
	Bumps         *bump.Dispatcher
	MemoryLimits  memlimit.Service
	Server        *httptest.Server
	URL           string
}

// Start boots a migrated DB, fake IDP, fake peers, and the full HTTP server.
func Start(t *testing.T) *Env {
	t.Helper()
	pool := OpenDB(t)
	idp := NewIdp(t)
	fp := NewFakePeers(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	wq := &WorkQueue{ctx: ctx}
	log := slog.Default()

	cfg := config.Config{
		Environment:           "dev",
		TimeZone:              "UTC",
		CallTimeout:           10 * time.Second,
		ProjectsURL:           fp.URL,
		ReleaseURL:            fp.URL,
		GithostURL:            fp.URL,
		DeploymentsURL:        fp.URL,
		SystemURL:             fp.URL,
		NodesURL:              fp.URL,
		ArtifactsURL:          fp.URL,
		ObservabilityURL:      fp.URL,
		MavenRegistryURL:      fp.URL,
		NPMRegistryURL:        fp.URL,
		OCIRegistryURL:        fp.URL,
		GoRegistryURL:         fp.URL,
		GoMirrorURL:           fp.URL,
		MavenMirrorURL:        fp.URL,
		NPMMirrorURL:          fp.URL,
		InternalMavenGroups:   []string{"eu.wohlben.qits"},
		InternalNPMScopes:     []string{"@qits"},
		InternalImagePrefixes: []string{"qits/"},
		InternalGoPrefixes:    []string{"qits.wohlben.eu"},
		AdoptionLatestCache:   false,
		SbomCheckPendingGrace: 24 * time.Hour,
		SbomCheckFileTickets:  false,
		BumpEnabled:           true,
		BumpInternalAuto:      true,
		BumpReleaseStateTTL:   60 * time.Second,
		BumpRefusalTTL:        6 * time.Hour,
		BumpNothingFoundHold:  6 * time.Hour,
		BumpRetryAttempts:     5,
		BumpRetryBackoff:      30 * time.Second,
		BumpChangelogWait:     time.Hour,
		BumpPollInterval:      15 * time.Second,

		MemoryLimitNodeBytes:     16 << 30,
		MemoryLimitBudgetPercent: 60,
		MemoryLimitMaxBytes:      2048 << 20,
	}

	peerClient := &peers.Client{HTTP: &http.Client{Timeout: 10 * time.Second}, Cfg: cfg}
	queries := store.New(pool)

	graphSvc := graph.Service{Q: queries, Log: log}
	readsSvc := reads.Service{Q: queries}
	adoptionSvc := adoption.Service{
		Q:            queries,
		Graph:        graphSvc,
		CacheEnabled: false,
		Log:          log,
	}
	sbomSvc := sbom.Service{
		Q:              queries,
		Graph:          graphSvc,
		Fetcher:        peerClient,
		Submit:         wq.Submit,
		GoModulePrefix: "qits.wohlben.eu",
		Log:            log,
	}
	sbomCheckSvc := &sbomcheck.Service{
		Q:            queries,
		Ingest:       sbomSvc,
		Presence:     peerClient,
		Tickets:      peerClient,
		PendingGrace: cfg.SbomCheckPendingGrace,
		FileTickets:  false,
		Log:          log,
	}
	scanSvc := scan.Service{
		Q:          queries,
		Graph:      graphSvc,
		Catalog:    peerClient,
		GitHost:    peers.ScanRepoAdapter{C: peerClient},
		Registries: peerClient,
		Ownership: manifest.OwnershipRules{
			MavenGroups:   cfg.InternalMavenGroups,
			NPMScopes:     cfg.InternalNPMScopes,
			ImagePrefixes: cfg.InternalImagePrefixes,
			GoPrefixes:    cfg.InternalGoPrefixes,
		},
		Submit: wq.Submit,
		Log:    log,
	}
	deployedPactsSvc := &deployedpacts.Service{
		Q:        queries,
		Deployed: peerClient,
		Runners:  peerClient,
		Agents:   peerClient,
		Jars:     peerClient,
		GitHost:  peerClient,
		Log:      log,
	}
	inventorySvc := inventory.Service{
		Q:             queries,
		Graph:         graphSvc,
		Deployed:      peerClient,
		DeployedPacts: deployedPactsSvc,
		Folds:         inventory.NewOpenFolds(peerClient, scanSvc),
		Log:           log,
	}
	bumpDispatcher := &bump.Dispatcher{
		Q:           queries,
		Cfg:         cfg,
		CIRoom:      peerClient,
		BuildMemory: peerClient,
		Releases:    peerClient,
		Projects:    peerClient,
		Log:         log,
	}

	memoryLimits := memlimit.Service{
		Files:         queries,
		Reports:       peerClient,
		NodeBytes:     cfg.MemoryLimitNodeBytes,
		BudgetPercent: cfg.MemoryLimitBudgetPercent,
		MaxLimit:      cfg.MemoryLimitMaxBytes,
		Clock:         func() time.Time { return MemoryLimitNow },
	}

	h := server.New(server.Deps{
		Auth:          idp.Validator(),
		Graph:         graphSvc,
		Reads:         readsSvc,
		Adoption:      adoptionSvc,
		Inventory:     inventorySvc,
		DeployedPacts: deployedPactsSvc,
		Sbom:          sbomSvc,
		SbomCheck:     sbomCheckSvc,
		Scan:          scanSvc,
		Bumps:         bumpDispatcher,
		MemoryLimits:  memoryLimits,
		Projects:      peerClient,
		Probes:        &health.Registry{},
		Log:           log,
	})
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		wq.AwaitIdle()
		srv.Close()
	})

	return &Env{
		Pool:          pool,
		Q:             queries,
		Idp:           idp,
		Peers:         fp,
		Work:          wq,
		Graph:         graphSvc,
		Reads:         readsSvc,
		Adoption:      adoptionSvc,
		Inventory:     inventorySvc,
		DeployedPacts: deployedPactsSvc,
		Sbom:          sbomSvc,
		SbomCheck:     sbomCheckSvc,
		Scan:          scanSvc,
		Bumps:         bumpDispatcher,
		MemoryLimits:  memoryLimits,
		Server:        srv,
		URL:           srv.URL,
	}
}

// Reset drains background work, clears in-memory caches and fake peers, and
// truncates every mt_* table so the next provider state starts completely clean.
func (e *Env) Reset(t testing.TB) {
	t.Helper()
	e.Work.AwaitIdle()
	e.Peers.Reset()
	e.DeployedPacts.ForgetCaches()
	e.Bumps.ClearCaches()
	_, err := e.Pool.Exec(context.Background(), `
		TRUNCATE TABLE
			mt_artifact_edge,
			mt_artifact_component,
			mt_artifact_dependent_summary,
			mt_artifact,
			mt_branch,
			mt_dependency_edge,
			mt_deployment_file,
			mt_finalized_release,
			mt_gitlink_pin,
			mt_gitlink_tree,
			mt_group,
			mt_latest,
			mt_latest_adoption,
			mt_main_pin,
			mt_pact_edge,
			mt_pin,
			mt_project,
			mt_provider_claim,
			mt_published_artifact,
			mt_release_pact_providers,
			mt_release_pin,
			mt_release,
			mt_release_request,
			mt_reported_versions,
			mt_repository,
			mt_sbom_check_run,
			mt_sbom_ticket,
			mt_scan
		CASCADE
	`)
	if err != nil {
		t.Fatalf("reset tables: %v", err)
	}
}

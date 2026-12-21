package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memtrigger"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// syncBuffer is a log sink the service's goroutines and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureLog() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

// eventually polls cond until it holds or the deadline passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var esSeq atomic.Int64

// emptyDatabase creates an unmigrated database for the eventstream (its
// migrations share the bookkeeping table name with the service's own).
func emptyDatabase(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	admin := pgtest.DSN(t)
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	name := fmt.Sprintf("mt_main_es_%d_%d", os.Getpid(), esSeq.Add(1))
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

type harness struct {
	idp   *testkit.Idp
	peers *testkit.FakePeers
	q     *store.Queries
	db    *db.Pool
}

// serviceEnv sets the environment config.Load, auth.FromEnv and the db
// package read: two fresh databases on the embedded Postgres, a fake idp and
// fake peers, loopback listeners and no TLS.
func serviceEnv(t *testing.T) harness {
	t.Helper()
	mainDB := testkit.OpenDB(t)
	esURL := emptyDatabase(t)
	idp := testkit.NewIdp(t)
	fp := testkit.NewFakePeers(t)

	env := map[string]string{
		"QITS_DOMAIN":                            "",
		"QITS_TELEMETRY_ENDPOINT":                "",
		"QITS_ENVIRONMENT":                       "dev",
		"QITS_ADDR":                              "127.0.0.1:0",
		"QITS_TLS_ADDR":                          "127.0.0.1:0",
		"QITS_DB_RETRY_DEADLINE":                 "2s",
		"QITS_RESOURCE_DB_URL":                   mainDB.Config().ConnString(),
		"QITS_RESOURCE_DB_USERNAME":              "",
		"QITS_RESOURCE_DB_PASSWORD":              "",
		"QITS_RESOURCE_EVENTSTREAM_URL":          esURL,
		"QITS_RESOURCE_IDP_URL":                  idp.URL,
		"QITS_RESOURCE_IDP_CLIENT_ID":            "qits-maintenance",
		"QITS_RESOURCE_IDP_CLIENT_SECRET":        "secret",
		"QITS_INGRESS_TLS_ENABLED":               "false",
		tlscert.EnvCertFile:                      "",
		tlscert.EnvKeyFile:                       "",
		tlscert.EnvURL:                           "",
		"QITS_MAINTENANCE_INTERNAL_GO_PREFIXES":  "qits.example.test",
		"QITS_MAINTENANCE_MEMORY_LIMIT_ENABLED":  "false",
		"QITS_MAINTENANCE_BUMP_ENABLED":          "false",
		"QITS_MAINTENANCE_ADOPTION_LATEST_CACHE": "false",
	}
	for _, k := range []string{
		"QITS_MAINTENANCE_TARGETS_PROJECTS_URL", "QITS_MAINTENANCE_TARGETS_RELEASE_URL",
		"QITS_MAINTENANCE_TARGETS_GITHOST_URL", "QITS_MAINTENANCE_TARGETS_DEPLOYMENTS_URL",
		"QITS_MAINTENANCE_TARGETS_SYSTEM_URL", "QITS_MAINTENANCE_TARGETS_ARTIFACTS_URL",
		"QITS_MAINTENANCE_TARGETS_OBSERVABILITY_URL", "QITS_MAINTENANCE_REGISTRIES_MAVEN_URL",
		"QITS_MAINTENANCE_REGISTRIES_NPM_URL", "QITS_MAINTENANCE_REGISTRIES_OCI_URL",
		"QITS_MAINTENANCE_REGISTRIES_GO_URL", "QITS_MAINTENANCE_MIRROR_MAVEN_URL",
		"QITS_MAINTENANCE_MIRROR_NPM_URL",
	} {
		env[k] = fp.URL
	}
	env["QITS_EVENTS_URL"] = fp.URL
	for k, v := range env {
		t.Setenv(k, v)
	}
	return harness{idp: idp, peers: fp, q: store.New(mainDB), db: mainDB}
}

// writeCertificate writes a self-signed certificate valid for an hour and
// points the tlscert environment at it.
func writeCertificate(t *testing.T) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "maintenance.qits.example.test"},
		DNSNames:     []string{"maintenance.qits.example.test", "localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tlscert.EnvCertFile, certFile)
	t.Setenv(tlscert.EnvKeyFile, keyFile)
}

type addrs struct{ plain, secure net.Addr }

// startRun runs the service until the test ends and returns where it listens
// and a stop func that cancels it and returns run's error.
func startRun(t *testing.T) (addrs, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	listening := make(chan addrs, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(plain, secure net.Addr) { listening <- addrs{plain, secure} })
	}()
	var stopped bool
	var stopErr error
	stop := func() error {
		if !stopped {
			stopped = true
			cancel()
			select {
			case stopErr = <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("run did not return after cancel")
			}
		}
		return stopErr
	}
	t.Cleanup(func() { _ = stop() })
	select {
	case a := <-listening:
		return a, stop
	case err := <-done:
		stopped = true
		cancel()
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(30 * time.Second):
		cancel()
		t.Fatal("run never listened")
	}
	return addrs{}, nil
}

func call(t *testing.T, c *http.Client, url, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestRunServesPlainHTTPAndStopsCleanly(t *testing.T) {
	h := serviceEnv(t)
	a, stop := startRun(t)
	if a.secure != nil {
		t.Fatalf("TLS listener without TLS enabled: %v", a.secure)
	}
	base := "http://" + a.plain.String()
	c := &http.Client{Timeout: 10 * time.Second}

	if status, body := call(t, c, base+"/maintenance/q/health/ready", ""); status != http.StatusOK || !strings.Contains(body, "UP") {
		t.Fatalf("readiness: %d %s", status, body)
	}
	if status, body := call(t, c, base+"/maintenance/api/repositories", ""); status != http.StatusUnauthorized {
		t.Fatalf("no token: %d %s", status, body)
	}
	if status, body := call(t, c, base+"/maintenance/api/repositories", h.idp.Mint(t, "qits:nobody")); status != http.StatusForbidden {
		t.Fatalf("wrong role: %d %s", status, body)
	}
	if status, body := call(t, c, base+"/maintenance/api/repositories", h.idp.Mint(t, "qits:agent")); status != http.StatusOK || !strings.HasPrefix(body, "[") {
		t.Fatalf("agent: %d %s", status, body)
	}
	if err := stop(); err != nil {
		t.Fatalf("run returned %v", err)
	}
}

// A scan a gone process left RUNNING is closed at boot, before the boot scan; a
// finished one keeps its ending; and no scan this process opened is left
// RUNNING once it has stopped (qits-4321).
func TestRunClosesTheScansAGoneProcessLeftOpen(t *testing.T) {
	h := serviceEnv(t)
	ctx := context.Background()
	past := time.Now().Add(-time.Hour).UTC()
	left, done := uuid.NewString(), uuid.NewString()
	msg := "all good"
	for _, p := range []store.InsertScanParams{
		{ID: left, Scope: "INTERNAL", Trigger: "BOOT", Status: "RUNNING", StartedAt: past},
		{ID: done, Scope: "INTERNAL", Trigger: "BOOT", Status: "SUCCEEDED", StartedAt: past, FinishedAt: &past, Message: &msg},
	} {
		if err := h.q.InsertScan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	_, stop := startRun(t)
	got, err := h.q.GetScan(ctx, left)
	if err != nil || got.Status != "FAILED" || got.Message == nil || *got.Message != "interrupted by restart" || got.FinishedAt == nil {
		t.Fatalf("the left-open scan = %+v, %v", got, err)
	}
	if got, err := h.q.GetScan(ctx, done); err != nil || got.Status != "SUCCEEDED" || *got.Message != "all good" {
		t.Fatalf("the finished scan = %+v, %v", got, err)
	}
	if err := stop(); err != nil {
		t.Fatalf("run returned %v", err)
	}
	var open int
	if err := h.db.QueryRow(ctx, "SELECT count(*) FROM mt_scan WHERE status IN ('REQUESTED','RUNNING')").Scan(&open); err != nil || open != 0 {
		t.Fatalf("%d scans left open after the stop (%v)", open, err)
	}
	var boot int
	if err := h.db.QueryRow(ctx, "SELECT count(*) FROM mt_scan WHERE trigger = 'BOOT' AND started_at > $1", past).Scan(&boot); err != nil || boot != 1 {
		t.Fatalf("boot scans = %d (%v); want this process's one", boot, err)
	}
}

func TestRunServesTLSBehindTheGate(t *testing.T) {
	h := serviceEnv(t)
	writeCertificate(t)
	t.Setenv("QITS_INGRESS_TLS_ENABLED", "true")
	t.Setenv("QITS_INGRESS_AUTH_ENABLED", "true")
	t.Setenv("QITS_INGRESS_CORS_ENABLED", "true")
	t.Setenv("QITS_MAINTENANCE_MEMORY_LIMIT_ENABLED", "true")
	tlsShutdownDelay = -1
	t.Cleanup(func() { tlsShutdownDelay = 0 })

	a, stop := startRun(t)
	if a.secure == nil {
		t.Fatal("no TLS listener")
	}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // a self-signed test certificate
	}}
	base := "https://" + a.secure.String()

	if status, body := call(t, c, base+"/maintenance/q/health/ready", ""); status != http.StatusOK {
		t.Fatalf("readiness over TLS: %d %s", status, body)
	}
	if status, body := call(t, c, base+"/maintenance/api/artifacts", ""); status != http.StatusUnauthorized {
		t.Fatalf("gate without token: %d %s", status, body)
	}
	if status, body := call(t, c, base+"/maintenance/api/artifacts", h.idp.Mint(t, "qits:desk")); status != http.StatusOK {
		t.Fatalf("gate with token: %d %s", status, body)
	}
	if err := stop(); err != nil {
		t.Fatalf("run returned %v", err)
	}
}

func TestRunRefusesToStart(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		wants string
	}{
		{"no idp client", map[string]string{"QITS_RESOURCE_IDP_CLIENT_ID": ""}, "no idp client configured"},
		{"a certificate file that is not there", map[string]string{
			"QITS_INGRESS_TLS_ENABLED": "true", tlscert.EnvCertFile: "/nonexistent/tls.crt", tlscert.EnvKeyFile: "/nonexistent/tls.key",
		}, "refusing to start"},
		{"no database", map[string]string{"QITS_RESOURCE_DB_URL": ""}, "QITS_RESOURCE_DB_URL is not set"},
		{"no eventstream database", map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": ""}, "QITS_RESOURCE_EVENTSTREAM_URL is not set"},
		{"no qits-events address", map[string]string{"QITS_EVENTS_URL": ""}, "no qits-events address"},
		{"an unusable listen address", map[string]string{"QITS_ADDR": "not-an-address"}, "not-an-address"},
		{"an unusable TLS listen address", map[string]string{
			"QITS_INGRESS_TLS_ENABLED": "true", "QITS_TLS_ADDR": "not-an-address",
		}, "not-an-address"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			serviceEnv(t)
			if strings.Contains(c.name, "TLS listen") {
				writeCertificate(t)
			}
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err := run(ctx, func(net.Addr, net.Addr) { t.Error("listened despite the refusal") })
			if err == nil || !strings.Contains(err.Error(), c.wants) {
				t.Fatalf("run = %v, want an error naming %q", err, c.wants)
			}
		})
	}
}

func TestStartStopsOnSIGTERMAndIgnoresSIGHUP(t *testing.T) {
	serviceEnv(t)
	listening := make(chan struct{}, 1)
	onListening = func(net.Addr, net.Addr) { listening <- struct{}{} }
	t.Cleanup(func() { onListening = nil })

	code := make(chan int, 1)
	go func() { code <- start() }()
	select {
	case <-listening:
	case c := <-code:
		t.Fatalf("start returned %d before listening", c)
	case <-time.After(30 * time.Second):
		t.Fatal("start never listened")
	}
	// A hangup would kill the test binary if start did not ignore it.
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-code:
		t.Fatalf("SIGHUP stopped the service (exit %d)", c)
	case <-time.After(100 * time.Millisecond):
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("exit code %d after SIGTERM", c)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("SIGTERM did not stop the service")
	}
}

func TestStartReportsAFailedRun(t *testing.T) {
	serviceEnv(t)
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_ID", "")
	if c := start(); c != 1 {
		t.Fatalf("exit code %d, want 1", c)
	}
}

func TestIgnoreHangupsLogsAndStops(t *testing.T) {
	log, buf := captureLog()
	stopHangups := ignoreHangups(log)
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the SIGHUP warning", func() bool { return strings.Contains(buf.String(), "ignored a SIGHUP") })
	stopHangups()
}

func TestWorkQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log, buf := captureLog()
	wq := newWorkQueue(ctx, log)

	ran := make(chan string, 1)
	wq.Submit("first", func(context.Context) { ran <- "first" })
	select {
	case got := <-ran:
		if got != "first" {
			t.Fatalf("ran %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("submitted work never ran")
	}

	// Hold the worker so the buffer fills, then overflow it.
	release := make(chan struct{})
	held := make(chan struct{})
	wq.Submit("hold", func(context.Context) { close(held); <-release })
	<-held
	for i := 0; i < cap(wq.ch); i++ {
		wq.Submit("fill", func(context.Context) {})
	}
	wq.Submit("overflow", func(context.Context) { t.Error("an overflowing job ran") })
	if wq.TrySubmit("overflow", func(context.Context) { t.Error("an overflowing job ran") }) {
		t.Error("TrySubmit on a full queue answered true")
	}
	if !strings.Contains(buf.String(), "work queue full; dropping background job") || !strings.Contains(buf.String(), "label=overflow") {
		t.Fatalf("no drop warning: %s", buf.String())
	}
	close(release)

	// A full queue without a logger drops silently.
	quiet := &workQueue{ch: make(chan workItem)}
	quiet.Submit("nobody listens", func(context.Context) {})
}

func TestCertificateFromEnv(t *testing.T) {
	tokens := &auth.ClientCredentials{TokenURL: "https://idp.invalid/token", ClientID: "x"}
	t.Run("TLS off", func(t *testing.T) {
		writeCertificate(t)
		h, err := certificateFromEnv(config.Config{}, tokens)
		if h != nil || err != nil {
			t.Fatalf("%v %v", h, err)
		}
	})
	t.Run("TLS on without files", func(t *testing.T) {
		t.Setenv(tlscert.EnvCertFile, " ")
		t.Setenv(tlscert.EnvKeyFile, "")
		h, err := certificateFromEnv(config.Config{Ingress: config.IngressConfig{TLS: true}}, tokens)
		if h != nil || err != nil {
			t.Fatalf("%v %v", h, err)
		}
	})
	t.Run("TLS on with files", func(t *testing.T) {
		writeCertificate(t)
		t.Setenv(tlscert.EnvURL, "")
		t.Setenv("QITS_DOMAIN", "")
		h, err := certificateFromEnv(config.Config{Ingress: config.IngressConfig{TLS: true}}, tokens)
		if err != nil || h == nil {
			t.Fatalf("%v %v", h, err)
		}
		cert, err := h.GetCertificate(nil)
		if err != nil || cert == nil || cert.Leaf == nil || cert.Leaf.Subject.CommonName != "maintenance.qits.example.test" {
			t.Fatalf("held certificate %v %v", cert, err)
		}
	})
}

func TestIngressOptions(t *testing.T) {
	validator := &auth.Validator{IdpURL: "https://idp.invalid/idp"}
	tokens := &auth.ClientCredentials{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	writeCertificate(t)
	t.Setenv(tlscert.EnvURL, "")
	t.Setenv("QITS_DOMAIN", "")
	holder, err := tlscert.New(tlscert.Options{Tokens: tokens})
	if err != nil {
		t.Fatal(err)
	}

	if o := ingressOptions(config.Config{Ingress: config.IngressConfig{Gate: true, CORS: true}}, nil, validator, tokens, log); o.Gate != nil || o.CORS || o.Domain != "" {
		t.Fatalf("without a certificate the ingress is plain: %+v", o)
	}
	o := ingressOptions(config.Config{Domain: "example.test", Ingress: config.IngressConfig{Gate: true, CORS: true}}, holder, validator, tokens, log)
	if o.Gate == nil || o.Gate.Validator != validator || o.Gate.Client != tokens || !o.CORS || o.Domain != "example.test" {
		t.Fatalf("gated ingress: %+v", o)
	}
	o = ingressOptions(config.Config{Ingress: config.IngressConfig{CORS: false, Gate: false}}, holder, validator, tokens, log)
	if o.Gate != nil || o.CORS {
		t.Fatalf("ungated ingress: %+v", o)
	}
}

// brokenQueries are queries over a closed pool: every call fails.
func brokenQueries(t *testing.T) *store.Queries {
	t.Helper()
	pool := testkit.OpenDB(t)
	pool.Close()
	return store.New(pool)
}

func TestRunSchedules(t *testing.T) {
	prev := sbomSweepEvery
	sbomSweepEvery = 5 * time.Millisecond
	t.Cleanup(func() { sbomSweepEvery = prev })

	// The sweep reads a working database holding one pending artifact; the
	// adoption refresh and the bump tick read a closed one and warn.
	pool := testkit.OpenDB(t)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO mt_artifact (id, ecosystem, name, version, occurred_at, sbom_status)
		VALUES ($1, 'maven', 'eu.wohlben.qits:contract-core', '2026.901.1', now(), 'PENDING')`, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var swept []string
	sboms := sbom.Service{Q: store.New(pool), Submit: func(label string, _ func(context.Context)) {
		mu.Lock()
		defer mu.Unlock()
		swept = append(swept, label)
	}}
	broken := brokenQueries(t)
	log, buf := captureLog()
	adopt := adoption.Service{Q: broken, Graph: graph.Service{Q: broken}, Log: log}
	cfg := config.Config{
		AdoptionLatestCache:  true,
		AdoptionRefreshEvery: 5 * time.Millisecond,
		BumpEnabled:          true,
		BumpPollInterval:     5 * time.Millisecond,
	}
	disp := &bump.Dispatcher{Q: broken, Cfg: cfg, Log: log}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); runSchedules(ctx, cfg, adopt, sboms, disp, log) }()
	eventually(t, "every schedule to fire", func() bool {
		mu.Lock()
		n := len(swept)
		mu.Unlock()
		out := buf.String()
		return n > 0 && strings.Contains(out, "mt_latest_adoption refresh failed") && strings.Contains(out, "bump dispatch tick failed")
	})
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(swept[0], "sweep pending sbom eu.wohlben.qits:contract-core 2026.901.1") {
		t.Fatalf("swept %v", swept)
	}
}

func TestRunSchedulesWithTheirDefaults(t *testing.T) {
	// Zero intervals fall back to the defaults; disabled jobs do nothing.
	log, buf := captureLog()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runSchedules(ctx, config.Config{}, adoption.Service{}, sbom.Service{}, &bump.Dispatcher{}, log)
	}()
	cancel()
	<-done
	if buf.String() != "" {
		t.Fatalf("unexpected log: %s", buf.String())
	}
}

type failingReports struct{}

func (failingReports) MemoryReport(context.Context, int) (memlimit.Report, error) {
	return memlimit.Report{}, context.DeadlineExceeded
}

func TestRunMemoryLimitSchedules(t *testing.T) {
	prev := memoryLimitFirstCheck
	memoryLimitFirstCheck = 5 * time.Millisecond
	t.Cleanup(func() { memoryLimitFirstCheck = prev })

	broken := brokenQueries(t)
	log, buf := captureLog()
	trig := &memtrigger.Trigger{
		Q:       broken,
		Decide:  memlimit.Service{Files: broken, Reports: failingReports{}},
		Enabled: true,
		Log:     log,
	}
	cfg := config.Config{
		MemoryLimitEnabled:     true,
		MemoryLimitEvery:       10 * time.Millisecond,
		MemoryLimitFollowEvery: 5 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	wq := newWorkQueue(ctx, log)
	done := make(chan struct{})
	go func() { defer close(done); runMemoryLimitSchedules(ctx, cfg, trig, wq, log) }()
	eventually(t, "the first, the scheduled and the follow-up check", func() bool {
		out := buf.String()
		return strings.Contains(out, `why="the first check after boot"`) &&
			strings.Contains(out, `why="the schedule"`) &&
			strings.Contains(out, "the memory-limit follow-up failed")
	})
	cancel()
	<-done
}

func TestRunMemoryLimitSchedulesOffOrDefaulted(t *testing.T) {
	log, buf := captureLog()
	// Disabled: returns at once, even with a live context.
	runMemoryLimitSchedules(context.Background(), config.Config{}, &memtrigger.Trigger{}, nil, log)

	// Enabled with zero intervals: the defaults apply, and nothing is due yet.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMemoryLimitSchedules(ctx, config.Config{MemoryLimitEnabled: true}, &memtrigger.Trigger{}, newWorkQueue(ctx, log), log)
	}()
	cancel()
	<-done
	if buf.String() != "" {
		t.Fatalf("unexpected log: %s", buf.String())
	}
}

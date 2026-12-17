// Command qits-maintenance-goservice is qits-maintenance in Go (qits-4039):
// answers the estate dependency graph from PostgreSQL rather than in-process
// memory, with a qits-toggles-gated cutover proxy to legacy Java qits-maintenance.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-integrations-golib/toggles"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/backfill"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bus"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/ingress"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/peers"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/upstream"
	"qits.wohlben.eu/qits-maintenance-goservice/migrations"
)

const Publisher = "qits-maintenance-goservice"

func main() { os.Exit(start()) }

func start() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	stopHangups := ignoreHangups(slog.Default())
	err := run(ctx, nil)
	stopHangups()
	stop()
	if err != nil {
		slog.Error("qits-maintenance-goservice stopped", "error", err)
		return 1
	}
	return 0
}

func ignoreHangups(log *slog.Logger) func() {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range hup {
			log.Warn("ignored a SIGHUP: only SIGINT and SIGTERM stop this service")
		}
	}()
	return func() {
		signal.Stop(hup)
		close(hup)
		<-done
	}
}

type workQueue struct {
	ch  chan workItem
	log *slog.Logger
}

type workItem struct {
	label string
	fn    func(context.Context)
}

func newWorkQueue(ctx context.Context, log *slog.Logger) *workQueue {
	wq := &workQueue{ch: make(chan workItem, 512), log: log}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case item := <-wq.ch:
				item.fn(ctx)
			}
		}
	}()
	return wq
}

func (wq *workQueue) Submit(label string, fn func(context.Context)) {
	select {
	case wq.ch <- workItem{label: label, fn: fn}:
	default:
		if wq.log != nil {
			wq.log.Warn("work queue full; dropping background job", "label", label)
		}
	}
}

func run(ctx context.Context, listening func(plain, secure net.Addr)) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	certificate, err := certificateFromEnv(cfg, tokens)
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
	switch {
	case errors.Is(err, telemetry.ErrNoEndpoint):
		shutdown = func(context.Context) error { return nil }
	case err != nil:
		return err
	}
	defer shutdown(context.Background())
	log := telemetry.Logger("qits-maintenance-goservice")
	slog.SetDefault(log)

	pool, err := db.OpenFromEnv(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.Patience = cfg.DBRetryDeadline
	if _, err := migrations.Apply(ctx, pool); err != nil {
		return err
	}

	esCfg, err := db.ConfigFromPrefix("QITS_RESOURCE_EVENTSTREAM")
	if err != nil {
		return err
	}
	esdb, err := db.Open(ctx, esCfg)
	if err != nil {
		return err
	}
	defer esdb.Close()
	esdb.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, esdb, eventstream.Migrations, db.MigrateOptions{}); err != nil {
		return err
	}

	var toggleClient *toggles.Client
	if cfg.ToggleSlug != "" && cfg.TogglesURL != "" {
		toggleClient, err = toggles.New(toggles.Options{
			URL:        cfg.TogglesURL,
			Tokens:     tokens,
			HTTP:       httpx.NewClient(nil),
			OnBehalfOf: func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
			Logger:     log,
		})
		if err != nil {
			return err
		}
	}

	proxy, err := upstream.New(cfg.JavaOrigin, toggleClient, cfg.ToggleSlug, cfg.ToggleDefaultOn, log)
	if err != nil {
		return err
	}

	wq := newWorkQueue(ctx, log)
	peerClient := peers.New(cfg, tokens)
	queries := store.New(pool)
	validator := auth.NewValidator()

	graphSvc := graph.Service{Q: queries, Log: log}
	readsSvc := reads.Service{Q: queries}
	adoptionSvc := adoption.Service{
		Q:            queries,
		Graph:        graphSvc,
		CacheEnabled: cfg.AdoptionLatestCache,
		Log:          log,
	}
	goPrefix := ""
	if len(cfg.InternalGoPrefixes) > 0 {
		goPrefix = cfg.InternalGoPrefixes[0]
	}
	sbomSvc := sbom.Service{
		Q:              queries,
		Graph:          graphSvc,
		Fetcher:        peerClient,
		Submit:         wq.Submit,
		GoModulePrefix: goPrefix,
		Log:            log,
	}
	sbomCheckSvc := &sbomcheck.Service{
		Q:            queries,
		Ingest:       sbomSvc,
		Presence:     peerClient,
		Tickets:      peerClient,
		PendingGrace: cfg.SbomCheckPendingGrace,
		FileTickets:  cfg.SbomCheckFileTickets,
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
		Jars:     peerClient,
		GitHost:  peerClient,
		Log:      log,
	}
	inventorySvc := inventory.Service{
		Q:             queries,
		Graph:         graphSvc,
		Deployed:      peerClient,
		DeployedPacts: deployedPactsSvc,
		Heal:          scan.NewHealer(scanSvc),
		Log:           log,
	}
	bumpDispatcher := &bump.Dispatcher{
		Q:        queries,
		Cfg:      cfg,
		CIRoom:   peerClient,
		Releases: peerClient,
		Log:      log,
	}

	listeners := bus.Listeners(bus.Deps{
		Q:              queries,
		Graph:          graphSvc,
		Sbom:           sbomSvc,
		Scan:           scanSvc,
		Certificate:    certificate,
		GoModulePrefix: goPrefix,
		Log:            log,
	})
	esBus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        telemetry.Logger("eventstream"),
		Publisher:     Publisher,
		Listeners:     listeners,
	})
	if err != nil {
		return err
	}
	go esBus.Run(ctx)

	// Background schedules: refresh mt_latest_adoption, sweep pending SBOMs, bump dispatch tick.
	go runSchedules(ctx, cfg, proxy, adoptionSvc, sbomSvc, bumpDispatcher, log)

	// One-time idempotent cutover backfill from legacy Java if mt_artifact is empty.
	if cfg.JavaOrigin != "" {
		go backfill.RunIfEmpty(ctx, backfill.Deps{
			Q:        queries,
			Java:     peerClient,
			Deployed: peerClient,
			Sbom:     sbomSvc,
			Scan:     scanSvc,
			Adoption: adoptionSvc,
			Log:      log,
		})
	}

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)

	appHandler := server.New(server.Deps{
		Auth:          validator,
		Graph:         graphSvc,
		Reads:         readsSvc,
		Adoption:      adoptionSvc,
		Inventory:     inventorySvc,
		DeployedPacts: deployedPactsSvc,
		Sbom:          sbomSvc,
		SbomCheck:     sbomCheckSvc,
		Scan:          scanSvc,
		Bumps:         bumpDispatcher,
		Proxy:         proxy,
		Probes:        &probes,
		Log:           log,
	})
	handler := ingress.Wrap(appHandler, ingressOptions(cfg, certificate, validator, tokens, log))

	plain, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	opts := tlsserve.Options{
		PlainListener: plain,
		Log:           log,
		Linger:        30 * time.Second,
		ShutdownDelay: -1,
	}
	var secure net.Addr
	if certificate != nil {
		go certificate.Run(ctx)
		tl, err := net.Listen("tcp", cfg.TLSAddr)
		if err != nil {
			plain.Close()
			return err
		}
		opts.Source, opts.TLSListener, opts.ShutdownDelay, secure = certificate, tl, 0, tl.Addr()
	}
	log.Info("qits-maintenance-goservice listening",
		"addr", plain.Addr().String(),
		"tls", secure != nil,
		"gate", certificate != nil && cfg.Ingress.Gate,
		"javaProxy", proxy.Enabled(),
		"toggleSlug", cfg.ToggleSlug)
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	return tlsserve.Serve(ctx, handler, opts)
}

func runSchedules(ctx context.Context, cfg config.Config, proxy *upstream.Proxy, adopt adoption.Service, sboms sbom.Service, disp *bump.Dispatcher, log *slog.Logger) {
	adoptEvery := cfg.AdoptionRefreshEvery
	if adoptEvery <= 0 {
		adoptEvery = 60 * time.Second
	}
	bumpEvery := cfg.BumpPollInterval
	if bumpEvery <= 0 {
		bumpEvery = 15 * time.Second
	}
	adoptTicker := time.NewTicker(adoptEvery)
	sbomTicker := time.NewTicker(2 * time.Minute)
	bumpTicker := time.NewTicker(bumpEvery)
	defer adoptTicker.Stop()
	defer sbomTicker.Stop()
	defer bumpTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-adoptTicker.C:
			if cfg.AdoptionLatestCache {
				if err := adopt.RefreshAll(ctx); err != nil {
					log.Warn("mt_latest_adoption refresh failed", "error", err)
				}
			}
		case <-sbomTicker.C:
			if proxy == nil || proxy.UseGo(ctx) {
				_ = sboms.SweepPending(ctx, 50)
			}
		case <-bumpTicker.C:
			// Only dispatch bumps when Go owns maintenance (toggle on or proxy disabled),
			// so Java and Go never double-dispatch during cutover.
			if cfg.BumpEnabled && (proxy == nil || proxy.UseGo(ctx)) {
				if _, err := disp.Tick(ctx); err != nil {
					log.Warn("bump dispatch tick failed", "error", err)
				}
			}
		}
	}
}

func certificateFromEnv(cfg config.Config, tokens tlscert.TokenSource) (*tlscert.Holder, error) {
	if !cfg.Ingress.TLS {
		return nil, nil
	}
	if strings.TrimSpace(os.Getenv(tlscert.EnvCertFile)) == "" && strings.TrimSpace(os.Getenv(tlscert.EnvKeyFile)) == "" {
		return nil, nil
	}
	return tlscert.New(tlscert.Options{Tokens: tokens})
}

func ingressOptions(cfg config.Config, certificate *tlscert.Holder, validator *auth.Validator,
	tokens *auth.ClientCredentials, log *slog.Logger) ingress.Options {
	if certificate == nil {
		return ingress.Options{}
	}
	o := ingress.Options{CORS: cfg.Ingress.CORS, Domain: cfg.Domain}
	if cfg.Ingress.Gate {
		o.Gate = &auth.Normalizer{Validator: validator, Client: tokens, Log: log}
	}
	return o
}

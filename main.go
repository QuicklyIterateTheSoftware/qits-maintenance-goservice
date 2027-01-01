// Command qits-maintenance-goservice is qits-maintenance in Go (qits-4039):
// answers the estate dependency graph from PostgreSQL rather than in-process
// memory.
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
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bus"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/ingress"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memtrigger"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/peers"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/migrations"
)

const Publisher = "qits-maintenance-goservice"

// Seams for tests; production keeps these values.
var (
	// onListening is handed to run by start.
	onListening func(plain, secure net.Addr)
	// sbomSweepEvery is how often pending SBOMs are swept.
	sbomSweepEvery = 2 * time.Minute
	// memoryLimitFirstCheck is how long after boot the first full memory-limit check runs.
	memoryLimitFirstCheck = 5 * time.Minute
	// tlsShutdownDelay is the ShutdownDelay with a TLS listener; zero is tlsserve's default.
	tlsShutdownDelay time.Duration
)

func main() { os.Exit(start()) }

func start() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	stopHangups := ignoreHangups(slog.Default())
	err := run(ctx, onListening)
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

func (wq *workQueue) Submit(label string, fn func(context.Context)) { wq.TrySubmit(label, fn) }

// TrySubmit is Submit, telling the caller whether the job was queued.
func (wq *workQueue) TrySubmit(label string, fn func(context.Context)) bool {
	select {
	case wq.ch <- workItem{label: label, fn: fn}:
		return true
	default:
		if wq.log != nil {
			wq.log.Warn("work queue full; dropping background job", "label", label)
		}
		return false
	}
}

func run(ctx context.Context, listening func(plain, secure net.Addr)) error {
	bootTime := time.Now()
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
		Computing:    make(chan struct{}, 1),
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
		Submit:    wq.Submit,
		TrySubmit: wq.TrySubmit,
		Open:      scan.NewOpenScans(),
		Log:       log,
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
		Heal:          scan.NewHealer(scanSvc),
		Folds:         inventory.NewOpenFolds(peerClient, scanSvc),
		Published:     peerClient,
		Log:           log,
	}
	bumpDispatcher := &bump.Dispatcher{
		Q:           queries,
		Cfg:         cfg,
		CIRoom:      peerClient,
		BuildMemory: peerClient,
		Releases:    peerClient,
		Main:        peers.ScanRepoAdapter{C: peerClient},
		Rescan:      scanSvc,
		// The same client, so bump and the inventory share one 60s cache of
		// registry listings (qits-4318).
		Published: peerClient,
		Projects:  peerClient,
		Issues:    peerClient,
		Log:       log,
	}

	memoryLimits := memlimit.Service{
		Files:         queries,
		Reports:       peerClient,
		NodeBytes:     cfg.MemoryLimitNodeBytes,
		BudgetPercent: cfg.MemoryLimitBudgetPercent,
		MaxLimit:      cfg.MemoryLimitMaxBytes,
	}
	// The memory-limit triggers (qits-3831): every MemoryLimitEvery, after
	// each deploy, and when a deployed version's history gate opens.
	memTrigger := &memtrigger.Trigger{
		Q:            queries,
		Decide:       memoryLimits,
		Releases:     peerClient,
		Room:         bumpDispatcher,
		Enabled:      cfg.MemoryLimitEnabled,
		RecheckAfter: cfg.MemoryLimitRecheckAfter,
		Log:          log,
	}
	if !cfg.MemoryLimitEnabled {
		log.Warn("the memory-limit triggers are off (QITS_MAINTENANCE_MEMORY_LIMIT_ENABLED=false): nothing asks for a memory limit")
	}

	listeners := bus.Listeners(bus.Deps{
		Q:              queries,
		Graph:          graphSvc,
		Sbom:           sbomSvc,
		Scan:           scanSvc,
		Certificate:    certificate,
		GoModulePrefix: goPrefix,
		OnDeploy: func(application string, finishedAt time.Time) {
			wq.Submit("memory-limit check after a deploy of "+application, func(ctx context.Context) {
				if err := memTrigger.Deployed(ctx, application, finishedAt); err != nil {
					log.Warn("the memory-limit check after a deploy failed", "application", application, "error", err)
				}
			})
		},
		Later: func(fn func(context.Context)) {
			time.AfterFunc(bus.MainMoveWait, func() {
				if ctx.Err() == nil {
					fn(ctx)
				}
			})
		},
		Log: log,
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

	// Close the scans a gone process left open (qits-4321), then rewrite every
	// stored pin with this process's parser (qits-4066).
	scanSvc.FailInterruptedAtBoot(ctx, bootTime)
	if _, err := scanSvc.RequestAtBoot(ctx); err != nil {
		log.Warn("the boot scan could not be requested", "error", err)
	}

	// Background schedules: refresh mt_latest_adoption, sweep pending SBOMs, bump dispatch tick.
	go runSchedules(ctx, cfg, adoptionSvc, sbomSvc, bumpDispatcher, log)
	go runMemoryLimitSchedules(ctx, cfg, memTrigger, wq, log)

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
		MemoryLimits:  memoryLimits,
		Projects:      peerClient,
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
		opts.Source, opts.TLSListener, opts.ShutdownDelay, secure = certificate, tl, tlsShutdownDelay, tl.Addr()
	}
	log.Info("qits-maintenance-goservice listening",
		"addr", plain.Addr().String(),
		"tls", secure != nil,
		"gate", certificate != nil && cfg.Ingress.Gate)
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	err = tlsserve.Serve(ctx, handler, opts)
	// Scans still queued or whose ending was lost end FAILED (qits-4321).
	scanSvc.FailOwnOpen(context.WithoutCancel(ctx))
	return err
}

func runSchedules(ctx context.Context, cfg config.Config, adopt adoption.Service, sboms sbom.Service, disp *bump.Dispatcher, log *slog.Logger) {
	adoptEvery := cfg.AdoptionRefreshEvery
	if adoptEvery <= 0 {
		adoptEvery = 60 * time.Second
	}
	bumpEvery := cfg.BumpPollInterval
	if bumpEvery <= 0 {
		bumpEvery = 15 * time.Second
	}
	adoptTicker := time.NewTicker(adoptEvery)
	sbomTicker := time.NewTicker(sbomSweepEvery)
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
			_ = sboms.SweepPending(ctx, 50)
		case <-bumpTicker.C:
			if cfg.BumpEnabled {
				if _, err := disp.Tick(ctx); err != nil {
					log.Warn("bump dispatch tick failed", "error", err)
				}
			}
		}
	}
}

// runMemoryLimitSchedules runs the full memory-limit check every
// MemoryLimitEvery (the first one a few minutes after boot, once the boot scan
// has recorded the deployment files) and the follow-up (booked checks, asks
// not taken yet) every MemoryLimitFollowEvery. Both go through the work queue,
// as the check calls other services.
func runMemoryLimitSchedules(ctx context.Context, cfg config.Config, t *memtrigger.Trigger, wq *workQueue, log *slog.Logger) {
	if !cfg.MemoryLimitEnabled {
		return
	}
	every := cfg.MemoryLimitEvery
	if every <= 0 {
		every = 6 * time.Hour
	}
	follow := cfg.MemoryLimitFollowEvery
	if follow <= 0 {
		follow = time.Minute
	}
	full := func(why string) {
		wq.Submit("memory-limit check", func(ctx context.Context) {
			if _, err := t.Check(ctx, "", why); err != nil {
				log.Warn("the memory-limit check failed", "why", why, "error", err)
			}
		})
	}
	first := time.NewTimer(memoryLimitFirstCheck)
	fullTicker := time.NewTicker(every)
	followTicker := time.NewTicker(follow)
	defer first.Stop()
	defer fullTicker.Stop()
	defer followTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			full("the first check after boot")
		case <-fullTicker.C:
			full("the schedule")
		case <-followTicker.C:
			wq.Submit("memory-limit follow-up", func(ctx context.Context) {
				if err := t.Follow(ctx); err != nil {
					log.Warn("the memory-limit follow-up failed", "error", err)
				}
			})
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

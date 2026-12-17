// Command qits-maintenance-goservice is qits-maintenance in Go (qits-4039):
// answers the estate dependency graph from PostgreSQL rather than in-process
// memory, with a toggle-gated cutover proxy to legacy Java qits-maintenance.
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
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/ingress"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/reads"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/upstream"
	"qits.wohlben.eu/qits-maintenance-goservice/migrations"
)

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

	// Cutover proxy to legacy Java qits-maintenance. Toggle client is wired once
	// the maintenance-go toggle is declared in qits-toggles-service.
	proxy, err := upstream.New(cfg.JavaOrigin, nil, cfg.ToggleSlug, cfg.ToggleDefaultOn, log)
	if err != nil {
		return err
	}

	validator := auth.NewValidator()
	queries := store.New(pool)
	graphSvc := graph.Service{Q: queries, Log: log}
	readsSvc := reads.Service{Q: queries}
	adoptionSvc := adoption.Service{
		Q:            queries,
		Graph:        graphSvc,
		CacheEnabled: cfg.AdoptionLatestCache,
		Log:          log,
	}
	inventorySvc := inventory.Service{
		Q:     queries,
		Graph: graphSvc,
		Log:   log,
	}

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)

	appHandler := server.New(server.Deps{
		Auth:      validator,
		Graph:     graphSvc,
		Reads:     readsSvc,
		Adoption:  adoptionSvc,
		Inventory: inventorySvc,
		Proxy:     proxy,
		Probes:    &probes,
		Log:       log,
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
		"javaProxy", proxy.Enabled())
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	return tlsserve.Serve(ctx, handler, opts)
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

package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/razzie-cloud/watchtower/internal/app"
	"github.com/razzie-cloud/watchtower/internal/config"
	"github.com/razzie-cloud/watchtower/internal/db"
	"github.com/razzie-cloud/watchtower/internal/eligibility"
	"github.com/razzie-cloud/watchtower/internal/gatewayidentity"
	"github.com/razzie-cloud/watchtower/internal/health"
	"github.com/razzie-cloud/watchtower/internal/healthcheck"
	"github.com/razzie-cloud/watchtower/internal/logging"
	"github.com/razzie-cloud/watchtower/internal/store"
	"github.com/razzie-cloud/watchtower/internal/telegram"
)

func run() error {
	cfg, err := config.Load(os.Args[1:], os.Getenv)
	if err != nil {
		return logging.Wrap("config", err)
	}
	if err := logging.SetupLevel("watchtower", cfg.LogLevel); err != nil {
		return logging.Wrap("logging", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	startup, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	uri, err := cfg.DatabaseURI(startup)
	if err != nil {
		return logging.Wrap("database_discovery", err)
	}
	database, err := sql.Open("pgx", uri)
	if err != nil {
		return logging.Wrap("postgres_open", err)
	}
	defer database.Close()
	database.SetMaxOpenConns(20)
	database.SetMaxIdleConns(4)
	database.SetConnMaxLifetime(30 * time.Minute)
	if err = database.PingContext(startup); err != nil {
		return logging.Wrap("postgres_connect", err)
	}
	if err = db.Migrate(startup, database); err != nil {
		return logging.Wrap("migrate_postgres", err)
	}
	storage := store.New(database)

	identity, err := gatewayidentity.New(startup, cfg.AccessGatewayURL, cfg.Origin)
	if err != nil {
		return logging.Wrap("gateway_identity", err)
	}
	monitor := health.New(health.Check{Name: "postgres", Ping: database.PingContext}, health.Check{Name: "gateway", Ping: identity.Ready})
	var check store.Eligibility
	if cfg.SchedulingEnabled || cfg.TelegramEnabled {
		client, err := eligibility.New(cfg.EligibilityOrigin, cfg.EligibilityTokenFile)
		if err != nil {
			return logging.Wrap("schedule_eligibility", err)
		}
		check = client.Check
	}
	if cfg.TelegramEnabled {
		storage.Telegram, err = telegram.New(database, cfg.TelegramKeyFile, check)
		if err != nil {
			return logging.Wrap("telegram_init", err)
		}
	}
	handler, err := app.NewWithEligibility(cfg, storage, identity, monitor, check)
	if err != nil {
		return logging.Wrap("app_init", err)
	}
	if cfg.TelegramEnabled {
		worker, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); storage.Telegram.Run(worker) }()
		defer func() { cancel(); <-done }()
	}
	if cfg.SchedulingEnabled {
		worker, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); storage.Schedule(worker, check) }()
		defer func() { cancel(); <-done }()
	}
	maintenance, stopMaintenance := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() { defer close(finished); storage.Maintain(maintenance) }()
	defer func() { stopMaintenance(); <-finished }()
	stopHealth := monitor.Start(ctx)
	defer stopHealth()
	server := &http.Server{
		Addr: cfg.Address(), Handler: handler,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 45 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 32 << 10, ErrorLog: logging.ServerLogger(),
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			slog.Warn("Graceful shutdown failed", "event", "server.shutdown_failed", "error_kind", logging.Kind(err))
			_ = server.Close()
		}
	}()
	slog.Info("Server listening", "event", "server.listening", "address", cfg.Address())
	err = server.ListenAndServe()
	stop()
	// Shutdown closes the listener before draining requests. Keep database and
	// verifier dependencies alive until all requests finish.
	<-shutdownDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return logging.Wrap("serve", err)
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck.Run())
	}
	// Configuration validates LOG_LEVEL after command-line overrides are applied.
	// A provisional INFO logger keeps configuration failures structured.
	_ = logging.Setup("watchtower")
	if err := run(); err != nil {
		slog.Error("Service failed", append([]any{"event", "server.failed"}, logging.ErrorAttrs(err)...)...)
		os.Exit(1)
	}
}

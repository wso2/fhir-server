// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/wso2/fhir-server/internal/basedef"
	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/config"
	"github.com/wso2/fhir-server/internal/db"
	"github.com/wso2/fhir-server/internal/exportstore"
	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/ig"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/seed"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription/worker"
	"github.com/wso2/fhir-server/internal/terminology"
	"github.com/wso2/fhir-server/internal/version"
)

func main() {
	if err := run(); err != nil {
		slog.Error("startup failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var configPath string
	var showVersion bool
	flag.StringVar(&configPath, "config", "", "Path to YAML config file (overrides FHIR_SERVER_CONFIG env var)")
	flag.StringVar(&configPath, "c", "", "Path to YAML config file (shorthand for -config)")
	flag.BoolVar(&showVersion, "version", false, "Print version information and exit")
	flag.BoolVar(&showVersion, "v", false, "Print version information and exit (shorthand for -version)")
	flag.Parse()

	if showVersion {
		fmt.Println(version.String())
		return nil
	}

	if configPath == "" {
		configPath = os.Getenv("FHIR_SERVER_CONFIG")
	}

	cfg, err := config.LoadFromPath(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	setupLogging(cfg.LogLevel)

	ver, commit, buildDate := version.Info()
	slog.Info("starting WSO2 FHIR Server", "version", ver, "commit", commit, "buildDate", buildDate)

	if configPath != "" {
		slog.Info("loaded config file", "path", configPath)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Database
	pool, err := db.Connect(ctx, cfg.DatabaseURL, cfg.PlanCacheMode)
	if err != nil {
		return fmt.Errorf("connect db: %w", err)
	}
	defer pool.Close()
	slog.Info("connected to database")

	// Table creation is opt-in: it needs a DB role with DDL privileges, which
	// the runtime role usually should not have. When disabled (the default),
	// the tables are expected to already exist.
	if cfg.CreateTables {
		slog.Info("creating database tables")
		if err := db.CreateTables(ctx, pool); err != nil {
			return fmt.Errorf("create tables: %w", err)
		}
	} else {
		slog.Info("skipping database table creation; expecting tables to already exist " +
			"(set FHIR_CREATE_TABLES=true or database.createTables to create them)")
	}

	// Seed standard FHIR R4 search parameters (idempotent — ON CONFLICT DO NOTHING)
	if err := seed.SeedSearchParams(ctx, pool); err != nil {
		slog.Warn("search param seed failed (non-fatal)", "err", err)
	}

	// Load the base FHIR R4 StructureDefinitions used for base validation
	// (idempotent — skips the decompress/parse when already populated). When
	// base validation is enabled, a load failure is fatal: continuing would
	// silently serve writes without the validation the operator asked for.
	// Disable with validation.base=false (FHIR_VALIDATION_BASE=false) if base
	// definitions are unwanted.
	if cfg.Validation.Base {
		n, err := basedef.Load(ctx, pool, false)
		if err != nil {
			return fmt.Errorf("load base FHIR R4 definitions (set FHIR_VALIDATION_BASE=false to disable): %w", err)
		}
		slog.Info("base FHIR R4 definitions ready", "resourceTypes", n)
	}

	// Search param registry — loads base + already-recorded IG params from DB
	registry := searchparam.NewRegistry()
	if err := registry.Load(ctx, pool); err != nil {
		return fmt.Errorf("load search params: %w", err)
	}

	// Keep the shared registry in sync across replicas (SEARCH_PARAM_WATCH).
	var background sync.WaitGroup
	if cfg.SearchParams.Watch {
		watcher := searchparam.NewWatcher(pool, registry)
		background.Add(1)
		go func() {
			defer background.Done()
			watcher.Run(ctx)
		}()
	}
	slog.Info("search parameter registry watcher configured", "enabled", cfg.SearchParams.Watch)

	// Store + HTTP (server starts immediately; IGs load in background)
	searchTuning := store.SearchTuning{
		ProbeCap:        cfg.SearchProbeCap,
		DefaultPageSize: cfg.SearchDefaultPageSize,
		MaxPageSize:     cfg.SearchMaxPageSize,
		MaxChainDepth:   cfg.SearchMaxChainDepth,
	}
	writeTuning := store.WriteTuning{
		MaxRowsPerStatement: cfg.WriteMaxRowsPerStatement,
		MaxRowsPerBundle:    cfg.WriteMaxRowsPerBundle,
	}
	refIntegrity := store.RefIntegrity{
		OnWrite:  cfg.Validation.ReferentialIntegrityOnWrite,
		OnDelete: cfg.Validation.ReferentialIntegrityOnDelete,
	}
	storeOpts := []func(*store.Store){
		store.WithSearchTuning(searchTuning),
		store.WithWriteTuning(writeTuning),
		store.WithReferentialIntegrity(refIntegrity),
	}
	if tc := terminology.New(cfg.TerminologyURL); tc != nil {
		storeOpts = append(storeOpts, store.WithTerminology(tc))
		slog.Info("terminology server configured", "url", cfg.TerminologyURL)
	}
	var subBroker broker.Broker
	if cfg.Subscriptions.Enabled {
		b, err := openSubscriptionBroker(cfg.Subscriptions.Broker)
		if err != nil {
			return err
		}
		subBroker = b
		defer func() {
			if err := b.Close(); err != nil {
				slog.Error("close subscription broker", "err", err)
			}
		}()
		storeOpts = append(storeOpts, store.WithSubscriptionPublisher(
			b, cfg.Subscriptions.Topics.Matching, cfg.Subscriptions.DeleteNotifications,
		))
	}
	if cfg.Export.Enabled {
		exportFiles, err := exportstore.NewLocal(cfg.Export.Dir)
		if err != nil {
			return err
		}
		storeOpts = append(storeOpts, store.WithExport(exportFiles, store.ExportTuning{
			Workers:          cfg.Export.Workers,
			MaxFileResources: cfg.Export.MaxFileResources,
			Retention:        cfg.Export.Retention,
		}))
	}
	s := store.New(pool, registry, storeOpts...)
	var subRuntime *worker.Runtime
	if subBroker != nil {
		subRuntime, err = worker.Start(ctx, worker.Options{
			Config:   cfg.Subscriptions,
			Broker:   subBroker,
			Store:    s,
			Pool:     pool,
			Registry: registry,
		})
		if err != nil {
			return fmt.Errorf("start subscription workers: %w", err)
		}
	}
	if cfg.Reindex.Enabled {
		background.Add(1)
		go func() {
			defer background.Done()
			s.RunReindexJobs(ctx)
		}()
	}
	slog.Info("reindex jobs configured", "enabled", cfg.Reindex.Enabled)
	slog.Info("metrics configured", "enabled", cfg.Metrics.Enabled)
	if cfg.Export.Enabled {
		background.Add(1)
		go func() {
			defer background.Done()
			s.RunExportJobs(ctx)
		}()
	}
	slog.Info("export jobs configured", "enabled", cfg.Export.Enabled, "dir", cfg.Export.Dir,
		"workers", cfg.Export.Workers, "maxFileResources", cfg.Export.MaxFileResources, "retention", cfg.Export.Retention.String(),
		"clientIdHeader", cfg.Export.ClientIDHeader)
	// Log the effective search + write tunables so an operator can confirm overrides
	// took effect (docs/performance-tuning.md).
	slog.Info("search tuning",
		"probeCap", cfg.SearchProbeCap,
		"defaultPageSize", cfg.SearchDefaultPageSize,
		"maxPageSize", cfg.SearchMaxPageSize,
		"maxChainDepth", cfg.SearchMaxChainDepth,
		"planCacheMode", cfg.PlanCacheMode,
	)
	slog.Info("write tuning",
		"maxRowsPerStatement", cfg.WriteMaxRowsPerStatement,
		"maxRowsPerBundle", cfg.WriteMaxRowsPerBundle,
	)

	// igReady is set to 1 once all IGs finish loading.
	var igReady atomic.Int32
	if len(cfg.IGPackages) == 0 {
		igReady.Store(1)
	}

	var subHealth func() handler.SubscriptionHealth
	if subRuntime != nil {
		subHealth = func() handler.SubscriptionHealth {
			st := subRuntime.Health()
			return handler.SubscriptionHealth{
				Healthy: st.Healthy,
				Loops:   st.Loops,
				Listener: handler.SubscriptionListenerHealth{
					Healthy:           st.Listener.Healthy,
					Listening:         st.Listener.Listening,
					DisconnectedForMs: st.Listener.DisconnectedFor.Milliseconds(),
				},
			}
		}
	}
	router := handler.NewRouter(s, pool, registry, cfg.BaseURL, &igReady, handler.Options{
		ValidateOnWrite:              cfg.Validation.Profile,
		DisableBaseValidation:        !cfg.Validation.Base,
		ReferentialIntegrityEnforced: refIntegrity.OnWrite && refIntegrity.OnDelete,
		MaxRequestBodyBytes:          int64(cfg.MaxRequestBodyBytes),
		ReindexEnabled:               cfg.Reindex.Enabled,
		MetricsEnabled:               cfg.Metrics.Enabled,
		ExportEnabled:                cfg.Export.Enabled,
		ExportClientIDHeader:         cfg.Export.ClientIDHeader,
		SubscriptionHealth:           subHealth,
	})
	slog.Info("FHIR router initialized", "baseURL", cfg.BaseURL,
		"baseValidation", cfg.Validation.Base, "profileValidation", cfg.Validation.Profile,
		"refIntegrityOnWrite", cfg.Validation.ReferentialIntegrityOnWrite,
		"refIntegrityOnDelete", cfg.Validation.ReferentialIntegrityOnDelete,
		"igPackages", len(cfg.IGPackages))

	// Timeouts are configurable (SERVER_READ/WRITE/IDLE_TIMEOUT or server.*Timeout
	// in the config file): WriteTimeout bounds the whole handler execution, so the
	// default can cut long-but-legitimate requests (e.g. multi-MB transaction
	// bundles) AFTER they committed. Deployments ingesting large bundles should
	// raise it; 0 disables.
	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      router,
		ReadTimeout:  cfg.ReadTimeout,
		WriteTimeout: cfg.WriteTimeout,
		IdleTimeout:  cfg.IdleTimeout,
	}
	slog.Info("HTTP server timeouts configured",
		"readTimeout", cfg.ReadTimeout.String(), "writeTimeout", cfg.WriteTimeout.String(), "idleTimeout", cfg.IdleTimeout.String())

	// Start listening before IGs are loaded so liveness probes pass immediately
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		slog.Info("server listening", "addr", srv.Addr, "baseURL", cfg.BaseURL)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "err", err)
			cancel()
		}
	}()

	// Load IGs in the background — parallel downloads, one DB tx per package
	if len(cfg.IGPackages) > 0 {
		go func() {
			igOpts := ig.LoadOptions{
				RegistryURL: cfg.IGRegistryURL,
				ForceReload: cfg.IGForceReload,
				CacheDir:    cfg.IGCacheDir,
			}

			g, gctx := errgroup.WithContext(ctx)
			for _, spec := range cfg.IGPackages {
				spec := spec // capture
				g.Go(func() error {
					result, err := ig.LoadPackage(gctx, pool, registry, spec, igOpts)
					if err != nil {
						slog.Warn("IG package load failed (non-fatal)", "package", spec, "err", err)
						return nil // non-fatal: don't block other packages
					}
					if !result.AlreadyLoaded {
						slog.Info("IG package loaded",
							"package", spec,
							"searchParams", result.SearchParams,
							"profiles", result.Profiles,
						)
					}
					return nil
				})
			}

			if err := g.Wait(); err != nil {
				slog.Warn("IG loading encountered errors", "err", err)
			}

			igReady.Store(1)
			slog.Info("all IG packages ready")
		}()
	}

	select {
	case <-quit:
		slog.Info("shutdown signal received")
	case <-ctx.Done():
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	// Drain workers alongside HTTP so a slow HTTP drain cannot use up their budget.
	workersDone := make(chan struct{})
	go func() {
		defer close(workersDone)
		if subRuntime == nil {
			return
		}
		if werr := subRuntime.Shutdown(shutdownCtx); werr != nil {
			slog.Error("shutdown subscription workers", "err", werr)
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
			if cerr := subRuntime.WaitClosed(closeCtx); cerr != nil {
				slog.Warn("subscription deliverer close did not finish before exit", "err", cerr)
			}
			closeCancel()
		}
	}()
	err = srv.Shutdown(shutdownCtx)
	<-workersDone
	cancel()
	background.Wait()
	return err
}

func setupLogging(level string) {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l})))
}

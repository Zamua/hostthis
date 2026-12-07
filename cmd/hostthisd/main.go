// Package main wires the hostthis daemon: SSH server, HTTP server and storage,
// configured from flags and HOSTTHIS_* env.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	httppprof "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"github.com/Zamua/hostthis/internal/abuselog"
	"github.com/Zamua/hostthis/internal/cache"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Zamua/hostthis/internal/domain"
	httpapi "github.com/Zamua/hostthis/internal/http"
	"github.com/Zamua/hostthis/internal/metrics"
	"github.com/Zamua/hostthis/internal/screen"
	"github.com/Zamua/hostthis/internal/service"
	hostssh "github.com/Zamua/hostthis/internal/ssh"
	"github.com/Zamua/hostthis/internal/storage"
)

// version is the release tag, stamped by the image build.
var version = "dev"

func main() {
	// Before the flags: reading their env defaults can already fail.
	logger, err := newLogger(os.Stderr, os.Getenv("HOSTTHIS_LOG_FORMAT"))
	if err != nil {
		text, _ := newLogger(os.Stderr, "text")
		text.Error("config error", "err", err)
		os.Exit(2)
	}
	// Dependencies that use the log package write through the same handler.
	slog.SetDefault(logger)

	cfg, err := loadConfig(flag.CommandLine, os.Args[1:])
	if err != nil {
		logger.Error("config error", "err", err)
		os.Exit(2)
	}

	vars := pageVars{Apex: cfg.apex, Scheme: cfg.scheme, Mode: cfg.urlMode, Suffix: cfg.slugSuffix}
	if cfg.renderPagesDir != "" {
		if err := renderPages(cfg.renderPagesDir, cfg.landingPath, vars); err != nil {
			fatal(logger, "render pages", "err", err)
		}
		return
	}
	logger.Info("hostthisd starting", "version", version)
	abuse := abuselog.New(logger)

	// A CPU profile of the whole run, written to a file. The live /debug/pprof
	// routes listen only on the private metrics port (below), never the
	// public one.
	if cfg.cpuProfile != "" {
		f, err := os.Create(cfg.cpuProfile)
		if err != nil {
			fatal(logger, "cpuprofile", "err", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			fatal(logger, "cpuprofile", "err", err)
		}
		logger.Info("cpu profile: writing until shutdown", "path", cfg.cpuProfile)
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}

	if err := cfg.validate(); err != nil {
		fatal(logger, "config error", "err", err)
	}

	metadata, err := buildMetadata(cfg, logger)
	if err != nil {
		fatal(logger, "metadata backend", "err", err)
	}
	pasteRepo := metadata.Repo
	keyGateRepo := metadata.KeyGate
	blobUnit, err := buildBlobStore(cfg, logger)
	if err != nil {
		fatal(logger, "blob store", "err", err)
	}

	// Per-identity create admission (docs/spec/limits.md "Same-identity create
	// admission"): same-identity creates beyond the width queue BEFORE the
	// metadata commit, so a one-owner storm cannot amplify in the storage
	// tier's CAS layer. A repo decorator, so the upload service stays unaware.
	createGate := service.NewCreateAdmission(cfg.createAdmissionWidth)
	uploadSvc := service.NewUpload(service.GateCreates(pasteRepo, createGate), blobUnit)
	uploadSvc.Logger = logger
	manageSvc := service.NewManage(pasteRepo, blobUnit)
	manageSvc.Logger = logger

	appRooms := &service.OwnerRooms{Slugs: pasteRepo, Rooms: metadata.AppRooms, Now: time.Now}

	// Static-site archive deploys reuse the same blob store and per-identity
	// quota as pastes.
	deploySvc := service.NewDeploySite(pasteRepo, blobUnit)
	deploySvc.Logger = logger

	// Linked owners' uploads store their bytes in their pod (docs/spec/blobs.md "Pod
	// storage").
	pods := service.NewPods(pasteRepo)
	// A create mints its own and has the commit check the owner's link.
	manageSvc.UploadIDs = pods.UploadID
	deploySvc.UploadIDs = pods.UploadID

	uploadSvc.StagingDir = cfg.stagingDir
	manageSvc.StagingDir = cfg.stagingDir
	deploySvc.StagingDir = cfg.stagingDir

	screenGate := buildScreenGate(cfg, logger)
	uploadSvc.Screen = screenGate
	manageSvc.Screen = screenGate
	deploySvc.Screen = screenGate

	keyGate := service.NewKeyGate(keyGateRepo)
	keyGate.MaxFreshKeysPerSubnet = cfg.freshKeysPerSubnet
	keyGate.Window = cfg.freshKeysWindow
	// Whoami reports per-session subnet and budget info from the keygate.
	manageSvc.KeyGate = keyGate
	logger.Info("config: fresh key limit", "fresh_keys/subnet", cfg.freshKeysPerSubnet, "window", cfg.freshKeysWindow.String())

	denyGate := service.NewDenyGate(metadata.Denylist)
	denyGate.Logger = logger
	if cfg.sshAllow != nil {
		logger.Info("config: ssh allow-list", "entries", cfg.sshAllow.Len())
	}

	landing, err := readTemplate(cfg.landingPath, vars)
	if err != nil {
		logger.Warn("landing not loaded (apex will serve a stub)", "path", cfg.landingPath, "err", err)
	}
	notesPath := notesPathFor(cfg.landingPath)
	notes, err := readTemplate(notesPath, vars)
	if err != nil {
		logger.Warn("agent notes not loaded (/llms.txt will 404)", "path", notesPath, "err", err)
	}

	appsPath := appsPathFor(cfg.landingPath)
	appsPage, err := readTemplate(appsPath, vars)
	if err != nil {
		logger.Warn("apps page not loaded (/apps will 404)", "path", appsPath, "err", err)
	}

	uploadGate, err := buildUploadAdmission(cfg.uploads, logger)
	if err != nil {
		fatal(logger, "config error", "err", err)
	}
	logger.Info("config: ssh timeouts", "idle_timeout", cfg.sshIdleTimeout.String(), "max_session", cfg.sshMaxSession.String())

	build := buildURL(cfg, logger)

	// Decorators, so a write invalidates the edge cache for its slug while the
	// verb and deploy services stay cache-unaware (SPEC "Active invalidation:
	// CachePurger"). Noop unless a CDN is configured.
	cachePurger, purgerShutdown, err := buildCachePurger(cfg, logger)
	if err != nil {
		fatal(logger, "config error", "err", err)
	}
	exempt := purgeExempt(cfg.cacheSkipOwners)
	pasteMgr := service.NewCacheInvalidating(manageSvc, cachePurger, exempt)
	siteDeployer := service.NewSiteCacheInvalidating(deploySvc, cachePurger, exempt)

	// Own registry rather than the default one, so no collector arrives via a
	// dependency's init().
	metricsReg := prometheus.NewRegistry()
	metricsReg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	appMetrics := metrics.New(metricsReg)
	slog.SetDefault(slog.New(hostssh.CountPanics(logger.Handler(), appMetrics.RecordSSHPanic)))

	sshServer := &hostssh.Server{
		Addr:        cfg.sshAddr,
		HostKeyPath: filepath.Join(cfg.dataDir, "ssh_host_ed25519_key"),
		ApexDomain:  cfg.apex,
		Upload:      uploadSvc,
		Deploy:      siteDeployer,
		Manage:      pasteMgr,
		Pastes:      pasteRepo,
		Now:         time.Now,
		KeyGate:     keyGate,
		Denylist:    denyGate,
		Allow:       cfg.sshAllow,
		Abuse:       abuse,
		Uploads:     uploadGate,
		AppRooms:    appRooms,
		IdleTimeout: cfg.sshIdleTimeout,
		MaxSession:  cfg.sshMaxSession,
		BuildURL:    build,
		Pods:        pods,
		PodLinkURL: func(id, secret string) string {
			return cfg.scheme + "://" + cfg.apex + "/_solid/link/" + id + "?k=" + secret
		},
		Logger:        logger,
		Metrics:       appMetrics,
		ProxyProtocol: cfg.sshProxyProtocol,
	}

	// The public HTTP surface is the apex landing page and the health checks:
	// the Worker serves every paste, site and room.
	httpServer := &httpapi.Server{
		LandingHTML: landing,
		AppsHTML:    appsPage,
		AgentNotes:  notes,
		ApexDomain:  cfg.apex,
		Solid:       metadata.Solid,
		SlugSuffix:  cfg.slugSuffix,
		Color:       cfg.backendColor,
	}
	// Metrics and pprof listen on their OWN port, never the public one: the
	// public mux answers /healthz on any Host without auth, and /metrics there
	// would publish request rates and failure counts to anyone, while pprof
	// exposes stacks and heap contents. Explicit pprof routes rather than
	// importing net/http/pprof for its DefaultServeMux side effect.
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.HandlerFor(metricsReg, promhttp.HandlerOpts{}))
	metricsMux.HandleFunc("/debug/pprof/", httppprof.Index)
	metricsMux.HandleFunc("/debug/pprof/cmdline", httppprof.Cmdline)
	metricsMux.HandleFunc("/debug/pprof/profile", httppprof.Profile)
	metricsMux.HandleFunc("/debug/pprof/symbol", httppprof.Symbol)
	metricsMux.HandleFunc("/debug/pprof/trace", httppprof.Trace)
	metricsSrv := &http.Server{
		Addr:    cfg.metricsAddr,
		Handler: metricsMux,
		// Generous where the public server is strict: a 30s CPU profile or an
		// execution trace legitimately holds the response open far longer than
		// any public request may.
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	httpSrv := &http.Server{
		Addr:    cfg.httpAddr,
		Handler: httpServer.Handler(),
		// Bound the four axes a slow or hostile client could hold open. Reads
		// are tiny and writes are at most MaxPasteBytes, so these are generous
		// but never unbounded.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10, // 8 KiB
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	// The servers run concurrently; the first signalling event wins and tears
	// them all down.
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// Polls the operator denylist; sessions before its first load are admitted.
	go denyGate.Run(ctx)

	errs := make(chan error, 3)
	listenerFailed := false
	go func() { errs <- sshServer.ListenAndServe() }()
	go func() {
		logger.Info("http: listening", "addr", cfg.httpAddr)
		errs <- httpSrv.ListenAndServe()
	}()
	go func() {
		logger.Info("metrics: listening", "addr", cfg.metricsAddr)
		errs <- metricsSrv.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		logger.Info("signal received; shutting down")
	case err := <-errs:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "err", err)
			// A listener that died is a failure, so the process exits non-zero
			// after the drain below and the orchestrator sees a crash.
			listenerFailed = true
		}
	}

	shutdownCtx, scancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer scancel()
	if err := shutdownDaemon(
		shutdownCtx,
		20*time.Second,
		httpSrv,
		metricsSrv,
		sshServer,
	); err != nil {
		logger.Error("shutdown", "err", err)
	}
	// Last: the drain above can still queue purges.
	if err := purgerShutdown(shutdownCtx); err != nil {
		logger.Error("shutdown: cache purger", "err", err)
	}
	if listenerFailed {
		os.Exit(1)
	}
}

// buildUploadAdmission bounds concurrent uploads per process, since each holds
// an encoder and stream buffers (docs/spec/blobs.md "Upload admission").
func buildUploadAdmission(limits uploadLimits, logger *slog.Logger) (*hostssh.UploadAdmission, error) {
	gate, err := hostssh.NewUploadAdmission(limits.concurrency, limits.perKey, limits.wait)
	if err != nil {
		return nil, fmt.Errorf("HOSTTHIS_UPLOAD_CONCURRENCY / HOSTTHIS_UPLOAD_PER_KEY / HOSTTHIS_UPLOAD_WAIT: %w", err)
	}
	if err := gate.LimitPerNetwork(limits.perNetwork); err != nil {
		return nil, fmt.Errorf("HOSTTHIS_UPLOAD_PER_NETWORK: %w", err)
	}
	if err := gate.RequirePace(int64(limits.minBytesPerMinute), time.Minute); err != nil {
		return nil, fmt.Errorf("HOSTTHIS_UPLOAD_MIN_BYTES_PER_MINUTE: %w", err)
	}
	logger.Info("config: upload concurrency", "per_process", limits.concurrency, "per_key", limits.perKey,
		"per_network", limits.perNetwork, "wait", limits.wait.String(), "min_bytes_per_minute", limits.minBytesPerMinute)
	return gate, nil
}

// buildBlobStore returns the Worker payload store under the compression layer.
// The Worker holds in-flight upload bytes in memory, so its writes queue by weight
// (docs/spec/blobs.md "Worker upload admission").
func buildBlobStore(cfg config, logger *slog.Logger) (*storage.CompressedBlobStore, error) {
	base := cfg.workerEndpoint
	rt, err := workerTransport(cfg, storage.WorkerBlobTransport())
	if err != nil {
		return nil, err
	}
	bs, err := storage.NewWorkerBlobStore(base, &http.Client{Transport: rt})
	if err != nil {
		return nil, fmt.Errorf("HOSTTHIS_WORKER_ENDPOINT: %w", err)
	}
	bs.Logger = logger // each resent put, so bucket blips can be counted
	gated, err := storage.NewGatedBlobStore(bs, cfg.workerPutBudget, cfg.workerPutWait)
	if err != nil {
		return nil, fmt.Errorf("HOSTTHIS_WORKER_PUT_BUDGET_BYTES / HOSTTHIS_WORKER_PUT_WAIT: %w", err)
	}
	logger.Info("blobs: worker (zstd-compressed at rest)", "url", base, "put_budget_bytes", cfg.workerPutBudget, "wait", cfg.workerPutWait.String())
	blobs := storage.NewCompressedBlobStore(gated)
	blobs.SpillDir = cfg.stagingDir
	return blobs, nil
}

// buildCachePurger returns the configured CachePurger and the shutdown that
// sends what it still holds. The worker backend hands every purge to the
// Worker's purge queue (docs/spec/reads.md "Purge queue").
func buildCachePurger(cfg config, logger *slog.Logger) (service.CachePurger, func(context.Context) error, error) {
	if cfg.cacheBackend != "worker" {
		return cache.Noop{}, func(context.Context) error { return nil }, nil
	}
	rt, err := workerTransport(cfg, http.DefaultTransport)
	if err != nil {
		return nil, nil, err
	}
	logger.Info("cache: purges go to the worker's queue", "url", cfg.workerEndpoint)
	q := &cache.Queue{Endpoint: cfg.workerEndpoint, HTTPClient: &http.Client{Timeout: 10 * time.Second, Transport: rt}, Logger: logger}
	return q, q.Shutdown, nil
}

// purgeExempt reads HOSTTHIS_CACHE_SKIP_OWNERS, the comma-separated owner
// identities whose writes purge nothing (service.PurgeExempt).
func purgeExempt(raw string) service.PurgeExempt {
	listed := map[string]bool{}
	for id := range strings.SplitSeq(raw, ",") {
		if id = strings.TrimSpace(id); id != "" {
			listed[id] = true
		}
	}
	if len(listed) == 0 {
		return nil
	}
	return func(owner domain.Owner) bool { return listed[owner.String()] }
}

// buildURL returns the URL emitter for the configured URL shape, which
// validate has checked. Subdomain mode is required in production; path mode is
// dev-only (SPEC "Dev-only path mode").
func buildURL(cfg config, logger *slog.Logger) hostssh.URLBuilder {
	if strings.EqualFold(cfg.urlMode, "path") {
		logger.Warn("running in path mode - origin isolation is dev-only. " +
			"Production deploys MUST use --mode subdomain.")
	}
	return func(slug domain.Slug) string {
		u, _ := pasteURL(cfg.scheme, cfg.slugSuffix, cfg.apex, cfg.urlMode, slug.String())
		return u
	}
}

// pasteURL is the URL of the paste called slug: its own host in subdomain
// mode, a path on the apex in path mode. The landing page's examples use it
// too, with a placeholder for the slug.
func pasteURL(scheme, suffix, apex, mode, slug string) (string, error) {
	switch strings.ToLower(mode) {
	case "subdomain":
		return scheme + "://" + slug + suffix, nil
	case "path":
		return scheme + "://" + apex + "/p/" + slug, nil
	default:
		return "", fmt.Errorf("unknown --mode %q (want subdomain|path)", mode)
	}
}

// buildScreenGate wires pre-publish screening when HOSTTHIS_SCREEN_URL names
// a service (docs/spec/moderation.md "Pre-publish screening"); nil screens nothing.
func buildScreenGate(cfg config, logger *slog.Logger) *service.ScreenGate {
	if cfg.screenURL == "" {
		return nil
	}
	logger.Info("config: pre-publish screening", "url", cfg.screenURL, "exempt_keys", len(cfg.screenExempt))
	return &service.ScreenGate{
		Screener: &screen.Client{
			Base:  cfg.screenURL,
			Token: cfg.screenToken,
			HTTP:  &http.Client{Timeout: 25 * time.Second},
			// Spills go where the upload's own staging files go.
			SpillDir: cfg.stagingDir,
		},
		Exempt: cfg.screenExempt,
		Logger: logger,
	}
}

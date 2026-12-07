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
	"regexp"
	"runtime/pprof"
	"strconv"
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

	var (
		dataDir         = flag.String("data-dir", envOr("HOSTTHIS_DATA_DIR", "./data"), "where the ssh host key lives")
		sshAddr         = flag.String("ssh-addr", envOr("HOSTTHIS_SSH_ADDR", ":2222"), "ssh listen address")
		httpAddr        = flag.String("http-addr", envOr("HOSTTHIS_HTTP_ADDR", ":8080"), "http listen address")
		metricsAddr     = flag.String("metrics-addr", envOr("HOSTTHIS_METRICS_ADDR", ":9091"), "prometheus metrics listen address (never route this publicly)")
		apexDomain      = flag.String("apex-domain", os.Getenv("HOSTTHIS_APEX_DOMAIN"), "public apex (required; e.g. paste.example.com)")
		slugSuffix      = flag.String("slug-host-suffix", os.Getenv("HOSTTHIS_SLUG_HOST_SUFFIX"), "what follows the slug in an app's host (default \".<apex>\"; e.g. -staging.example.com)")
		urlMode         = flag.String("mode", envOr("HOSTTHIS_URL_MODE", "path"), "url mode: subdomain (prod) | path (dev)")
		scheme          = flag.String("scheme", envOr("HOSTTHIS_PUBLIC_SCHEME", "https"), "public URL scheme (https for prod, http for local dev)")
		landingPath     = flag.String("landing", envOr("HOSTTHIS_LANDING", "web/landing.html"), "path to apex landing HTML")
		freshKeysLimit  = flag.Int("fresh-keys-per-subnet", envParse("HOSTTHIS_FRESH_KEYS_PER_SUBNET", 20, strconv.Atoi, "an integer"), "max distinct new key fingerprints admitted per IP subnet per window")
		freshKeysWindow = flag.Duration("fresh-keys-window", envParse("HOSTTHIS_FRESH_KEYS_WINDOW", 24*time.Hour, time.ParseDuration, "a duration"), "rolling window for the Sybil rate limit on fresh keys")
		pagesDir        = flag.String("render-pages", "", "write the apex pages (index.html, apps.html, llms.txt), filled in for -apex-domain and -scheme, to this directory and exit")
		cpuProfile      = flag.String("cpuprofile", "", "write a CPU profile to this file until shutdown (local file; opens no network surface)")
	)
	flag.Parse()

	if *pagesDir != "" {
		vars := pageVars{Apex: *apexDomain, Scheme: *scheme, Mode: *urlMode, Suffix: slugHostSuffix(*apexDomain, *slugSuffix)}
		if err := renderPages(*pagesDir, *landingPath, vars); err != nil {
			fatal(logger, "render pages", "err", err)
		}
		return
	}
	logger.Info("hostthisd starting", "version", version)
	abuse := abuselog.New(logger)

	// A CPU profile of the whole run, written to a file. The live /debug/pprof
	// routes listen only on the private metrics port (below), never the
	// public one.
	if *cpuProfile != "" {
		f, err := os.Create(*cpuProfile)
		if err != nil {
			fatal(logger, "cpuprofile", "err", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			fatal(logger, "cpuprofile", "err", err)
		}
		logger.Info("cpu profile: writing until shutdown", "path", *cpuProfile)
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}

	if *apexDomain == "" {
		fatal(logger, "--apex-domain is required (or set HOSTTHIS_APEX_DOMAIN). Pass the public domain hostthis serves on, e.g. paste.example.com.")
	}

	metadata, err := buildMetadata(*apexDomain, logger)
	if err != nil {
		fatal(logger, "metadata backend", "err", err)
	}
	pasteRepo := metadata.Repo
	keyGateRepo := metadata.KeyGate
	blobUnit, err := buildBlobStore(logger)
	if err != nil {
		fatal(logger, "blob store", "err", err)
	}

	// Per-identity create admission (docs/SPEC.md "Same-identity create
	// admission"): same-identity creates beyond the width queue BEFORE the
	// metadata commit, so a one-owner storm cannot amplify in the storage
	// tier's CAS layer. A repo decorator, so the upload service stays unaware.
	admissionWidth := envParse("HOSTTHIS_CREATE_ADMISSION_WIDTH", service.DefaultCreateAdmissionWidth, strconv.Atoi, "an integer")
	if admissionWidth < 1 {
		fatal(logger, "HOSTTHIS_CREATE_ADMISSION_WIDTH must be >= 1", "got", admissionWidth)
	}
	createGate := service.NewCreateAdmission(admissionWidth)
	uploadSvc := service.NewUpload(service.GateCreates(pasteRepo, createGate), blobUnit)
	uploadSvc.Logger = logger // record background blob-finalize outcomes
	manageSvc := service.NewManage(pasteRepo, blobUnit)
	manageSvc.Logger = logger

	appRooms := &service.OwnerRooms{Slugs: pasteRepo, Rooms: metadata.AppRooms, Now: time.Now}

	// Static-site archive deploys reuse the same blob store and per-identity
	// quota as pastes.
	deploySvc := service.NewDeploySite(pasteRepo, blobUnit)
	deploySvc.Logger = logger

	// Linked owners' uploads store their bytes in their pod (docs/SPEC.md "Pod
	// storage").
	pods := service.NewPods(pasteRepo)
	// A create mints its own and has the commit check the owner's link.
	manageSvc.UploadIDs = pods.UploadID
	deploySvc.UploadIDs = pods.UploadID

	// Upload spill files; "" is the OS temp dir.
	stagingDir := os.Getenv("HOSTTHIS_STAGING_DIR")
	uploadSvc.StagingDir = stagingDir
	manageSvc.StagingDir = stagingDir
	deploySvc.StagingDir = stagingDir

	screenGate, err := buildScreenGate(logger)
	if err != nil {
		fatal(logger, "config error", "err", err)
	}
	uploadSvc.Screen = screenGate
	manageSvc.Screen = screenGate
	deploySvc.Screen = screenGate

	keyGate := service.NewKeyGate(keyGateRepo)
	keyGate.MaxFreshKeysPerSubnet = *freshKeysLimit
	keyGate.Window = *freshKeysWindow
	// Whoami reports per-session subnet and budget info from the keygate.
	manageSvc.KeyGate = keyGate
	logger.Info("config: fresh key limit", "fresh_keys/subnet", *freshKeysLimit, "window", freshKeysWindow.String())

	denyGate := service.NewDenyGate(metadata.Denylist)
	denyGate.Logger = logger
	sshAllow, err := sshAllowList(os.Getenv("HOSTTHIS_SSH_ALLOW"))
	if err != nil {
		fatal(logger, "HOSTTHIS_SSH_ALLOW", "err", err)
	}
	if sshAllow != nil {
		logger.Info("config: ssh allow-list", "entries", sshAllow.Len())
	}

	vars := pageVars{Apex: *apexDomain, Scheme: *scheme, Mode: *urlMode, Suffix: slugHostSuffix(*apexDomain, *slugSuffix)}
	landing, err := readTemplate(*landingPath, vars)
	if err != nil {
		logger.Warn("landing not loaded (apex will serve a stub)", "path", *landingPath, "err", err)
	}
	notesPath := notesPathFor(*landingPath)
	notes, err := readTemplate(notesPath, vars)
	if err != nil {
		logger.Warn("agent notes not loaded (/llms.txt will 404)", "path", notesPath, "err", err)
	}

	appsPath := appsPathFor(*landingPath)
	appsPage, err := readTemplate(appsPath, vars)
	if err != nil {
		logger.Warn("apps page not loaded (/apps will 404)", "path", appsPath, "err", err)
	}

	uploadGate, err := buildUploadAdmission(logger)
	if err != nil {
		fatal(logger, "config error", "err", err)
	}

	sshIdle, sshMax, err := sshConnectionBounds(logger, uploadGate.Wait())
	if err != nil {
		fatal(logger, "config error", "err", err)
	}

	build := buildURL(*scheme, slugHostSuffix(*apexDomain, *slugSuffix), *apexDomain, *urlMode, logger)

	// Decorators, so a write invalidates the edge cache for its slug while the
	// verb and deploy services stay cache-unaware (SPEC "Active invalidation:
	// CachePurger"). Noop unless a CDN is configured.
	cachePurger, purgerShutdown, err := buildCachePurger(logger)
	if err != nil {
		fatal(logger, "config error", "err", err)
	}
	exempt := purgeExempt(os.Getenv("HOSTTHIS_CACHE_SKIP_OWNERS"))
	pasteMgr := service.NewCacheInvalidating(manageSvc, cachePurger, exempt)
	siteDeployer := service.NewSiteCacheInvalidating(deploySvc, cachePurger, exempt)

	// Own registry rather than the default one, so no collector arrives via a
	// dependency's init().
	metricsReg := prometheus.NewRegistry()
	metricsReg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	appMetrics := metrics.New(metricsReg)

	sshServer := &hostssh.Server{
		Addr:        *sshAddr,
		HostKeyPath: filepath.Join(*dataDir, "ssh_host_ed25519_key"),
		ApexDomain:  *apexDomain,
		Upload:      uploadSvc,
		Deploy:      siteDeployer,
		Manage:      pasteMgr,
		Pastes:      pasteRepo,
		Now:         time.Now,
		KeyGate:     keyGate,
		Denylist:    denyGate,
		Allow:       sshAllow,
		Abuse:       abuse,
		Uploads:     uploadGate,
		AppRooms:    appRooms,
		IdleTimeout: sshIdle,
		MaxSession:  sshMax,
		BuildURL:    build,
		Pods:        pods,
		PodLinkURL: func(id, secret string) string {
			return *scheme + "://" + *apexDomain + "/_solid/link/" + id + "?k=" + secret
		},
		Logger:        logger,
		Metrics:       appMetrics,
		ProxyProtocol: envTrue("HOSTTHIS_SSH_PROXY_PROTOCOL"),
	}

	// The public HTTP surface is the apex landing page and the health checks:
	// the Worker serves every paste, site and room.
	httpServer := &httpapi.Server{
		LandingHTML: landing,
		AppsHTML:    appsPage,
		AgentNotes:  notes,
		ApexDomain:  *apexDomain,
		Solid:       metadata.Solid,
		SlugSuffix:  slugHostSuffix(*apexDomain, *slugSuffix),
		Color:       envOr("HOSTTHIS_BACKEND_COLOR", ""),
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
		Addr:    *metricsAddr,
		Handler: metricsMux,
		// Generous where the public server is strict: a 30s CPU profile or an
		// execution trace legitimately holds the response open far longer than
		// any public request may.
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	httpSrv := &http.Server{
		Addr:    *httpAddr,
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
		logger.Info("http: listening", "addr", *httpAddr)
		errs <- httpSrv.ListenAndServe()
	}()
	go func() {
		logger.Info("metrics: listening", "addr", *metricsAddr)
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
		uploadSvc.WaitFinalize,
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

const (
	defaultWorkerPutBudget   = 16 << 20
	defaultWorkerPutWait     = 30 * time.Second
	defaultUploadConcurrency = 8
	defaultUploadPerKey      = 4
	defaultUploadPerNetwork  = 4
	// An admitted upload's least pace while the server waits on it.
	defaultUploadMinBytesPerMinute = 32 << 10
	defaultUploadWait              = 30 * time.Second
	defaultSSHIdleTimeout          = 5 * time.Minute
	defaultSSHMaxSession           = 2 * time.Hour
)

// sshConnectionBounds reads how long an SSH connection may stay silent and
// how long it may last in total (docs/SPEC.md "Connection limits").
func sshConnectionBounds(logger *slog.Logger, uploadWait time.Duration) (idle, max time.Duration, err error) {
	idle = envParse("HOSTTHIS_SSH_IDLE_TIMEOUT", defaultSSHIdleTimeout, time.ParseDuration, "a duration")
	max = envParse("HOSTTHIS_SSH_MAX_SESSION", defaultSSHMaxSession, time.ParseDuration, "a duration")
	if idle <= 0 || max <= 0 {
		return 0, 0, fmt.Errorf("HOSTTHIS_SSH_IDLE_TIMEOUT / HOSTTHIS_SSH_MAX_SESSION: must be positive, got %s and %s", idle, max)
	}
	// A queued upload is silent while it waits for its slot.
	if idle <= uploadWait {
		return 0, 0, fmt.Errorf("HOSTTHIS_SSH_IDLE_TIMEOUT: %s must exceed the upload wait limit %s", idle, uploadWait)
	}
	logger.Info("config: ssh timeouts", "idle_timeout", idle.String(), "max_session", max.String())
	return idle, max, nil
}

// buildUploadAdmission bounds concurrent uploads per process, since each holds
// an encoder and stream buffers (docs/SPEC.md "Upload admission").
func buildUploadAdmission(logger *slog.Logger) (*hostssh.UploadAdmission, error) {
	limit := envParse("HOSTTHIS_UPLOAD_CONCURRENCY", defaultUploadConcurrency, strconv.Atoi, "an integer")
	wait := envParse("HOSTTHIS_UPLOAD_WAIT", defaultUploadWait, time.ParseDuration, "a duration")
	perKey := envParse("HOSTTHIS_UPLOAD_PER_KEY", min(defaultUploadPerKey, limit), strconv.Atoi, "an integer")
	gate, err := hostssh.NewUploadAdmission(limit, perKey, wait)
	if err != nil {
		return nil, fmt.Errorf("HOSTTHIS_UPLOAD_CONCURRENCY / HOSTTHIS_UPLOAD_PER_KEY / HOSTTHIS_UPLOAD_WAIT: %w", err)
	}
	perNetwork := envParse("HOSTTHIS_UPLOAD_PER_NETWORK", min(defaultUploadPerNetwork, limit), strconv.Atoi, "an integer")
	if err := gate.LimitPerNetwork(perNetwork); err != nil {
		return nil, fmt.Errorf("HOSTTHIS_UPLOAD_PER_NETWORK: %w", err)
	}
	minBytes := envParse("HOSTTHIS_UPLOAD_MIN_BYTES_PER_MINUTE", defaultUploadMinBytesPerMinute, strconv.Atoi, "an integer")
	if err := gate.RequirePace(int64(minBytes), time.Minute); err != nil {
		return nil, fmt.Errorf("HOSTTHIS_UPLOAD_MIN_BYTES_PER_MINUTE: %w", err)
	}
	logger.Info("config: upload concurrency", "per_process", limit, "per_key", perKey, "per_network", perNetwork, "wait", wait.String(), "min_bytes_per_minute", minBytes)
	return gate, nil
}

// buildBlobStore returns the Worker payload store under the compression layer.
// The Worker holds in-flight upload bytes in memory, so its writes queue by weight
// (docs/SPEC.md "Worker upload admission").
func buildBlobStore(logger *slog.Logger) (*storage.CompressedBlobStore, error) {
	base := envOr("HOSTTHIS_WORKER_ENDPOINT", "")
	rt, err := workerTransport(base, storage.WorkerBlobTransport())
	if err != nil {
		return nil, err
	}
	bs, err := storage.NewWorkerBlobStore(base, &http.Client{Transport: rt})
	if err != nil {
		return nil, fmt.Errorf("HOSTTHIS_WORKER_ENDPOINT: %w", err)
	}
	bs.Logger = logger // each resent put, so bucket blips can be counted
	budget := envParse("HOSTTHIS_WORKER_PUT_BUDGET_BYTES", defaultWorkerPutBudget,
		func(v string) (int64, error) { return strconv.ParseInt(v, 10, 64) }, "an integer")
	wait := envParse("HOSTTHIS_WORKER_PUT_WAIT", defaultWorkerPutWait, time.ParseDuration, "a duration")
	gated, err := storage.NewGatedBlobStore(bs, budget, wait)
	if err != nil {
		return nil, fmt.Errorf("HOSTTHIS_WORKER_PUT_BUDGET_BYTES / HOSTTHIS_WORKER_PUT_WAIT: %w", err)
	}
	logger.Info("blobs: worker (zstd-compressed at rest)", "url", base, "put_budget_bytes", budget, "wait", wait.String())
	blobs := storage.NewCompressedBlobStore(gated)
	blobs.SpillDir = os.Getenv("HOSTTHIS_STAGING_DIR")
	return blobs, nil
}

// buildCachePurger reads HOSTTHIS_CACHE_BACKEND and returns the configured
// CachePurger, defaulting to Noop, and the shutdown that sends what it still
// holds. The worker backend hands every purge to the Worker's purge queue at
// HOSTTHIS_WORKER_ENDPOINT (docs/SPEC.md "Purge queue").
func buildCachePurger(logger *slog.Logger) (service.CachePurger, func(context.Context) error, error) {
	backend := strings.ToLower(envOr("HOSTTHIS_CACHE_BACKEND", "noop"))
	switch backend {
	case "", "noop":
		return cache.Noop{}, func(context.Context) error { return nil }, nil
	case "worker":
		base := envOr("HOSTTHIS_WORKER_ENDPOINT", "")
		if base == "" {
			return nil, nil, errors.New("HOSTTHIS_CACHE_BACKEND=worker requires HOSTTHIS_WORKER_ENDPOINT")
		}
		rt, err := workerTransport(base, http.DefaultTransport)
		if err != nil {
			return nil, nil, err
		}
		logger.Info("cache: purges go to the worker's queue", "url", base)
		q := &cache.Queue{Endpoint: base, HTTPClient: &http.Client{Timeout: 10 * time.Second, Transport: rt}, Logger: logger}
		return q, q.Shutdown, nil
	default:
		return nil, nil, fmt.Errorf("unknown HOSTTHIS_CACHE_BACKEND %q (want noop|worker)", backend)
	}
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

// slugHostSuffix is what follows the slug in an app's host: ".<apex>" unless a
// flat suffix is named, for a deployment whose certificate covers one level.
func slugHostSuffix(apex, flat string) string {
	if flat = strings.ToLower(strings.TrimSpace(flat)); flat != "" {
		return flat
	}
	return "." + apex
}

// buildURL returns the URL emitter for a scheme, mode, slug host suffix and
// apex. Subdomain mode is required in production; path mode is dev-only (SPEC
// "Dev-only path mode").
func buildURL(scheme, suffix, apex, mode string, logger *slog.Logger) hostssh.URLBuilder {
	if _, err := pasteURL(scheme, suffix, apex, mode, ""); err != nil {
		fatal(logger, "config error", "err", err)
	}
	if strings.EqualFold(mode, "path") {
		logger.Warn("running in path mode - origin isolation is dev-only. " +
			"Production deploys MUST use --mode subdomain.")
	}
	return func(slug domain.Slug) string {
		u, _ := pasteURL(scheme, suffix, apex, mode, slug.String())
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

// envTrue reports whether key is set to "true", case-insensitively.
func envTrue(key string) bool {
	return strings.EqualFold(os.Getenv(key), "true")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envParse reads key through parse, or returns fallback when it is unset.
//
// A malformed value is a configuration ERROR, not a reason to fall back:
// silently substituting the default leaves the startup log confirming a value
// the operator never got. Exits because these are read during flag setup,
// before there is anywhere to return an error to.
func envParse[T any](key string, fallback T, parse func(string) (T, error), want string) T {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := parse(v)
	if err != nil {
		slog.Error("config error", "err", fmt.Sprintf("%s=%q is not %s", key, v, want))
		os.Exit(2)
	}
	return n
}

// sshAllowList parses HOSTTHIS_SSH_ALLOW, comma-separated key fingerprints and
// CIDR prefixes in the denylist's entry format. Empty means no allow-list. An
// entry that does not parse is an error rather than skipped: a typo must not
// lock the operator out silently or let everyone in.
func sshAllowList(raw string) (*domain.Denylist, error) {
	var entries []domain.DenyEntry
	for item := range strings.SplitSeq(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			entries = append(entries, domain.DenyEntry{Entry: item})
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	list := domain.NewDenylist(entries)
	if list.Len() != len(entries) {
		return nil, fmt.Errorf("%d of %d entries are neither a SHA256: fingerprint nor a CIDR prefix",
			len(entries)-list.Len(), len(entries))
	}
	return &list, nil
}

var keyFingerprint = regexp.MustCompile(`^SHA256:[0-9a-f]{64}$`)

// buildScreenGate wires pre-publish screening when HOSTTHIS_SCREEN_URL names
// a service (docs/SPEC.md "Pre-publish screening"); nil screens nothing.
func buildScreenGate(logger *slog.Logger) (*service.ScreenGate, error) {
	base := os.Getenv("HOSTTHIS_SCREEN_URL")
	if base == "" {
		return nil, nil
	}
	exempt := map[string]bool{}
	for item := range strings.SplitSeq(os.Getenv("HOSTTHIS_SCREEN_EXEMPT"), ",") {
		item = strings.TrimPrefix(strings.TrimSpace(item), domain.IdentityKeyPrefix)
		if item == "" {
			continue
		}
		if !keyFingerprint.MatchString(item) {
			return nil, fmt.Errorf("HOSTTHIS_SCREEN_EXEMPT: %q is not a SHA256: key fingerprint", item)
		}
		exempt[item] = true
	}
	logger.Info("config: pre-publish screening", "url", base, "exempt_keys", len(exempt))
	return &service.ScreenGate{
		Screener: &screen.Client{
			Base:  base,
			Token: os.Getenv("HOSTTHIS_SCREEN_TOKEN"),
			HTTP:  &http.Client{Timeout: 25 * time.Second},
			// Spills go where the upload's own staging files go.
			SpillDir: os.Getenv("HOSTTHIS_STAGING_DIR"),
		},
		Exempt: exempt,
		Logger: logger,
	}, nil
}

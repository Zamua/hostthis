// Every setting of the daemon, from flags and HOSTTHIS_* env. Nothing else
// reads the environment, except main for HOSTTHIS_LOG_FORMAT, which it needs
// to report a bad setting.

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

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

type config struct {
	dataDir, landingPath              string
	sshAddr, httpAddr, metricsAddr    string
	apex, slugSuffix, urlMode, scheme string
	// renderPagesDir, when set, makes the process write the apex pages and exit.
	renderPagesDir, cpuProfile string

	workerEndpoint, workerToken string
	workerPutBudget             int64
	workerPutWait               time.Duration

	uploads uploadLimits

	freshKeysPerSubnet   int
	freshKeysWindow      time.Duration
	createAdmissionWidth int
	// stagingDir holds upload spill files; "" is the OS temp dir.
	stagingDir string

	sshIdleTimeout, sshMaxSession time.Duration
	sshProxyProtocol              bool
	sshAllowRaw                   string
	// sshAllow is sshAllowRaw parsed by validate; nil admits everyone.
	sshAllow *domain.Denylist

	cacheBackend, cacheSkipOwners string

	screenURL, screenToken, screenExemptRaw string
	// screenExempt is screenExemptRaw parsed by validate.
	screenExempt map[string]bool

	backendColor string
}

type uploadLimits struct {
	concurrency, perKey, perNetwork, minBytesPerMinute int
	wait                                               time.Duration
}

// loadConfig reads every setting. An error is a value that does not parse;
// validate says whether the settings make sense.
//
// A malformed value is a configuration ERROR, not a reason to fall back:
// silently substituting the default leaves the startup log confirming a value
// the operator never got.
func loadConfig(flags *flag.FlagSet, args []string) (config, error) {
	var env envReader
	c := config{
		workerEndpoint: os.Getenv("HOSTTHIS_WORKER_ENDPOINT"),
		workerToken:    os.Getenv("HOSTTHIS_WORKER_TOKEN"),
		workerPutBudget: envValue(&env, "HOSTTHIS_WORKER_PUT_BUDGET_BYTES", int64(defaultWorkerPutBudget),
			func(v string) (int64, error) { return strconv.ParseInt(v, 10, 64) }, "an integer"),
		workerPutWait:        env.duration("HOSTTHIS_WORKER_PUT_WAIT", defaultWorkerPutWait),
		createAdmissionWidth: env.int("HOSTTHIS_CREATE_ADMISSION_WIDTH", service.DefaultCreateAdmissionWidth),
		stagingDir:           os.Getenv("HOSTTHIS_STAGING_DIR"),
		sshIdleTimeout:       env.duration("HOSTTHIS_SSH_IDLE_TIMEOUT", defaultSSHIdleTimeout),
		sshMaxSession:        env.duration("HOSTTHIS_SSH_MAX_SESSION", defaultSSHMaxSession),
		sshProxyProtocol:     strings.EqualFold(os.Getenv("HOSTTHIS_SSH_PROXY_PROTOCOL"), "true"),
		sshAllowRaw:          os.Getenv("HOSTTHIS_SSH_ALLOW"),
		cacheBackend:         strings.ToLower(envOr("HOSTTHIS_CACHE_BACKEND", "noop")),
		cacheSkipOwners:      os.Getenv("HOSTTHIS_CACHE_SKIP_OWNERS"),
		screenURL:            os.Getenv("HOSTTHIS_SCREEN_URL"),
		screenToken:          os.Getenv("HOSTTHIS_SCREEN_TOKEN"),
		screenExemptRaw:      os.Getenv("HOSTTHIS_SCREEN_EXEMPT"),
		backendColor:         os.Getenv("HOSTTHIS_BACKEND_COLOR"),
	}
	c.uploads.concurrency = env.int("HOSTTHIS_UPLOAD_CONCURRENCY", defaultUploadConcurrency)
	// The per-key and per-network defaults never exceed a smaller limit.
	c.uploads.perKey = env.int("HOSTTHIS_UPLOAD_PER_KEY", min(defaultUploadPerKey, c.uploads.concurrency))
	c.uploads.perNetwork = env.int("HOSTTHIS_UPLOAD_PER_NETWORK", min(defaultUploadPerNetwork, c.uploads.concurrency))
	c.uploads.minBytesPerMinute = env.int("HOSTTHIS_UPLOAD_MIN_BYTES_PER_MINUTE", defaultUploadMinBytesPerMinute)
	c.uploads.wait = env.duration("HOSTTHIS_UPLOAD_WAIT", defaultUploadWait)

	flags.StringVar(&c.dataDir, "data-dir", envOr("HOSTTHIS_DATA_DIR", "./data"), "where the ssh host key lives")
	flags.StringVar(&c.sshAddr, "ssh-addr", envOr("HOSTTHIS_SSH_ADDR", ":2222"), "ssh listen address")
	flags.StringVar(&c.httpAddr, "http-addr", envOr("HOSTTHIS_HTTP_ADDR", ":8080"), "http listen address")
	flags.StringVar(&c.metricsAddr, "metrics-addr", envOr("HOSTTHIS_METRICS_ADDR", ":9091"), "prometheus metrics listen address (never route this publicly)")
	flags.StringVar(&c.apex, "apex-domain", os.Getenv("HOSTTHIS_APEX_DOMAIN"), "public apex (required; e.g. paste.example.com)")
	flags.StringVar(&c.slugSuffix, "slug-host-suffix", os.Getenv("HOSTTHIS_SLUG_HOST_SUFFIX"), "what follows the slug in an app's host (default \".<apex>\"; e.g. -staging.example.com)")
	flags.StringVar(&c.urlMode, "mode", envOr("HOSTTHIS_URL_MODE", "path"), "url mode: subdomain (prod) | path (dev)")
	flags.StringVar(&c.scheme, "scheme", envOr("HOSTTHIS_PUBLIC_SCHEME", "https"), "public URL scheme (https for prod, http for local dev)")
	flags.StringVar(&c.landingPath, "landing", envOr("HOSTTHIS_LANDING", "web/landing.html"), "path to apex landing HTML")
	flags.IntVar(&c.freshKeysPerSubnet, "fresh-keys-per-subnet", env.int("HOSTTHIS_FRESH_KEYS_PER_SUBNET", 20), "max distinct new key fingerprints admitted per IP subnet per window")
	flags.DurationVar(&c.freshKeysWindow, "fresh-keys-window", env.duration("HOSTTHIS_FRESH_KEYS_WINDOW", 24*time.Hour), "rolling window for the Sybil rate limit on fresh keys")
	flags.StringVar(&c.renderPagesDir, "render-pages", "", "write the apex pages (index.html, apps.html, llms.txt), filled in for -apex-domain and -scheme, to this directory and exit")
	flags.StringVar(&c.cpuProfile, "cpuprofile", "", "write a CPU profile to this file until shutdown (local file; opens no network surface)")
	if env.err != nil {
		return config{}, env.err
	}
	if err := flags.Parse(args); err != nil {
		return config{}, err
	}
	c.slugSuffix = slugHostSuffix(c.apex, c.slugSuffix)
	return c, nil
}

var keyFingerprint = regexp.MustCompile(`^SHA256:[0-9a-f]{64}$`)

// validate refuses settings the daemon cannot serve under, naming the setting.
// The upload and put queue limits are checked by the types they configure.
func (c *config) validate() error {
	if c.apex == "" {
		return errors.New("--apex-domain is required (or set HOSTTHIS_APEX_DOMAIN). Pass the public domain hostthis serves on, e.g. paste.example.com")
	}
	if c.workerEndpoint == "" {
		return errors.New("HOSTTHIS_WORKER_ENDPOINT is required")
	}
	if _, err := pasteURL(c.scheme, c.slugSuffix, c.apex, c.urlMode, ""); err != nil {
		return err
	}
	if c.createAdmissionWidth < 1 {
		return fmt.Errorf("HOSTTHIS_CREATE_ADMISSION_WIDTH must be >= 1, got %d", c.createAdmissionWidth)
	}
	// docs/spec/urls-identity.md "Connection limits". A queued upload is silent while it
	// waits for its slot.
	if c.sshIdleTimeout <= 0 || c.sshMaxSession <= 0 {
		return fmt.Errorf("HOSTTHIS_SSH_IDLE_TIMEOUT / HOSTTHIS_SSH_MAX_SESSION: must be positive, got %s and %s", c.sshIdleTimeout, c.sshMaxSession)
	}
	if c.sshIdleTimeout <= c.uploads.wait {
		return fmt.Errorf("HOSTTHIS_SSH_IDLE_TIMEOUT: %s must exceed the upload wait limit %s", c.sshIdleTimeout, c.uploads.wait)
	}
	switch c.cacheBackend {
	case "noop", "worker":
	default:
		return fmt.Errorf("unknown HOSTTHIS_CACHE_BACKEND %q (want noop|worker)", c.cacheBackend)
	}
	var err error
	if c.sshAllow, err = sshAllowList(c.sshAllowRaw); err != nil {
		return fmt.Errorf("HOSTTHIS_SSH_ALLOW: %w", err)
	}
	if c.screenURL != "" {
		if c.screenExempt, err = screenExemptKeys(c.screenExemptRaw); err != nil {
			return fmt.Errorf("HOSTTHIS_SCREEN_EXEMPT: %w", err)
		}
	}
	return nil
}

// slugHostSuffix is what follows the slug in an app's host: ".<apex>" unless a
// flat suffix is named, for a deployment whose certificate covers one level.
func slugHostSuffix(apex, flat string) string {
	if flat = strings.ToLower(strings.TrimSpace(flat)); flat != "" {
		return flat
	}
	return "." + apex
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

// screenExemptKeys parses HOSTTHIS_SCREEN_EXEMPT, comma-separated key
// fingerprints; one bad entry refuses the whole setting.
func screenExemptKeys(raw string) (map[string]bool, error) {
	exempt := map[string]bool{}
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.TrimPrefix(strings.TrimSpace(item), domain.IdentityKeyPrefix)
		if item == "" {
			continue
		}
		if !keyFingerprint.MatchString(item) {
			return nil, fmt.Errorf("%q is not a SHA256: key fingerprint", item)
		}
		exempt[item] = true
	}
	return exempt, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envReader reads typed settings, keeping the first that does not parse.
type envReader struct{ err error }

func envValue[T any](r *envReader, key string, fallback T, parse func(string) (T, error), want string) T {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	parsed, err := parse(v)
	if err != nil {
		if r.err == nil {
			r.err = fmt.Errorf("%s=%q is not %s", key, v, want)
		}
		return fallback
	}
	return parsed
}

func (r *envReader) int(key string, fallback int) int {
	return envValue(r, key, fallback, strconv.Atoi, "an integer")
}

func (r *envReader) duration(key string, fallback time.Duration) time.Duration {
	return envValue(r, key, fallback, time.ParseDuration, "a duration")
}

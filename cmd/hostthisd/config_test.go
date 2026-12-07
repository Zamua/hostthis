package main

import (
	"flag"
	"io"
	"strings"
	"testing"
)

func loadForTest(args ...string) (config, error) {
	flags := flag.NewFlagSet("hostthisd", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return loadConfig(flags, args)
}

// envConfig is the config the daemon would load from the test's environment.
func envConfig(t *testing.T) config {
	t.Helper()
	cfg, err := loadForTest()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

// validEnv sets the two settings with no default.
func validEnv(t *testing.T) {
	t.Setenv("HOSTTHIS_APEX_DOMAIN", "example.com")
	t.Setenv("HOSTTHIS_WORKER_ENDPOINT", "http://worker.invalid")
}

func TestAFlagOverridesItsEnvironmentVariable(t *testing.T) {
	t.Setenv("HOSTTHIS_APEX_DOMAIN", "env.example.com")
	t.Setenv("HOSTTHIS_SSH_ADDR", ":1111")
	cfg, err := loadForTest("--apex-domain", "flag.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.apex != "flag.example.com" || cfg.sshAddr != ":1111" || cfg.slugSuffix != ".flag.example.com" {
		t.Fatalf("apex %q, ssh %q, suffix %q", cfg.apex, cfg.sshAddr, cfg.slugSuffix)
	}
}

func TestAMalformedValueNamesItsSetting(t *testing.T) {
	for _, key := range []string{"HOSTTHIS_UPLOAD_CONCURRENCY", "HOSTTHIS_WORKER_PUT_BUDGET_BYTES", "HOSTTHIS_SSH_MAX_SESSION", "HOSTTHIS_FRESH_KEYS_WINDOW"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "lots")
			if _, err := loadForTest(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("error = %v, want one naming %s", err, key)
			}
		})
	}
}

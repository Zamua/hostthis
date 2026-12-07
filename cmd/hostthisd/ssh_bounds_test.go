package main

import (
	"testing"
	"time"
)

// Defaults apply when unset, overrides are honored, and a value that is not
// positive or does not exceed the upload wait stops startup.
func TestSSHConnectionBounds(t *testing.T) {
	validEnv(t)

	cfg := envConfig(t)
	if err := cfg.validate(); err != nil || cfg.sshIdleTimeout != 5*time.Minute || cfg.sshMaxSession != 2*time.Hour {
		t.Fatalf("defaults = %s, %s, %v; want 5m, 2h", cfg.sshIdleTimeout, cfg.sshMaxSession, err)
	}

	t.Setenv("HOSTTHIS_SSH_IDLE_TIMEOUT", "90s")
	t.Setenv("HOSTTHIS_SSH_MAX_SESSION", "10m")
	cfg = envConfig(t)
	if err := cfg.validate(); err != nil || cfg.sshIdleTimeout != 90*time.Second || cfg.sshMaxSession != 10*time.Minute {
		t.Fatalf("overrides = %s, %s, %v; want 90s, 10m", cfg.sshIdleTimeout, cfg.sshMaxSession, err)
	}

	for _, tc := range []struct{ idle, max string }{{"0s", "1h"}, {"-1s", "1h"}, {"5m", "0s"}, {"30s", "1h"}, {"10s", "1h"}} {
		t.Setenv("HOSTTHIS_SSH_IDLE_TIMEOUT", tc.idle)
		t.Setenv("HOSTTHIS_SSH_MAX_SESSION", tc.max)
		cfg = envConfig(t)
		if err := cfg.validate(); err == nil {
			t.Fatalf("idle %q max %q accepted", tc.idle, tc.max)
		}
	}
}

package main

import (
	"log/slog"
	"maps"
	"strings"
	"testing"
)

func TestBuildScreenGate(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	listed, bare := "SHA256:"+strings.Repeat("a", 64), "SHA256:"+strings.Repeat("b", 64)

	validEnv(t)
	t.Setenv("HOSTTHIS_SCREEN_URL", "")
	t.Setenv("HOSTTHIS_SCREEN_EXEMPT", listed)
	cfg := envConfig(t)
	if err := cfg.validate(); err != nil || buildScreenGate(cfg, logger) != nil {
		t.Fatalf("without a URL: %v, want no error and no gate", err)
	}

	t.Setenv("HOSTTHIS_SCREEN_URL", "http://screen.invalid")
	t.Setenv("HOSTTHIS_SCREEN_EXEMPT", " key:"+listed+", ,"+bare+",")
	cfg = envConfig(t)
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	gate := buildScreenGate(cfg, logger)
	if want := map[string]bool{listed: true, bare: true}; gate.Screener == nil || !maps.Equal(gate.Exempt, want) {
		t.Fatalf("exempt = %v, want %v with a screener", gate.Exempt, want)
	}

	// One bad entry refuses the whole setting.
	t.Setenv("HOSTTHIS_SCREEN_EXEMPT", listed+",SHA256:short")
	cfg = envConfig(t)
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "HOSTTHIS_SCREEN_EXEMPT") {
		t.Fatalf("error = %v, want one naming HOSTTHIS_SCREEN_EXEMPT", err)
	}
}

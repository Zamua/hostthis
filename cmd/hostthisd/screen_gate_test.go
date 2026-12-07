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

	t.Setenv("HOSTTHIS_SCREEN_URL", "")
	t.Setenv("HOSTTHIS_SCREEN_EXEMPT", listed)
	if gate, err := buildScreenGate(logger); err != nil || gate != nil {
		t.Fatalf("without a URL = (%v, %v), want no gate", gate, err)
	}

	t.Setenv("HOSTTHIS_SCREEN_URL", "http://screen.invalid")
	t.Setenv("HOSTTHIS_SCREEN_EXEMPT", " key:"+listed+", ,"+bare+",")
	gate, err := buildScreenGate(logger)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{listed: true, bare: true}; gate.Screener == nil || !maps.Equal(gate.Exempt, want) {
		t.Fatalf("exempt = %v, want %v with a screener", gate.Exempt, want)
	}

	// One bad entry refuses the whole setting.
	t.Setenv("HOSTTHIS_SCREEN_EXEMPT", listed+",SHA256:short")
	if _, err := buildScreenGate(logger); err == nil || !strings.Contains(err.Error(), "HOSTTHIS_SCREEN_EXEMPT") {
		t.Fatalf("error = %v, want one naming HOSTTHIS_SCREEN_EXEMPT", err)
	}
}

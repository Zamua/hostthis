package ssh_test

import (
	"github.com/Zamua/hostthis/internal/service"
	hostssh "github.com/Zamua/hostthis/internal/ssh"
	"strings"
	"testing"
)

// TestCreate_QROnStderr_URLOnStdout pins the create contract: the URL is the
// ONLY thing on stdout, so a `slug=$(... | ssh -T host)` capture stays clean,
// while the QR renders on stderr.
func TestCreate_QROnStderr_URLOnStdout(t *testing.T) {
	s := startStack(t)
	stdout, stderr, exit := s.run("", []byte("<!doctype html><h1>qr</h1>"))
	if exit != 0 {
		t.Fatalf("exit: %d (stderr: %q)", exit, stderr)
	}
	// stdout is exactly the URL line: one line, no QR characters.
	url := strings.TrimSpace(stdout)
	if !strings.Contains(url, "/p/") {
		t.Fatalf("stdout should be a paste URL, got %q", stdout)
	}
	if strings.Count(strings.TrimRight(stdout, "\n"), "\n") != 0 {
		t.Fatalf("stdout should be a single URL line, got %q", stdout)
	}
	if strings.ContainsAny(stdout, qrGlyphs) {
		t.Fatalf("QR glyphs leaked onto stdout: %q", stdout)
	}
	// stderr carries the QR block.
	if !strings.ContainsAny(stderr, qrGlyphs) {
		t.Fatalf("stderr should contain a rendered QR code, got %q", stderr)
	}
}

// TestVerbURL_Existing pins `url <slug>`: the URL on stdout, no QR, exit 0, and
// byte-identical to what create returned.
func TestVerbURL_Existing(t *testing.T) {
	s := startStack(t)
	createOut, _, _ := s.run("", []byte("<!doctype html><h1>u</h1>"))
	wantURL := strings.TrimSpace(createOut)
	slug := extractSlug(wantURL)

	stdout, stderr, exit := s.run("url "+slug, nil)
	if exit != 0 {
		t.Fatalf("exit: %d (stderr: %q)", exit, stderr)
	}
	if got := strings.TrimSpace(stdout); got != wantURL {
		t.Fatalf("url stdout = %q, want %q", got, wantURL)
	}
	if strings.ContainsAny(stdout, qrGlyphs) || strings.ContainsAny(stderr, qrGlyphs) {
		t.Fatalf("url verb must not render a QR (stdout=%q stderr=%q)", stdout, stderr)
	}
}

// TestVerbQR_Existing pins `qr <slug>` mirroring create: URL on stdout, QR on
// stderr.
func TestVerbQR_Existing(t *testing.T) {
	s := startStack(t)
	createOut, _, _ := s.run("", []byte("<!doctype html><h1>q</h1>"))
	wantURL := strings.TrimSpace(createOut)
	slug := extractSlug(wantURL)

	stdout, stderr, exit := s.run("qr "+slug, nil)
	if exit != 0 {
		t.Fatalf("exit: %d (stderr: %q)", exit, stderr)
	}
	if got := strings.TrimSpace(stdout); got != wantURL {
		t.Fatalf("qr stdout = %q, want %q", got, wantURL)
	}
	if strings.ContainsAny(stdout, qrGlyphs) {
		t.Fatalf("QR glyphs leaked onto stdout: %q", stdout)
	}
	if !strings.ContainsAny(stderr, qrGlyphs) {
		t.Fatalf("qr verb should render a QR on stderr, got %q", stderr)
	}
}

// TestVerbURLQR_Missing pins that a well-formed but nonexistent slug returns
// the standard not-found (exit 4) for both verbs, the same shape as every other
// missing-slug path, so existence is not probeable.
func TestVerbURLQR_Missing(t *testing.T) {
	s := startStack(t)
	const ghost = "abcdefgh" // valid slug shape, never uploaded
	for _, verb := range []string{"url", "qr"} {
		stdout, stderr, exit := s.run(verb+" "+ghost, nil)
		if exit != 4 {
			t.Fatalf("%s missing: exit = %d, want 4 (stderr %q)", verb, exit, stderr)
		}
		if !strings.Contains(stderr, hostssh.UserLine(service.ErrNotFound)) {
			t.Fatalf("%s missing: stderr = %q, want not-found", verb, stderr)
		}
		if strings.TrimSpace(stdout) != "" {
			t.Fatalf("%s missing: stdout should be empty, got %q", verb, stdout)
		}
	}
}

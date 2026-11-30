package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The shipped templates carry no hostname or scheme of their own: filled for
// a private http deployment, neither page names the public one.
func TestShippedPagesFillForAnotherDeployment(t *testing.T) {
	dir := t.TempDir()
	if err := renderPages(dir, "../../web/landing.html", "hostthis-1", "http"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index.html", "llms.txt"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		page := string(b)
		for _, bad := range []string{"{{", "hostthis.dev", "https://hostthis-1", "https://<slug>"} {
			if strings.Contains(page, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
		if !strings.Contains(page, "ssh hostthis-1") {
			t.Errorf("%s never says ssh hostthis-1", name)
		}
	}
}

func TestRenderPagesNeedsAnApex(t *testing.T) {
	if err := renderPages(t.TempDir(), "../../web/landing.html", "", "https"); err == nil {
		t.Fatal("rendered with no apex")
	}
}

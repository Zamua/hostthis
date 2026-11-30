package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The apex's own pages are templates: {{APEX}} stands wherever a hostname
// appears and {{SCHEME}} before every URL on it, so a page never advertises a
// domain or a scheme this deployment does not serve.
func fillTemplate(b []byte, apex, scheme string) []byte {
	return []byte(strings.NewReplacer("{{APEX}}", apex, "{{SCHEME}}", scheme).Replace(string(b)))
}

// readTemplate reads one of the apex's pages, filled in.
func readTemplate(path, apex, scheme string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return fillTemplate(b, apex, scheme), nil
}

// notesPathFor is the agent notes (/llms.txt), kept beside the landing page.
func notesPathFor(landingPath string) string {
	return filepath.Join(filepath.Dir(landingPath), "llms.txt")
}

// renderPages writes the apex's pages, filled in, to dir as index.html and
// llms.txt, for a host that serves them as static files in front of the
// Worker rather than from hostthisd's HTTP listener.
func renderPages(dir, landingPath, apex, scheme string) error {
	if apex == "" {
		return fmt.Errorf("render pages: no apex domain")
	}
	pages := map[string]string{"index.html": landingPath, "llms.txt": notesPathFor(landingPath)}
	for name, src := range pages {
		b, err := readTemplate(src, apex, scheme)
		if err != nil {
			return fmt.Errorf("render pages: %w", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return fmt.Errorf("render pages: %w", err)
		}
	}
	return nil
}

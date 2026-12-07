package main

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
)

// pageVars is what the apex's own pages are filled in with: this
// deployment's apex, scheme, URL mode and slug host suffix.
type pageVars struct {
	Apex, Scheme, Mode, Suffix string
}

// The apex's own pages are templates, so a page never advertises a domain,
// scheme or URL shape this deployment does not serve:
//
//	{{APEX}}       wherever a hostname appears
//	{{SCHEME}}     before a URL on the apex
//	{{PASTE_URL}}  a paste's URL in this URL mode, "<slug>" for its slug
//
// An HTML page gets the slug placeholder escaped.
func fillTemplate(b []byte, v pageVars, isHTML bool) ([]byte, error) {
	slug := "<slug>"
	if isHTML {
		slug = html.EscapeString(slug)
	}
	paste, err := pasteURL(v.Scheme, v.Suffix, v.Apex, v.Mode, slug)
	if err != nil {
		return nil, err
	}
	r := strings.NewReplacer("{{APEX}}", v.Apex, "{{SCHEME}}", v.Scheme, "{{PASTE_URL}}", paste)
	return []byte(r.Replace(string(b))), nil
}

// readTemplate reads one of the apex's pages, filled in.
func readTemplate(path string, v pageVars) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return fillTemplate(b, v, strings.HasSuffix(path, ".html"))
}

// notesPathFor is the agent notes (/llms.txt), kept beside the landing page.
func notesPathFor(landingPath string) string {
	return filepath.Join(filepath.Dir(landingPath), "llms.txt")
}

// appsPathFor is the hosted-apps page (/apps), kept beside the landing page.
func appsPathFor(landingPath string) string {
	return filepath.Join(filepath.Dir(landingPath), "apps.html")
}

// renderPages writes the apex's pages, filled in, to dir as index.html,
// apps.html and llms.txt, for a host that serves them as static files in front of the
// Worker rather than from hostthisd's HTTP listener.
func renderPages(dir, landingPath string, v pageVars) error {
	if v.Apex == "" {
		return fmt.Errorf("render pages: no apex domain")
	}
	pages := map[string]string{
		"index.html": landingPath,
		"apps.html":  appsPathFor(landingPath),
		"llms.txt":   notesPathFor(landingPath),
	}
	for name, src := range pages {
		b, err := readTemplate(src, v)
		if err != nil {
			return fmt.Errorf("render pages: %w", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return fmt.Errorf("render pages: %w", err)
		}
	}
	return nil
}

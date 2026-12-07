package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func renderShipped(t *testing.T, v pageVars) map[string]string {
	t.Helper()
	dir := t.TempDir()
	if err := renderPages(dir, "../../web/landing.html", v); err != nil {
		t.Fatal(err)
	}
	pages := map[string]string{}
	for _, name := range []string{"index.html", "apps.html", "llms.txt"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		pages[name] = string(b)
		if strings.Contains(pages[name], "{{") {
			t.Errorf("%s keeps a placeholder", name)
		}
	}
	return pages
}

// A private path-mode deployment over http: the shipped pages name only it,
// and show pastes under /p/ on the apex.
func TestShippedPagesFillForAPathModeDeployment(t *testing.T) {
	v := pageVars{Apex: "hostthis-1", Scheme: "http", Mode: "path", Suffix: ".hostthis-1"}
	for name, page := range renderShipped(t, v) {
		// The browser-tab instance is a fixed public link, as the repo is.
		page = strings.ReplaceAll(page, "unkernel.hostthis.dev", "")
		for _, bad := range []string{"hostthis.dev", "https://hostthis-1", "https://&lt;slug", "https://<slug", "slug>.hostthis-1", "slug&gt;.hostthis-1"} {
			if strings.Contains(page, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
		if !strings.Contains(page, "ssh hostthis-1") {
			t.Errorf("%s never says ssh hostthis-1", name)
		}
	}
	pages := renderShipped(t, v)
	if !strings.Contains(pages["llms.txt"], "http://hostthis-1/p/<slug>") {
		t.Error("llms.txt does not show a path-mode paste URL")
	}
	if !strings.Contains(pages["index.html"], "http://hostthis-1/p/&lt;slug&gt;") {
		t.Error("index.html does not show a path-mode paste URL")
	}
}

// The public deployment's pages show a paste on its own host, as before.
func TestShippedPagesFillForTheSubdomainDeployment(t *testing.T) {
	pages := renderShipped(t, pageVars{Apex: "hostthis.dev", Scheme: "https", Mode: "subdomain", Suffix: ".hostthis.dev"})
	if !strings.Contains(pages["llms.txt"], "`https://<slug>.hostthis.dev`") {
		t.Error("llms.txt does not show a subdomain paste URL")
	}
	if !strings.Contains(pages["apps.html"], "https://&lt;slug&gt;.hostthis.dev/api/") {
		t.Error("apps.html does not show the rooms URL on a paste's host")
	}
	if strings.Contains(pages["index.html"], "/p/") {
		t.Error("index.html shows a path-mode URL")
	}
}

func TestRenderPagesRefusesAnIncompleteConfig(t *testing.T) {
	for _, v := range []pageVars{
		{Apex: "", Scheme: "https", Mode: "subdomain"},
		{Apex: "x.test", Scheme: "https", Mode: "bogus"},
	} {
		if err := renderPages(t.TempDir(), "../../web/landing.html", v); err == nil {
			t.Errorf("rendered with %+v", v)
		}
	}
}

// The apex pages' inline style is web/manpage.css, the look they share with the
// tab page; `make styles` copies it in.
func TestApexPagesCarryTheSharedStyle(t *testing.T) {
	css, err := os.ReadFile("../../web/manpage.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"web/landing.html", "web/apps.html"} {
		page, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		_, after, ok := strings.Cut(string(page), "<style>\n")
		inline, _, closed := strings.Cut(after, "</style>")
		if !ok || !closed {
			t.Fatalf("%s has no <style> block", path)
		}
		if inline != string(css) {
			t.Errorf("%s's style differs from web/manpage.css: run make styles", path)
		}
	}
}

// The README, the landing page and llms.txt describe the same service, so they
// carry the same sections in the same order (AGENTS.md "Docs parity"). Each
// intentional difference is listed here, with its reason.
var sectionsOnlyIn = map[string]map[string]string{
	"web/landing.html": {"see also": "the landing links back to the repo"},
	"web/llms.txt": {
		"acceptable use": "the rules an agent checks before publishing",
		"for ai agents":  "instructions addressed to agents",
	},
}

var sectionsLeftOut = map[string]map[string]string{
	"web/llms.txt": {"name": "its title and summary are the name"},
}

func docSections(t *testing.T, path string, heading *regexp.Regexp) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", path))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range heading.FindAllStringSubmatch(string(b), -1) {
		out = append(out, strings.ToLower(strings.TrimSpace(m[1])))
	}
	return out
}

func TestDocsCarryTheSameSections(t *testing.T) {
	markdown := regexp.MustCompile(`(?m)^## (.+)$`)
	readme := docSections(t, "README.md", markdown)
	for path, heading := range map[string]*regexp.Regexp{
		"web/landing.html": regexp.MustCompile(`<h2>([^<]+)</h2>`),
		"web/llms.txt":     markdown,
	} {
		var want, got []string
		for _, s := range readme {
			if _, out := sectionsLeftOut[path][s]; !out {
				want = append(want, s)
			}
		}
		for _, s := range docSections(t, path, heading) {
			if _, only := sectionsOnlyIn[path][s]; !only {
				got = append(got, s)
			}
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s sections differ from README.md's (add the section, or list it with a reason):\n got  %q\n want %q", path, got, want)
		}
	}
}

// The apps page is the same sections as docs/APPS.md.
func TestAppsDocsCarryTheSameSections(t *testing.T) {
	want := docSections(t, "docs/APPS.md", regexp.MustCompile(`(?m)^## (.+)$`))
	got := docSections(t, "web/apps.html", regexp.MustCompile(`<h2>([^<]+)</h2>`))
	if strings.Join(got, "|") != strings.Join(append(want, "see also"), "|") {
		t.Errorf("web/apps.html sections differ from docs/APPS.md's:\n got  %q\n want %q", got, want)
	}
}

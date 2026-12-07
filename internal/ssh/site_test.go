package ssh_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
	hostssh "github.com/Zamua/hostthis/internal/ssh"
	"github.com/Zamua/hostthis/internal/worker"
)

const siteIndex = "<!doctype html><h1>home</h1>"

// docs/spec/sites.md "Immutable paths", from the upload to the header the Worker
// serves.
func TestSite_ImmutablePaths(t *testing.T) {
	s := startStack(t, withSites())
	stdout, stderr, exit := s.run("", makeSiteArchive(t, map[string]string{
		"dist/index.html":          siteIndex,
		"dist/assets/x.js":         "console.log('x')",
		"dist/assets/page.html":    "<h1>page</h1>",
		"dist/.hostthis-immutable": "assets/\n",
	}))
	if exit != 0 {
		t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
	}
	base := strings.TrimSpace(stdout)
	for _, c := range []struct {
		path  string
		code  int
		cache string
	}{
		{"/assets/x.js", 200, "public, max-age=31536000, immutable"},
		{"/", 200, "public, no-cache"},
		{"/assets/page.html", 200, "public, no-cache"},
	} {
		resp, _ := httpGet(t, base+c.path)
		if resp.StatusCode != c.code {
			t.Errorf("GET %s: code %d, want %d", c.path, resp.StatusCode, c.code)
		}
		if got := resp.Header.Get("Cache-Control"); got != c.cache {
			t.Errorf("GET %s: Cache-Control %q, want %q", c.path, got, c.cache)
		}
	}
	// The list is not published: its path falls back to the index as any miss.
	if _, body := getBody(t, base+"/.hostthis-immutable"); body != siteIndex {
		t.Errorf("GET /.hostthis-immutable: %q, want the root index", body)
	}
}

// A gzip-tar piped with no verb and no flag deploys a site; a plain file on
// the same server is still a paste. Site files serve with their content-type
// and the sandbox headers, route-shaped misses fall back to the root index,
// asset-shaped misses 404, an in-place redeploy keeps the URL, and a foreign
// redeploy is not-found and leaves the site untouched.
func TestSite_DeployAndServe(t *testing.T) {
	s := startStack(t, withSites())
	arc := makeSiteArchive(t, map[string]string{
		"index.html":  siteIndex,
		"about.html":  "<h1>about</h1>",
		"css/app.css": "body{color:teal}",
		"js/app.js":   "console.log('app')",
	})
	stdout, stderr, exit := s.run("", arc)
	if exit != 0 {
		t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
	}
	base := strings.TrimSpace(stdout)
	slug := extractSlug(stdout)
	if !strings.HasPrefix(base, s.httpURL+"/p/") || slug == "" {
		t.Fatalf("stdout doesn't look like a URL: %q (stderr %q)", stdout, stderr)
	}
	// Only the site path narrates "site: N file(s)".
	if !strings.Contains(stderr, "site:") {
		t.Fatalf("archive should route to the site path, stderr %q", stderr)
	}

	t.Run("FilesServeWithTypeAndSandbox", func(t *testing.T) {
		for _, c := range []struct{ path, body, ctype string }{
			{"", siteIndex, "text/html; charset=utf-8"},
			{"/about.html", "<h1>about</h1>", "text/html; charset=utf-8"},
			{"/css/app.css", "body{color:teal}", "text/css; charset=utf-8"},
			{"/js/app.js", "console.log('app')", "text/javascript; charset=utf-8"},
		} {
			resp, body := httpGet(t, base+c.path)
			if code := resp.StatusCode; code != 200 || body != c.body {
				t.Fatalf("GET %s: code %d body %q, want 200 %q", c.path, code, body, c.body)
			}
			if ct := resp.Header.Get("Content-Type"); ct != c.ctype {
				t.Fatalf("GET %s content-type: got %q, want %q", c.path, ct, c.ctype)
			}
			if resp.Header.Get("X-Frame-Options") != "DENY" {
				t.Fatalf("GET %s missing sandbox header", c.path)
			}
		}
	})

	t.Run("RouteMissServesRootIndex_AssetMiss404s", func(t *testing.T) {
		// A route-shaped miss (no extension, or ".html") serves the ROOT
		// index.html with a 200 so a client-side router can render the route.
		for _, p := range []string{"/about-page", "/does-not-exist.html", "/users/42"} {
			if code, body := getBody(t, base+p); code != 200 || body != siteIndex {
				t.Fatalf("GET route %s: code %d body %q, want 200 + root index", p, code, body)
			}
		}
		// Never index.html served as JS.
		if code, _ := getBody(t, base+"/assets/nope.js"); code != 404 {
			t.Fatalf("missing asset: got %d, want 404", code)
		}
	})

	t.Run("PlainFileIsStillAPaste", func(t *testing.T) {
		out, errOut, exit := s.run("", []byte("<!doctype html><p>sibling paste</p>"))
		if exit != 0 || strings.Contains(errOut, "site:") {
			t.Fatalf("plain file should route to the paste path: exit %d stderr %q", exit, errOut)
		}
		url := strings.TrimSpace(out)
		if url == base {
			t.Fatalf("paste and site got the same slug %q", base)
		}
		resp, body := httpGet(t, url)
		if code := resp.StatusCode; code != 200 || body != "<!doctype html><p>sibling paste</p>" {
			t.Fatalf("paste GET: code %d body %q", code, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("paste content-type: got %q", ct)
		}
	})

	t.Run("ForeignRedeployIsNotFoundAndSiteUnchanged", func(t *testing.T) {
		other, _ := newKeyClient(t, s.sshAddr)
		hijack := makeSiteArchive(t, map[string]string{"index.html": "<h1>hijacked</h1>"})
		_, errOut, exit := s.runOn(other, slug, hijack)
		if exit != hostssh.ExitNotFound {
			t.Fatalf("foreign re-deploy: exit %d stderr %q, want not-found (%d)", exit, errOut, hostssh.ExitNotFound)
		}
		if code, body := getBody(t, base); code != 200 || body != siteIndex {
			t.Fatalf("site after rejected foreign re-deploy: code %d body %q, want unchanged", code, body)
		}
	})

	t.Run("InPlaceRedeployKeepsURLServesNewBytes", func(t *testing.T) {
		v2 := makeSiteArchive(t, map[string]string{
			"index.html":  "<!doctype html><h1>v2 CHANGED</h1>",
			"css/app.css": "body{color:green}",
			"new.html":    "<h1>brand new file</h1>",
		})
		out, errOut, exit := s.run(slug, v2)
		if exit != 0 || !strings.Contains(errOut, "site:") || strings.Contains(errOut, "not found") {
			t.Fatalf("in-place site update: exit %d stderr %q", exit, errOut)
		}
		if got := strings.TrimSpace(out); got != base {
			t.Fatalf("in-place update changed the URL: got %q, want %q", got, base)
		}
		for p, want := range map[string]string{
			"":             "<!doctype html><h1>v2 CHANGED</h1>",
			"/css/app.css": "body{color:green}",
			"/new.html":    "<h1>brand new file</h1>",
		} {
			if code, body := getBody(t, base+p); code != 200 || body != want {
				t.Fatalf("GET %s after update: code %d body %q, want %q", p, code, body, want)
			}
		}
	})
}

// slugPurger records the slugs purged through the decorators.
type slugPurger struct {
	mu    sync.Mutex
	slugs []string
}

func (p *slugPurger) PurgePaste(slug domain.Slug) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slugs = append(p.slugs, slug.String())
	return nil
}

func (p *slugPurger) PurgeRemoved(slug domain.Slug) error { return p.PurgePaste(slug) }

func (p *slugPurger) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.slugs
	p.slugs = nil
	return out
}

// Every write that changes what a site or knowledge base serves purges its
// slug: an in-place redeploy and a delete.
func TestSite_RedeployAndDeletePurge(t *testing.T) {
	purger := &slugPurger{}
	s := startStack(t, withSites(), withPurger(purger))
	for name, files := range map[string]map[string]string{
		"site":           {"index.html": siteIndex},
		"knowledge base": {"README.md": "# notes\n"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, exit := s.run("", makeSiteArchive(t, files))
			if exit != 0 {
				t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
			}
			slug := extractSlug(stdout)
			purger.take()

			_, stderr, exit = s.run(slug, makeSiteArchive(t, files))
			if exit != 0 {
				t.Fatalf("redeploy exit %d: stderr %q", exit, stderr)
			}
			// The redeploy names the version it made.
			if !strings.Contains(stderr, name+": 1 file(s), ") || !strings.Contains(stderr, ", v2.\n") {
				t.Fatalf("redeploy should report v2, stderr %q", stderr)
			}
			if got := purger.take(); !slices.Equal(got, []string{slug}) {
				t.Fatalf("redeploy purged %v, want [%s]", got, slug)
			}
			if _, stderr, exit := s.run("delete "+slug, nil); exit != 0 {
				t.Fatalf("delete exit %d: stderr %q", exit, stderr)
			}
			if got := purger.take(); !slices.Contains(got, slug) {
				t.Fatalf("delete purged %v, want %s", got, slug)
			}
		})
	}
}

// directoryBlindRepo hides directory artifacts from the manage service, so a
// site delete takes the site-delete fallback.
type directoryBlindRepo struct{ *worker.PasteRepo }

func (r directoryBlindRepo) Get(s domain.Slug) (domain.Paste, error) {
	p, err := r.PasteRepo.Get(s)
	if err == nil && p.Kind.IsDirectory() {
		return domain.Paste{}, domain.ErrNotFound
	}
	return p, err
}

// The site-delete fallback, taken when the paste delete answers not found,
// purges the slug too.
func TestSite_FallbackDeletePurges(t *testing.T) {
	purger := &slugPurger{}
	s := startStack(t, withSites(), withPurger(purger),
		withManageRepo(func(r *worker.PasteRepo) service.PasteAdmin { return directoryBlindRepo{r} }))
	stdout, stderr, exit := s.run("", makeSiteArchive(t, map[string]string{"index.html": siteIndex}))
	if exit != 0 {
		t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
	}
	slug := extractSlug(stdout)
	purger.take()
	if _, stderr, exit := s.run("delete "+slug, nil); exit != 0 {
		t.Fatalf("delete exit %d: stderr %q", exit, stderr)
	}
	if got := purger.take(); !slices.Equal(got, []string{slug}) {
		t.Fatalf("fallback delete purged %v, want [%s]", got, slug)
	}
	if code, _ := getBody(t, s.httpURL+"/p/"+slug); code != 404 {
		t.Fatalf("site after delete: code %d, want 404", code)
	}
}

// The update path's gzip-magic peek leaves a plain-HTML paste update alone:
// the version still bumps, the URL is unchanged and the new body is served.
func TestSite_PasteUpdateSurvivesGzipPeek(t *testing.T) {
	s := startStack(t, withSites())
	out1, err1, exit1 := s.run("", []byte("<!doctype html><p>v1 paste</p>"))
	if exit1 != 0 || strings.Contains(err1, "site:") {
		t.Fatalf("create paste: exit %d stderr %q", exit1, err1)
	}
	base := strings.TrimSpace(out1)
	out2, err2, exit2 := s.run(extractSlug(out1), []byte("<!doctype html><p>v2 paste UPDATED</p>"))
	if exit2 != 0 || !strings.Contains(err2, "saved") {
		t.Fatalf("paste update: exit %d stderr %q", exit2, err2)
	}
	if got := strings.TrimSpace(out2); got != base {
		t.Fatalf("paste update changed the URL: got %q want %q", got, base)
	}
	if code, body := getBody(t, base); code != 200 || body != "<!doctype html><p>v2 paste UPDATED</p>" {
		t.Fatalf("paste body after update: code %d body %q", code, body)
	}
}

// An archive with no root index.html deploys as a knowledge base whatever it
// holds: the shell serves the root, a .md path serves raw under ?raw=1, and
// every other file serves as a site's would.
func TestKnowledgeBase_DeployAndServe(t *testing.T) {
	s := startStack(t, withSites())
	arc := makeSiteArchive(t, map[string]string{
		"README.md":      "# notes\n",
		"guide/setup.md": "# setup\n",
		"data.json":      "{}",
	})
	stdout, stderr, exit := s.run("", arc)
	if exit != 0 {
		t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
	}
	// The deploy names the shape it landed as, so a base of notes is not
	// reported back as a site.
	if !strings.Contains(stderr, "knowledge base: 3 file(s), 18B, v1.") {
		t.Fatalf("deploy should narrate a knowledge base, stderr %q", stderr)
	}
	base := strings.TrimSpace(stdout)
	if code, body := getBody(t, base); code != 200 || !strings.Contains(body, "/_hostthis/kb.js") {
		t.Fatalf("root: code %d body %q, want the knowledge base shell", code, body)
	}
	if code, body := getBody(t, base+"/guide/setup.md?raw=1"); code != 200 || body != "# setup\n" {
		t.Fatalf("raw markdown: code %d body %q", code, body)
	}
	if code, body := getBody(t, base+"/data.json"); code != 200 || body != "{}" {
		t.Fatalf("non-markdown file: code %d body %q", code, body)
	}
}

// `list` shows deployed sites in both the table and -o json. A site counts
// against the same quota as pastes, so an owner who cannot see it can never
// free what it holds.
func TestSite_ListIncludesSites(t *testing.T) {
	s := startStack(t, withSites())
	s.run("", []byte("<!doctype html><p>a text paste</p>"))
	if _, stderr, _ := s.run("", makeSiteArchive(t, map[string]string{"index.html": siteIndex})); !strings.Contains(stderr, "site:") {
		t.Fatalf("expected a site deploy, stderr=%q", stderr)
	}

	stdout, _, _ := s.run("list", nil)
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 3 { // header + paste + site
		t.Fatalf("expected header + 2 rows, got %d:\n%s", len(lines), stdout)
	}
	var siteRow string
	for _, ln := range lines[1:] {
		if strings.Contains(ln, "site") {
			siteRow = ln
		}
	}
	if siteRow == "" {
		t.Fatalf("no site row (kind=site) in list output:\n%s", stdout)
	}
	// A directory is a paste, so it is versioned and shows a version like
	// any other.
	if f := strings.Fields(siteRow); f[len(f)-2] != "v1" {
		t.Fatalf("site VERS column should be 'v1', got %q in %q", f[len(f)-2], siteRow)
	}

	jsonOut, _, _ := s.run("list -o json", nil)
	var items []struct {
		Slug          string `json:"slug"`
		Kind          string `json:"kind"`
		SizeBytes     int    `json:"size_bytes"`
		ServedVersion *int   `json:"served_version"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &items); err != nil {
		t.Fatalf("list -o json not an array: %v\n%q", err, jsonOut)
	}
	var site, paste int
	for _, it := range items {
		if it.ServedVersion == nil {
			t.Fatalf("%s %s served_version should be non-null", it.Kind, it.Slug)
		}
		if it.Kind == "site" {
			site++
			if *it.ServedVersion != 1 || it.SizeBytes <= 0 {
				t.Fatalf("site row: served_version %d size_bytes %d", *it.ServedVersion, it.SizeBytes)
			}
		} else {
			paste++
		}
	}
	if site != 1 || paste != 1 {
		t.Fatalf("want 1 site + 1 paste in json, got site=%d paste=%d", site, paste)
	}
}

// A site archive is not held to the paste input cap: one whose compressed
// stream passes HardRawByteCap deploys and redeploys in place.
func TestSite_ArchiveOverPasteInputCap(t *testing.T) {
	s := startStack(t, withSites())
	var empty bytes.Buffer
	gz := gzip.NewWriter(&empty)
	_ = gz.Close()
	pad := bytes.Repeat(empty.Bytes(), domain.HardRawByteCap/empty.Len()+1)
	arc := append(pad, makeSiteArchive(t, map[string]string{"index.html": siteIndex})...)

	stdout, stderr, exit := s.run("", arc)
	if exit != 0 {
		t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
	}
	slug := extractSlug(stdout)
	if _, stderr, exit := s.run(slug, arc); exit != 0 {
		t.Fatalf("redeploy exit %d: stderr %q", exit, stderr)
	}
	if resp, body := httpGet(t, strings.TrimSpace(stdout)); resp.StatusCode != 200 || body != siteIndex {
		t.Fatalf("GET site: code %d body %q", resp.StatusCode, body)
	}
}

// A site file with a recorded size answers single byte ranges, a full read
// advertises them, and a stale If-Range falls back to the whole file.
func TestSite_ByteRanges(t *testing.T) {
	s := startStack(t, withSites())
	audio := strings.Repeat("0123456789", 300_000)
	stdout, stderr, exit := s.run("", makeSiteArchive(t, map[string]string{
		"index.html":            siteIndex,
		"assets/lectures/a.m4a": audio,
	}))
	if exit != 0 {
		t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
	}
	url := strings.TrimSpace(stdout) + "/assets/lectures/a.m4a"
	get := func(headers ...string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", url, nil)
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	full, body := get()
	if full.StatusCode != 200 || body != audio || full.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("full read: %d, %d bytes, Accept-Ranges %q", full.StatusCode, len(body), full.Header.Get("Accept-Ranges"))
	}
	etag := full.Header.Get("ETag")
	n := len(audio)
	for _, c := range []struct {
		name, header, ifRange string
		status                int
		contentRange, body    string
	}{
		{"middle", "bytes=1000000-1000099", "", 206, fmt.Sprintf("bytes 1000000-1000099/%d", n), audio[1000000:1000100]},
		{"to end", "bytes=2999990-", "", 206, fmt.Sprintf("bytes 2999990-2999999/%d", n), audio[2999990:]},
		{"suffix", "bytes=-5", "", 206, fmt.Sprintf("bytes 2999995-2999999/%d", n), audio[n-5:]},
		{"past end", fmt.Sprintf("bytes=%d-", n), "", 416, fmt.Sprintf("bytes */%d", n), ""},
		{"several", "bytes=0-1,4-5", "", 200, "", audio},
		{"matching If-Range", "bytes=0-3", etag, 206, fmt.Sprintf("bytes 0-3/%d", n), audio[:4]},
		{"stale If-Range", "bytes=0-3", `"other"`, 200, "", audio},
	} {
		t.Run(c.name, func(t *testing.T) {
			hs := []string{"Range", c.header}
			if c.ifRange != "" {
				hs = append(hs, "If-Range", c.ifRange)
			}
			resp, body := get(hs...)
			if resp.StatusCode != c.status || resp.Header.Get("Content-Range") != c.contentRange || body != c.body {
				t.Fatalf("got %d %q (%d bytes), want %d %q (%d bytes)",
					resp.StatusCode, resp.Header.Get("Content-Range"), len(body), c.status, c.contentRange, len(c.body))
			}
			if c.status == 206 && resp.Header.Get("Content-Length") != strconv.Itoa(len(c.body)) {
				t.Fatalf("Content-Length %q, want %d", resp.Header.Get("Content-Length"), len(c.body))
			}
		})
	}
}

// The have-plus-keep flow end to end: `have` prints a keep list, a redeploy
// sending only the changed file plus the kept lines serves every file, and
// the unchanged file keeps its content ETag.
func TestSite_HaveAndKeepList(t *testing.T) {
	s := startStack(t, withSites())
	audio := strings.Repeat("lecture audio ", 200_000)
	stdout, stderr, exit := s.run("", makeSiteArchive(t, map[string]string{
		"index.html":   siteIndex,
		"assets/a.m4a": audio,
	}))
	if exit != 0 {
		t.Fatalf("deploy exit %d: stderr %q", exit, stderr)
	}
	base := strings.TrimSpace(stdout)
	slug := extractSlug(stdout)
	before, _ := httpGet(t, base+"/assets/a.m4a")

	held, stderr, exit := s.run("have "+slug, nil)
	if exit != 0 || !strings.HasPrefix(held, "base 1\n") || !strings.Contains(held, "  assets/a.m4a\n") {
		t.Fatalf("have exit %d: %q (stderr %q)", exit, held, stderr)
	}
	var keep strings.Builder
	for line := range strings.SplitSeq(held, "\n") {
		if strings.HasPrefix(line, "base ") || strings.HasSuffix(line, "  assets/a.m4a") {
			keep.WriteString(line + "\n")
		}
	}
	if _, stderr, exit := s.run(slug, makeSiteArchive(t, map[string]string{
		"index.html":     "<!doctype html><h1>two</h1>",
		".hostthis-keep": keep.String(),
	})); exit != 0 {
		t.Fatalf("keep redeploy exit %d: stderr %q", exit, stderr)
	}
	after, body := httpGet(t, base+"/assets/a.m4a")
	if body != audio || after.Header.Get("ETag") != before.Header.Get("ETag") ||
		!strings.HasPrefix(after.Header.Get("ETag"), `"sha256-`) {
		t.Fatalf("kept file: %d bytes, ETag %q (was %q)", len(body), after.Header.Get("ETag"), before.Header.Get("ETag"))
	}
	if _, body := httpGet(t, base); !strings.Contains(body, "two") {
		t.Fatalf("index not updated: %q", body)
	}

	// A keep list against a version that is no longer the head is refused.
	_, stderr, exit = s.run(slug, makeSiteArchive(t, map[string]string{"index.html": "x", ".hostthis-keep": keep.String()}))
	if exit == 0 || !strings.Contains(stderr, "run have again") {
		t.Fatalf("stale keep list: exit %d, stderr %q", exit, stderr)
	}

	var view struct {
		Base  int `json:"base"`
		Files []struct {
			Path, Digest string
		} `json:"files"`
	}
	out, _, _ := s.run("have "+slug+" -o json", nil)
	if err := json.Unmarshal([]byte(out), &view); err != nil || view.Base != 2 || len(view.Files) != 2 {
		t.Fatalf("have -o json = %q (%v)", out, err)
	}
}

// A bare "--" after the slug is the ssh option terminator, not an argument.
func TestUpload_DashDashAfterSlug(t *testing.T) {
	s := startStack(t)
	stdout, stderr, exit := s.run("", []byte("a,b\n1,2\n"))
	if exit != 0 {
		t.Fatalf("upload exit %d: %q", exit, stderr)
	}
	slug := extractSlug(stdout)
	if _, stderr, exit := s.run(slug+" -- --type csv", []byte("a,b\n1,2\n")); exit != 0 {
		t.Fatalf("update with -- after the slug: exit %d, stderr %q", exit, stderr)
	}
}

// Piping a document at a site's slug replaces the site; the session says so
// and names the command that brings the site back. An update that keeps the
// kind says nothing.
func TestUpdate_KindChangeIsAnnouncedWithItsUndo(t *testing.T) {
	g := startStack(t, withSites())
	arc := makeSiteArchive(t, map[string]string{"index.html": "<h1>site</h1>"})
	siteURL, stderr, code := g.run("", arc)
	if code != 0 {
		t.Fatalf("deploy: exit %d %q", code, stderr)
	}
	slug := extractSlug(siteURL)

	_, stderr, code = g.run(slug, []byte("# now a document\n"))
	if code != 0 {
		t.Fatalf("update: exit %d %q", code, stderr)
	}
	want := fmt.Sprintf("note: %s was site and is now markdown; \"pin %s 1\" restores the site.", slug, slug)
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr = %q, want it to contain %q", stderr, want)
	}

	_, stderr, code = g.run(slug, []byte("# still a document\n"))
	if code != 0 || strings.Contains(stderr, "note:") {
		t.Fatalf("same-kind update: exit %d, stderr %q, want no note", code, stderr)
	}

	if _, stderr, code = g.run("pin "+slug+" 1", nil); code != 0 {
		t.Fatalf("pin: exit %d %q", code, stderr)
	}
	if status, body := getBody(t, strings.TrimSpace(siteURL)+"/"); status != 200 || !strings.Contains(body, "<h1>site</h1>") {
		t.Fatalf("site after the named pin: %d %q", status, body)
	}
}

// A broken archive says it is one, without the decoder's internal detail.
func TestSite_CorruptArchiveNamesTheCause(t *testing.T) {
	s := startStack(t, withSites())
	_, stderr, exit := s.run("", []byte("\x1f\x8bnope"))
	if exit != 1 || !strings.HasPrefix(stderr, "hostthis: unsupported content: not a valid .tar.gz archive (") {
		t.Fatalf("exit %d, stderr %q", exit, stderr)
	}
}

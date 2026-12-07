package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/storage"
)

// deployFixture wires real metadata repos + a real compressed blob store so
// the test exercises the actual untar -> blob -> manifest -> persist path.
func deployFixture(t *testing.T) (*DeploySite, DirectoryRepo, *storage.CompressedBlobStore) {
	t.Helper()
	d, sites, blobs, _ := deployStack(t)
	return d, sites, blobs
}

// deployStack is deployFixture plus the blob key ledger, for tests that count
// what a deploy left in the store.
func deployStack(t *testing.T) (*DeploySite, DirectoryRepo, *storage.CompressedBlobStore, *keyLedger) {
	t.Helper()
	blobs, root := realBlobsAt(t)
	sites := newRepo(t)
	d := NewDeploySite(sites, blobs)
	d.Now = func() time.Time { return fixedNow }
	return d, sites, blobs, root
}

func assertNoObjects(t *testing.T, root *keyLedger) {
	t.Helper()
	if n := objectsUnder(t, root); n != 0 {
		t.Fatalf("store holds %d upload object(s), want none", n)
	}
}

// ownerCharge is the identity's charged bytes.
func ownerCharge(t *testing.T, owner string) int64 {
	t.Helper()
	n, err := newRepo(t).SumActiveBytesByOwner(owner, time.Now().UTC())
	if err != nil {
		t.Fatalf("owner charge: %v", err)
	}
	return int64(n)
}

// noSites asserts the owner has no rows: the db is fresh, so anything listed
// means a failed deploy persisted one. A site is a paste of a directory kind,
// so the paste listing is where it would show.
func noSites(t *testing.T, owner string) {
	t.Helper()
	rows, err := newRepo(t).ListByOwner(owner)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows left behind: %v", rows)
	}
}

func TestDeploySite_HappyPath(t *testing.T) {
	d, sites, blobs := deployFixture(t)
	arc := gzipTar(t, map[string]string{
		"index.html":    "<!doctype html><h1>hi</h1>",
		"css/style.css": "body{margin:0}",
		"app.js":        "console.log(1)",
	})
	res, err := d.Deploy(context.Background(), bytes.NewReader(arc), ownerOf("key:test"))
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if len(res.Paste.Manifest.Files) != 3 {
		t.Fatalf("manifest files: got %d, want 3", len(res.Paste.Manifest.Files))
	}
	got, err := sites.Get(res.Paste.Slug)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	if !got.CreatedAt.Equal(fixedNow) {
		t.Fatalf("created_at: got %v, want the injected clock %v", got.CreatedAt, fixedNow)
	}
	e := got.Manifest.Files["index.html"]
	if want := domain.UploadPrefix(got.UploadID); got.UploadID == "" || !strings.HasPrefix(e.Key, want) {
		t.Fatalf("entry key %q is not under the deploy's prefix %q", e.Key, want)
	}
	body, err := readEntry(t, blobs, e)
	if err != nil {
		t.Fatalf("get blob: %v", err)
	}
	if string(body) != "<!doctype html><h1>hi</h1>" {
		t.Fatalf("blob bytes mismatch: %q", body)
	}
}

func TestDeploySite_Delete(t *testing.T) {
	d, sites, _, root := deployStack(t)
	arc := gzipTar(t, map[string]string{"index.html": "<h1>hi</h1>"})
	res, err := d.Deploy(context.Background(), bytes.NewReader(arc), ownerOf("key:owner"))
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	slug := res.Paste.Slug

	// A foreign identity collapses to ErrNotFound and leaves the site intact.
	if err := d.Delete(slug, ownerOf("key:other")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign delete: got %v, want ErrNotFound", err)
	}
	if _, err := sites.Get(slug); err != nil {
		t.Fatalf("site should survive a foreign delete: %v", err)
	}
	if err := d.Delete(slug, ownerOf("key:owner")); err != nil {
		t.Fatalf("owner delete: %v", err)
	}
	if _, err := sites.Get(slug); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("site should be gone: got %v", err)
	}
	assertNoObjects(t, root)
	if err := d.Delete(domain.NewRandomSlug(), ownerOf("key:owner")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing delete: got %v, want ErrNotFound", err)
	}
}

// The shape is decided from the extracted manifest and stored on the row: a
// root index.html is a site, anything else a knowledge base. An archive holding
// no web content at all is now accepted as one.
func TestDeploySite_ShapeFromManifest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  domain.ContentKind
	}{
		{"root index", map[string]string{"index.html": "<h1>hi</h1>", "app.js": "1"}, domain.KindSite},
		{"markdown only", map[string]string{"README.md": "# hi\n", "guide/setup.md": "# setup\n"}, domain.KindKnowledgeBase},
		{"no markdown and no web content", map[string]string{"data.json": "{}", "logo.png": "\x89PNG"}, domain.KindKnowledgeBase},
		{"index below the root", map[string]string{"a/index.html": "<h1>a</h1>", "b/notes.md": "# b\n"}, domain.KindKnowledgeBase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, sites, _ := deployFixture(t)
			res, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, tc.files)), ownerOf("key:shape"))
			if err != nil {
				t.Fatalf("deploy: %v", err)
			}
			if res.Paste.Kind != tc.want {
				t.Fatalf("deployed kind: got %q, want %q", res.Paste.Kind, tc.want)
			}
			got, err := sites.Get(res.Paste.Slug)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if got.Kind != tc.want {
				t.Fatalf("stored kind: got %q, want %q", got.Kind, tc.want)
			}
		})
	}
}

// Each deploy decides from its OWN manifest, so a redeploy that adds a root
// index.html turns a knowledge base into a site at the same slug.
func TestDeployToSlug_ReDecidesShape(t *testing.T) {
	d, sites, _ := deployFixture(t)
	const owner = "key:reshape"
	r1, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"README.md": "# notes\n"})), ownerOf(owner))
	if err != nil {
		t.Fatalf("deploy knowledge base: %v", err)
	}
	if r1.Paste.Kind != domain.KindKnowledgeBase {
		t.Fatalf("first deploy kind: got %q, want knowledgebase", r1.Paste.Kind)
	}
	if _, err := d.DeployToSlug(context.Background(), r1.Paste.Slug, bytes.NewReader(gzipTar(t, map[string]string{"index.html": "<h1>site now</h1>"})), ownerOf(owner)); err != nil {
		t.Fatalf("redeploy: %v", err)
	}
	got, err := sites.Get(r1.Paste.Slug)
	if err != nil {
		t.Fatalf("get after redeploy: %v", err)
	}
	if got.Kind != domain.KindSite {
		t.Fatalf("redeployed kind: got %q, want site", got.Kind)
	}
}

// A site is charged its COMPRESSED (post-zstd) size against quota, matching
// how pastes charge, and only for the paths the final normalized manifest
// holds: a staged write a later duplicate path displaces is not billed.
func TestDeploySite_ChargesCompressedFinalManifest(t *testing.T) {
	d, _, _ := deployFixture(t)
	owner := "key:compress"
	// Highly compressible content: 200 KB of a repeated byte squashes tiny.
	raw := string(bytes.Repeat([]byte("A"), 200_000))
	archive := gzipTarEntries(t, [][2]string{
		{"./index.html", "first body"},
		{"index.html", raw},
	})
	r, err := d.Deploy(context.Background(), bytes.NewReader(archive), ownerOf(owner))
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if len(r.Paste.Manifest.Files) != 1 {
		t.Fatalf("normalized duplicate should leave one path, got %d", len(r.Paste.Manifest.Files))
	}
	used := ownerCharge(t, owner)
	compressed := int64(r.Paste.Manifest.CompressedSize())
	uncompressed := int64(r.Paste.Manifest.Size())
	if used != compressed {
		t.Fatalf("charge should equal the final manifest's compressed size: used %d, compressed %d", used, compressed)
	}
	if uncompressed != 200_000 {
		t.Fatalf("uncompressed manifest size should be the raw 200000, got %d", uncompressed)
	}
	if compressed >= uncompressed/10 {
		t.Fatalf("compressible site should charge <<10%% of raw: compressed %d vs uncompressed %d", compressed, uncompressed)
	}
}

// Identical content deployed twice lands under two upload prefixes, so deleting
// one deploy's bytes cannot reach the other's.
func TestDeploySite_UploadsShareNothing(t *testing.T) {
	d, _, blobs := deployFixture(t)
	shared := "<!doctype html><h1>shared</h1>"
	r1, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": shared})), ownerOf("key:a"))
	if err != nil {
		t.Fatalf("deploy 1: %v", err)
	}
	r2, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": shared})), ownerOf("key:b"))
	if err != nil {
		t.Fatalf("deploy 2: %v", err)
	}
	if r1.Paste.UploadID == r2.Paste.UploadID {
		t.Fatalf("two deploys share upload %q", r1.Paste.UploadID)
	}
	if err := d.Blob.DeleteUpload(context.Background(), r1.Paste.UploadID); err != nil {
		t.Fatalf("delete deploy 1 bytes: %v", err)
	}
	if body, err := readEntry(t, blobs, r2.Paste.Manifest.Files["index.html"]); err != nil || string(body) != shared {
		t.Fatalf("deploy 2 after deleting deploy 1 = (%q, %v), want %q", body, err, shared)
	}
}

// TestDeployToSlug_ReplacesInPlace pins that DeployToSlug re-deploys an existing
// OWNED site at the SAME slug: slug + created_at preserved, manifest swapped to
// the new content, and both versions retained and charged.
func TestDeployToSlug_ReplacesInPlace(t *testing.T) {
	d, sites, _ := deployFixture(t)
	owner := "key:rp"

	// v1 is one large incompressible file so its COMPRESSED charge clearly
	// exceeds the smaller v2; with tiny or compressible content the per-file
	// zstd overhead would dominate and mask the shrink.
	v1 := gzipTar(t, map[string]string{"index.html": incompressible(t, 4000)})
	r1, err := d.Deploy(context.Background(), bytes.NewReader(v1), ownerOf(owner))
	if err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	slug := r1.Paste.Slug
	created := r1.Paste.CreatedAt
	used1 := ownerCharge(t, owner)

	// Re-deploy v2 with DIFFERENT, smaller content to the SAME slug.
	v2 := gzipTar(t, map[string]string{
		"index.html": incompressible(t, 500),
		"about.html": "<h1>about</h1>",
	})
	r2, err := d.DeployToSlug(context.Background(), slug, bytes.NewReader(v2), ownerOf(owner))
	if err != nil {
		t.Fatalf("DeployToSlug should succeed for owned site: %v", err)
	}
	if r2.Paste.Slug != slug {
		t.Fatalf("in-place update changed slug: got %q want %q", r2.Paste.Slug, slug)
	}
	if !r2.Paste.CreatedAt.Equal(created) {
		t.Fatalf("created_at must be preserved across re-deploy: got %v want %v", r2.Paste.CreatedAt, created)
	}

	// The persisted manifest is v2's: about.html now present, index.html shrunk.
	got, err := sites.Get(slug)
	if err != nil {
		t.Fatalf("get after replace: %v", err)
	}
	if _, ok := got.Manifest.Files["about.html"]; !ok {
		t.Fatalf("v2 file about.html missing from manifest: %+v", got.Manifest.Files)
	}

	// A redeploy is an UPDATE: it appends a version and the previous one stays
	// live, so the owner is charged for both and can roll back to either.
	used2 := ownerCharge(t, owner)
	if grew, wantV2 := used2-used1, int64(r2.Paste.Manifest.CompressedSize()); grew != wantV2 {
		t.Fatalf("a redeploy must add exactly its own size: grew %d, v2 is %d", grew, wantV2)
	}

	// Both versions are addressable, which is what rollback needs.
	vs, err := newRepo(t).ListVersions(slug)
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	if len(vs) != 2 {
		t.Fatalf("versions = %d, want 2 (a redeploy keeps what it replaced)", len(vs))
	}
}

// TestDeployToSlug_FreesOldChargesNewDelta pins the budget math against
// existing usage: a near-cap site leaves too little for a 30 KB deploy, and
// shrinking it in place frees enough that a follow-up NEW deploy fits.
func TestDeployToSlug_FreesOldChargesNewDelta(t *testing.T) {
	withSmallQuota(t, 1<<20)
	d, _, _ := deployFixture(t)
	owner := "key:delta"

	// A site near the cap (~20 KB headroom), incompressible so the compressed
	// charge actually nears the cap. The headroom is enough that zstd's
	// block-header expansion of random data cannot overrun.
	nearCap := incompressible(t, domain.UserQuotaBytes-20000)
	r1, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": nearCap})), ownerOf(owner))
	if err != nil {
		t.Fatalf("deploy near-cap site: %v", err)
	}

	// At the original size, a 30 KB NEW deploy does NOT fit (only ~20 KB free):
	// the combined-usage budget is computed before the untar.
	tooBig := gzipTar(t, map[string]string{"index.html": incompressible(t, 30000)})
	if _, err := d.Deploy(context.Background(), bytes.NewReader(tooBig), ownerOf(owner)); !errors.Is(err, ErrOverQuota) {
		t.Fatalf("a 30 KB new deploy should not fit at the original size: got %v", err)
	}

	// Shrink the existing site in place to a few bytes, freeing the budget.
	if _, err := d.DeployToSlug(context.Background(), r1.Paste.Slug, bytes.NewReader(gzipTar(t, map[string]string{"index.html": "<h1>tiny</h1>"})), ownerOf(owner)); err != nil {
		t.Fatalf("shrink in place: %v", err)
	}

	// The freed budget now admits a NEW deploy.
	if _, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": string(bytes.Repeat([]byte("Z"), 5000))})), ownerOf(owner)); err != nil {
		t.Fatalf("5000B new deploy should fit after the shrink freed budget: %v", err)
	}
}

// TestDeployToSlug_NonexistentSlug pins that re-deploying to a slug that was
// never deployed returns ErrNotFound (the "service: not found" the SSH layer
// maps to exit 4), never silently creating it.
func TestDeployToSlug_NonexistentSlug(t *testing.T) {
	d, _, _ := deployFixture(t)
	arc := gzipTar(t, map[string]string{"index.html": "<h1>x</h1>"})
	_, err := d.DeployToSlug(context.Background(), domain.Slug("nosuch12"), bytes.NewReader(arc), ownerOf("key:test"))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("re-deploy to a missing slug: got %v, want ErrNotFound", err)
	}
}

// TestDeployToSlug_ForeignSlug pins ownership at the service layer: a second
// identity re-deploying onto someone else's site gets ErrNotFound (no
// ownership/existence leak) and the original site is untouched.
func TestDeployToSlug_ForeignSlug(t *testing.T) {
	d, sites, _ := deployFixture(t)

	r, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": "<h1>alice</h1>"})), ownerOf("key:alice"))
	if err != nil {
		t.Fatalf("alice deploy: %v", err)
	}
	slug := r.Paste.Slug
	aliceKey := r.Paste.Manifest.Files["index.html"].Key

	_, err = d.DeployToSlug(context.Background(), slug, bytes.NewReader(gzipTar(t, map[string]string{"index.html": "<h1>mallory</h1>"})), ownerOf("key:mallory"))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign re-deploy: got %v, want ErrNotFound (no ownership leak)", err)
	}

	got, err := sites.Get(slug)
	if err != nil {
		t.Fatalf("get alice's site: %v", err)
	}
	if got.Manifest.Files["index.html"].Key != aliceKey {
		t.Fatalf("rejected foreign re-deploy mutated the owner's manifest: %+v", got.Manifest.Files)
	}
}

// The charge is the post-compression bytes staging actually wrote: two paths
// holding identical content are two stored objects, so both are charged.
func TestDeploySite_ChargesEveryStoredCopy(t *testing.T) {
	body := "<!doctype html><h1>same bytes</h1>"

	d, _, _ := deployFixture(t)
	if _, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": body})), ownerOf("key:one")); err != nil {
		t.Fatalf("deploy one: %v", err)
	}
	single := ownerCharge(t, "key:one")

	// The same bytes at a second path: stored twice, so charged twice.
	if _, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{
		"index.html": body,
		"copy.html":  body,
	})), ownerOf("key:two")); err != nil {
		t.Fatalf("deploy two: %v", err)
	}
	dup := ownerCharge(t, "key:two")

	if single <= 0 {
		t.Fatalf("fixture: a one-file deploy must charge something, got %d", single)
	}
	if dup != 2*single {
		t.Fatalf("two identical files charged %d, want %d (twice the one-file charge)", dup, 2*single)
	}
}

// --- safe-untar guards at the SERVICE boundary ----------------------------
//
// Driven against a real metadata repo + a real compressed blob store: a
// tripped guard must leave NOTHING durable (no site row, no active bytes
// charged, no object in the store).

// TestGuard_DeployBombStoresNothing: the decompression-bomb guard aborts
// mid-untar and persists nothing. The archive inflates to 2 MiB against a
// 1 MiB per-identity cap.
func TestGuard_DeployBombStoresNothing(t *testing.T) {
	withSmallQuota(t, 1<<20)
	d, _, _, root := deployStack(t)
	owner := "key:bomber"

	arc := gzipTar(t, map[string]string{
		"app.css":    "body{}",
		"index.html": string(bytes.Repeat([]byte("A"), 2<<20)),
	})
	_, err := d.Deploy(context.Background(), bytes.NewReader(arc), ownerOf(owner))
	if !errors.Is(err, ErrOverQuota) {
		t.Fatalf("bomb deploy: got %v, want ErrOverQuota", err)
	}
	noSites(t, owner)
	assertNoObjects(t, root)

	// Zero bytes charged: the abort never crossed the persistence boundary, so
	// a follow-up deploy has the whole budget available.
	if used := ownerCharge(t, owner); used != 0 {
		t.Fatalf("bomb charged %d active bytes, want 0", used)
	}

	// The abort is non-destructive: a small site from the same identity still
	// deploys cleanly afterward.
	good := gzipTar(t, map[string]string{"index.html": "<h1>recovered</h1>"})
	if _, err := d.Deploy(context.Background(), bytes.NewReader(good), ownerOf(owner)); err != nil {
		t.Fatalf("post-bomb legitimate deploy failed: %v", err)
	}
}

// TestGuard_DeployTraversalStoresNothing: the traversal guard is
// all-or-nothing. One unsafe entry voids the whole deploy and persists no site
// row, even though the archive also carries a valid index.html.
func TestGuard_DeployTraversalStoresNothing(t *testing.T) {
	d, _, _, root := deployStack(t)
	// Ordered so valid files are staged before the unsafe entry trips.
	arc := gzipTarEntries(t, [][2]string{
		{"index.html", "<h1>ok</h1>"},
		{"assets/app.css", "body{}"},
		{"../../etc/passwd", "root:x:0:0"},
	})
	_, err := d.Deploy(context.Background(), bytes.NewReader(arc), ownerOf("key:test"))
	if !errors.Is(err, domain.ErrUnsafeArchive) {
		t.Fatalf("traversal deploy: got %v, want ErrUnsafeArchive", err)
	}
	noSites(t, "key:test")
	assertNoObjects(t, root)
}

// TestGuard_DeployManifestSizeCapStoresNothing: the manifest path-text cap
// rejects with ErrTooManyFiles and persists no site row, through the full
// service path (the domain test pins the cap in isolation).
func TestGuard_DeployManifestSizeCapStoresNothing(t *testing.T) {
	d, _, _, root := deployStack(t)

	// ~900-byte paths so the path-text total crosses MaxManifestBytes (1 MiB)
	// well before MaxSiteFiles (5000), isolating the cap under test.
	files := map[string]string{"index.html": "<h1>ok</h1>"}
	stem := bytes.Repeat([]byte("a"), 900-len("dir000000.html"))
	for i := range 2000 {
		files[fmt.Sprintf("dir%06d%s.html", i, stem)] = "x"
	}
	arc := gzipTar(t, files)

	_, err := d.Deploy(context.Background(), bytes.NewReader(arc), ownerOf("key:test"))
	if !errors.Is(err, domain.ErrTooManyFiles) {
		t.Fatalf("manifest cap deploy: got %v, want ErrTooManyFiles", err)
	}
	noSites(t, "key:test")
	assertNoObjects(t, root)
}

// scriptedRepo is a real repo whose writes can be made to answer with a
// scripted error instead.
type scriptedRepo struct {
	DirectoryRepo
	insertErr, appendErr error
}

func (r scriptedRepo) InsertWithQuotaCheck(ctx context.Context, p domain.Paste, userCap int64, now time.Time) error {
	if r.insertErr != nil {
		return r.insertErr
	}
	return r.DirectoryRepo.InsertWithQuotaCheck(ctx, p, userCap, now)
}

func (r scriptedRepo) AppendManifestVersion(ctx context.Context, slug domain.Slug, generation string, kind domain.ContentKind,
	uploadID string, m domain.Manifest, size int, userCap int64, now time.Time, base int,
) (domain.AppendResult, error) {
	if r.appendErr != nil {
		return domain.AppendResult{}, r.appendErr
	}
	return r.DirectoryRepo.AppendManifestVersion(ctx, slug, generation, kind, uploadID, m, size, userCap, now, base)
}

// A refused metadata write deletes the objects staged for it. An error that
// does not prove the write was refused keeps them, because it may still
// publish a version that reads them.
func TestDeploySite_FailedInsertObjects(t *testing.T) {
	for _, tc := range []struct {
		name      string
		insertErr error
		wantKept  bool
	}{
		{"refused", domain.ErrOverUserQuota, false},
		{"outcome unknown", errors.New("worker: /paste/put: connection reset"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, blobs, root := deployStack(t)
			d := NewDeploySite(scriptedRepo{DirectoryRepo: newRepo(t), insertErr: tc.insertErr}, blobs)
			if _, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": "<h1>x</h1>"})), ownerOf("key:owner")); err == nil {
				t.Fatal("deploy succeeded against a failing insert")
			}
			if kept := objectsUnder(t, root) > 0; kept != tc.wantKept {
				t.Fatalf("objects kept = %v, want %v", kept, tc.wantKept)
			}
		})
	}
}

// A refused redeploy deletes only its own upload; the served version's objects
// stay readable.
func TestDeployToSlug_RefusedRedeployDeletesItsUpload(t *testing.T) {
	d, sites, blobs, root := deployStack(t)
	r1, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": "<h1>v1</h1>"})), ownerOf("key:owner"))
	if err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	before := objectsUnder(t, root)

	d.Pastes = scriptedRepo{DirectoryRepo: sites, appendErr: domain.ErrOverUserQuota}
	v2 := gzipTar(t, map[string]string{"index.html": "<h1>v2</h1>", "app.js": "1"})
	if _, err := d.DeployToSlug(context.Background(), r1.Paste.Slug, bytes.NewReader(v2), ownerOf("key:owner")); !errors.Is(err, ErrOverQuota) {
		t.Fatalf("refused redeploy = %v, want ErrOverQuota", err)
	}
	if after := objectsUnder(t, root); after != before {
		t.Fatalf("objects after refused redeploy = %d, want the %d v1 holds", after, before)
	}
	if body, err := readEntry(t, blobs, r1.Paste.Manifest.Files["index.html"]); err != nil || string(body) != "<h1>v1</h1>" {
		t.Fatalf("v1 after refused redeploy = (%q, %v)", body, err)
	}
}

// --- slug collisions ------------------------------------------------------

// collidingSites reports the slug-taken sentinel for the first `left` inserts
// and hands the rest to the real repo.
type collidingSites struct {
	DirectoryRepo
	left int
}

func (r *collidingSites) InsertWithQuotaCheck(ctx context.Context, p domain.Paste, userCap int64, now time.Time) error {
	if r.left > 0 {
		r.left--
		return domain.ErrSlugTaken
	}
	return r.DirectoryRepo.InsertWithQuotaCheck(ctx, p, userCap, now)
}

// A slug collision retries metadata only: the one-shot archive still deploys
// whole when a retry lands, and an exhausted budget leaves no site and no
// staged bytes.
func TestDeploySite_SlugCollisionDoesNotRestageArchive(t *testing.T) {
	files := map[string]string{"index.html": "<h1>hi</h1>", "app.js": "console.log(1)"}
	baseline := func() int {
		d, _, _, root := deployStack(t)
		if _, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, files)), ownerOf("key:baseline")); err != nil {
			t.Fatalf("baseline deploy: %v", err)
		}
		return objectsUnder(t, root)
	}()

	t.Run("one collision then lands", func(t *testing.T) {
		d, sites, blobs, root := deployStack(t)
		d.Pastes = &collidingSites{DirectoryRepo: sites, left: 1}
		res, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, files)), ownerOf("key:owner"))
		if err != nil {
			t.Fatalf("deploy: %v", err)
		}
		got, err := sites.Get(res.Paste.Slug)
		if err != nil {
			t.Fatalf("get committed site: %v", err)
		}
		for name, want := range files {
			if body, err := readEntry(t, blobs, got.Manifest.Files[name]); err != nil || string(body) != want {
				t.Fatalf("%s = (%q, %v), want %q", name, body, err, want)
			}
		}
		if n := objectsUnder(t, root); n != baseline {
			t.Fatalf("store holds %d upload objects, want %d as for one deploy", n, baseline)
		}
	})

	t.Run("budget exhausted", func(t *testing.T) {
		d, sites, _, root := deployStack(t)
		d.Pastes = &collidingSites{DirectoryRepo: sites, left: maxDeployRetries}
		if _, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, files)), ownerOf("key:owner")); !errors.Is(err, ErrSlugTaken) {
			t.Fatalf("deploy = %v, want ErrSlugTaken", err)
		}
		noSites(t, "key:owner")
		assertNoObjects(t, root)
	})
}

// emptyGzipMembers is n gzip members that each inflate to nothing.
func emptyGzipMembers(t *testing.T, n int) []byte {
	t.Helper()
	var one bytes.Buffer
	gz := gzip.NewWriter(&one)
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.Repeat(one.Bytes(), n)
}

// The archive cap bounds the compressed bytes read, and a cut-off archive fails
// as too large rather than as a corrupt stream.
func TestGuard_DeployArchiveCap(t *testing.T) {
	arc := gzipTar(t, map[string]string{"index.html": "<h1>capped</h1>"})
	for name, tc := range map[string]struct {
		body  []byte
		limit int64
		want  error
	}{
		"at the cap":       {arc, int64(len(arc)), nil},
		"cut off":          {arc, int64(len(arc)) / 2, ErrSiteArchiveTooLarge},
		"inflates to none": {append(emptyGzipMembers(t, 4096), arc...), 64 << 10, ErrSiteArchiveTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, _, root := deployStack(t)
			d.MaxArchiveBytes = tc.limit
			owner := "key:archive-cap"
			_, err := d.Deploy(context.Background(), bytes.NewReader(tc.body), ownerOf(owner))
			if !errors.Is(err, tc.want) {
				t.Fatalf("deploy: got %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				noSites(t, owner)
				assertNoObjects(t, root)
			}
		})
	}
}

// A document, another identity's directory and a missing slug answer alike, so
// neither existence nor ownership leaks.
func TestDeploySite_UnownedSlugsReadAsMissing(t *testing.T) {
	d, repo, _, _ := deployStack(t)
	theirs, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": "x"})), ownerOf("key:alice"))
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	doc := theirs.Paste
	doc.Slug, doc.Identity, doc.Kind = "document", "key:mallory", domain.KindHTML
	if err := repo.InsertWithQuotaCheck(context.Background(), doc, 0, fixedNow); err != nil {
		t.Fatalf("seed document: %v", err)
	}
	mallory := ownerOf("key:mallory")
	for name, slug := range map[string]domain.Slug{"document": doc.Slug, "foreign": theirs.Paste.Slug, "missing": "nosite23"} {
		_, redeploy := d.DeployToSlug(context.Background(), slug, bytes.NewReader(gzipTar(t, map[string]string{"index.html": "y"})), mallory)
		_, have := d.Have(slug, mallory)
		for verb, err := range map[string]error{"redeploy": redeploy, "have": have, "delete": d.Delete(slug, mallory)} {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s of a %s slug = %v, want ErrNotFound", verb, name, err)
			}
		}
	}
}

// remintingRepo deletes the slug and mints it again just before the append, as
// a concurrent session could while an archive streams.
type remintingRepo struct {
	DirectoryRepo
	t *testing.T
}

func (r remintingRepo) AppendManifestVersion(ctx context.Context, slug domain.Slug, generation string, kind domain.ContentKind,
	uploadID string, m domain.Manifest, size int, userCap int64, now time.Time, base int,
) (domain.AppendResult, error) {
	old, err := r.Get(slug)
	if err != nil {
		r.t.Fatalf("get: %v", err)
	}
	if _, err := r.Delete(slug, old.Identity, old.CreatedAt); err != nil {
		r.t.Fatalf("delete: %v", err)
	}
	old.Generation = domain.NewPasteGeneration()
	old.CreatedAt = old.CreatedAt.Add(time.Second)
	if err := r.InsertWithQuotaCheck(ctx, old, 0, old.CreatedAt); err != nil {
		r.t.Fatalf("re-mint: %v", err)
	}
	return r.DirectoryRepo.AppendManifestVersion(ctx, slug, generation, kind, uploadID, m, size, userCap, now, base)
}

// A redeploy authorized for one incarnation of a slug cannot append to its
// replacement.
func TestDeployToSlug_FencesAReplacedIncarnation(t *testing.T) {
	d, repo, _, _ := deployStack(t)
	owner := ownerOf("key:owner")
	r1, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": "v1"})), owner)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	d.Pastes = remintingRepo{DirectoryRepo: repo, t: t}
	_, err = d.DeployToSlug(context.Background(), r1.Paste.Slug, bytes.NewReader(gzipTar(t, map[string]string{"index.html": "v2"})), owner)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("redeploy = %v, want ErrNotFound", err)
	}
	if ver, _, err := repo.HeadManifest(r1.Paste.Slug); err != nil || ver != 1 {
		t.Fatalf("replacement head = (v%d, %v), want only v1", ver, err)
	}
}

// gatedRepo holds each append until every expected caller has reached it, so
// all of them commit against the head they read before any of them wrote.
type gatedRepo struct {
	DirectoryRepo
	arrived *sync.WaitGroup
}

func (r gatedRepo) AppendManifestVersion(ctx context.Context, slug domain.Slug, generation string, kind domain.ContentKind,
	uploadID string, m domain.Manifest, size int, userCap int64, now time.Time, base int,
) (domain.AppendResult, error) {
	r.arrived.Done()
	r.arrived.Wait()
	return r.DirectoryRepo.AppendManifestVersion(ctx, slug, generation, kind, uploadID, m, size, userCap, now, base)
}

// Overlapping redeploys of one slug compare-and-set on the head version each
// read: one lands, the other is refused and saves nothing.
func TestDeployToSlug_OverlappingRedeploysKeepExactlyOne(t *testing.T) {
	d, repo, _, _ := deployStack(t)
	owner := ownerOf("key:owner")
	r1, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": "v1"})), owner)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	arrived := &sync.WaitGroup{}
	arrived.Add(2)
	d.Pastes = gatedRepo{DirectoryRepo: repo, arrived: arrived}

	errs := make(chan error, 2)
	for _, body := range []string{"first", "second"} {
		arc := gzipTar(t, map[string]string{"index.html": body})
		go func() {
			_, err := d.DeployToSlug(context.Background(), r1.Paste.Slug, bytes.NewReader(arc), owner)
			errs <- err
		}()
	}

	var landed, refused int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			landed++
		// Busy while the winner's append is still settling, base moved after.
		case errors.Is(err, domain.ErrBaseMoved), errors.Is(err, domain.ErrBusy):
			refused++
		default:
			t.Fatalf("redeploy: %v", err)
		}
	}
	if landed != 1 || refused != 1 {
		t.Fatalf("landed %d, refused %d, want one of each", landed, refused)
	}
	if ver, _, err := repo.HeadManifest(r1.Paste.Slug); err != nil || ver != 2 {
		t.Fatalf("head = (v%d, %v), want v2", ver, err)
	}
}

// overtakenRepo runs another whole write just before the append, as a second
// session finishing while this one's archive streams.
type overtakenRepo struct {
	DirectoryRepo
	overtake func()
}

func (r overtakenRepo) AppendManifestVersion(ctx context.Context, slug domain.Slug, generation string, kind domain.ContentKind,
	uploadID string, m domain.Manifest, size int, userCap int64, now time.Time, base int,
) (domain.AppendResult, error) {
	r.overtake()
	return r.DirectoryRepo.AppendManifestVersion(ctx, slug, generation, kind, uploadID, m, size, userCap, now, base)
}

// A redeploy overtaken by another that already landed is refused, and the
// other's version stays the head.
func TestDeployToSlug_RefusesWhenAnotherRedeployLandedFirst(t *testing.T) {
	d, repo, _, _ := deployStack(t)
	owner := ownerOf("key:owner")
	r1, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{"index.html": "v1"})), owner)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	redeploy := func(body string) error {
		_, err := d.DeployToSlug(context.Background(), r1.Paste.Slug, bytes.NewReader(gzipTar(t, map[string]string{"index.html": body})), owner)
		return err
	}
	var winner domain.Manifest
	d.Pastes = overtakenRepo{DirectoryRepo: repo, overtake: func() {
		d.Pastes = repo
		if err := redeploy("winner"); err != nil {
			t.Fatalf("overtaking redeploy: %v", err)
		}
		if _, winner, err = repo.HeadManifest(r1.Paste.Slug); err != nil {
			t.Fatalf("head: %v", err)
		}
	}}

	if err := redeploy("loser"); !errors.Is(err, domain.ErrBaseMoved) {
		t.Fatalf("overtaken redeploy = %v, want ErrBaseMoved", err)
	}
	ver, head, err := repo.HeadManifest(r1.Paste.Slug)
	if err != nil || ver != 2 || !reflect.DeepEqual(head, winner) {
		t.Fatalf("head = (v%d, %+v, %v), want the winner's v2", ver, head, err)
	}
}

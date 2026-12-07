package service

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/Zamua/hostthis/internal/domain"
)

// docs/spec/sites.md "Immutable paths": the declaration marks this deploy's files,
// carried ones included, and is never stored.
func TestDeploySite_ImmutablePaths(t *testing.T) {
	d, _, _ := reuseStack(t)
	owner := "key:immutable"
	marked := func(slug domain.Slug) []string {
		_, man := headOf(t, d, slug, owner)
		var out []string
		for _, p := range slices.Sorted(maps.Keys(man.Files)) {
			if p == domain.ImmutableListName {
				t.Fatalf("the declaration was stored: %v", man.Files)
			}
			if man.Files[p].Immutable {
				out = append(out, p)
			}
		}
		return out
	}
	redeploy := func(slug domain.Slug, files map[string]string) error {
		_, err := d.DeployToSlug(context.Background(), slug, bytes.NewReader(gzipTar(t, files)), ownerOf(owner))
		return err
	}

	r, err := d.Deploy(context.Background(), bytes.NewReader(gzipTar(t, map[string]string{
		"dist/index.html": "<h1>one</h1>", "dist/assets/a.js": "a", "dist/.hostthis-immutable": "assets/\n",
	})), ownerOf(owner))
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	slug := r.Paste.Slug
	if got := marked(slug); !slices.Equal(got, []string{"assets/a.js"}) {
		t.Fatalf("marked %v", got)
	}

	// A redeploy that carries the file and declares nothing clears the mark.
	if err := redeploy(slug, map[string]string{
		".hostthis-keep": "base 1\n" + sha("a") + "  assets/a.js\n", "index.html": "<h1>two</h1>",
	}); err != nil {
		t.Fatalf("keep redeploy: %v", err)
	}
	if got := marked(slug); got != nil {
		t.Fatalf("marked %v after a deploy with no declaration", got)
	}

	// Declared again, it marks the carried file.
	if err := redeploy(slug, map[string]string{
		".hostthis-keep": "base 2\n" + sha("a") + "  assets/a.js\n", ".hostthis-immutable": "assets/\n",
		"index.html": "<h1>three</h1>",
	}); err != nil {
		t.Fatalf("declaring redeploy: %v", err)
	}
	if got := marked(slug); !slices.Equal(got, []string{"assets/a.js"}) {
		t.Fatalf("marked %v", got)
	}

	// Away from the site root it is ignored, invalid or not.
	if err := redeploy(slug, map[string]string{
		"index.html": "<h1>four</h1>", "assets/a.js": "a", "assets/.hostthis-immutable": "nonsense",
	}); err != nil {
		t.Fatalf("misplaced declaration: %v", err)
	}
	if got := marked(slug); got != nil {
		t.Fatalf("a misplaced declaration marked %v", got)
	}

	err = redeploy(slug, map[string]string{"index.html": "x", ".hostthis-immutable": "/\n"})
	if !errors.Is(err, domain.ErrBadImmutableList) {
		t.Fatalf("invalid declaration: %v, want ErrBadImmutableList", err)
	}
	if ver, _ := headOf(t, d, slug, owner); ver != 4 {
		t.Fatalf("head v%d, want the refused deploy to leave v4", ver)
	}
}

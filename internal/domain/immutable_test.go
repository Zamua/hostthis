package domain

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseImmutableList(t *testing.T) {
	got, err := ParseImmutableList(strings.NewReader("# hashed\r\n\nassets/\n  _app/immutable/  \n"))
	if err != nil || !slices.Equal(got, []string{"assets/", "_app/immutable/"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{
		"assets", "/assets/", "/", "./", ".", "../x/", "a/../b/", "a//b/", `a\b/`,
		strings.Repeat("a/\n", MaxImmutablePrefixes+1),
		"#" + strings.Repeat("x", MaxImmutableListBytes),
	} {
		if _, err := ParseImmutableList(strings.NewReader(bad)); !errors.Is(err, ErrBadImmutableList) {
			t.Errorf("%.20q: got %v, want ErrBadImmutableList", bad, err)
		}
	}
}

func TestApplyImmutable(t *testing.T) {
	man := NewManifest()
	man.Add("index.html", ManifestEntry{Immutable: true}) // carried from a base
	man.Add("assets/a.js", ManifestEntry{})
	man.Add("assetsx/b.js", ManifestEntry{})
	man.Add("assets/page.html", ManifestEntry{ContentType: "text/html; charset=utf-8"})
	man.ImmutablePrefixes = []string{"assets/"}
	man.ApplyImmutable()
	for p, want := range map[string]bool{"index.html": false, "assets/a.js": true, "assetsx/b.js": false, "assets/page.html": false} {
		if man.Files[p].Immutable != want {
			t.Errorf("%s: immutable = %v, want %v", p, !want, want)
		}
	}
	// A knowledge base has none.
	delete(man.Files, "index.html")
	man.ApplyImmutable()
	if man.Files["assets/a.js"].Immutable {
		t.Error("a knowledge base file was marked immutable")
	}
}

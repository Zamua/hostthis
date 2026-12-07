package main

import (
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The two apps docs show one rooms example. The browser suite runs
// docs/APPS.md's copy, so the page must carry the same text.
func TestAppsDocsShowTheSameRoomsExample(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	_, after, ok := strings.Cut(read("docs/APPS.md"), "```html\n")
	example, _, closed := strings.Cut(after, "```")
	if !ok || !closed {
		t.Fatal("docs/APPS.md has no html example")
	}
	if !strings.Contains(html.UnescapeString(read("web/apps.html")), example) {
		t.Error("web/apps.html does not carry docs/APPS.md's rooms example")
	}
}

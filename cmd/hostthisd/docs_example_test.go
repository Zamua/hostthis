package main

import (
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The three docs show one rooms example. The browser suite runs the README's
// copy, so the others must be the same text.
func TestDocsShowTheSameRoomsExample(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	_, after, ok := strings.Cut(read("README.md"), "```html\n")
	example, _, closed := strings.Cut(after, "```")
	if !ok || !closed {
		t.Fatal("README.md has no html example")
	}
	if !strings.Contains(read("web/llms.txt"), example) {
		t.Error("web/llms.txt does not carry the README's rooms example")
	}
	if !strings.Contains(html.UnescapeString(read("web/landing.html")), example) {
		t.Error("web/landing.html does not carry the README's rooms example")
	}
}

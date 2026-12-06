package service

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// The name rule (docs/SPEC.md: 1-60 chars, any printable Unicode except
// newlines) holds on create as it does on rename.
func TestUpload_Create_RefusesAnInvalidName(t *testing.T) {
	for _, name := range []string{
		"two\nlines", "carriage\rreturn", "tab\there", "bell\a", "nul\x00", "bad\xffutf8",
		strings.Repeat("x", 61),
	} {
		u, repo, _ := newStackWithBlobs(t, newFakeBlobs())
		_, err := u.Create(context.Background(), bytes.NewReader([]byte("<p>x</p>")), ownerOf("key:owner"), name, "")
		if !errors.Is(err, ErrInvalidName) {
			t.Fatalf("create with name %q: err = %v, want ErrInvalidName", name, err)
		}
		if list, _ := repo.ListByOwner(ownerOf("key:owner").String()); len(list) != 0 {
			t.Fatalf("create with name %q left %d pastes", name, len(list))
		}
	}
}

func TestUpload_Create_AcceptsAValidName(t *testing.T) {
	for _, name := range []string{"Acme prototype v3", "café ☕ 日本", strings.Repeat("é", 60)} {
		u, _, done := newStackWithBlobs(t, newFakeBlobs())
		if _, err := u.Create(context.Background(), bytes.NewReader([]byte("<p>x</p>")), ownerOf("key:owner"), name, ""); err != nil {
			t.Fatalf("create with name %q: %v", name, err)
		}
		waitFinalize(t, done)
	}
}

func TestValidName_PrintableOnly(t *testing.T) {
	for name, want := range map[string]bool{
		"ok": true, "a b": true, "": false, "x\ty": false, "x\u200by": false, "x\u0085y": false,
	} {
		if got := validName(name); got != want {
			t.Errorf("validName(%q) = %v, want %v", name, got, want)
		}
	}
}

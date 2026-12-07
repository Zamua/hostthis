package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

var errSource = errors.New("source broke")

// brokenSource yields some bytes and then fails.
func brokenSource() io.Reader {
	return io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("partial "), 1<<16)), iotest.ErrReader(errSource))
}

// A failed append can leave part of a member in the spill, so the pack takes
// nothing more and is never written.
func TestBlobPack_AFailedAppendEndsThePack(t *testing.T) {
	for name, add := range map[string]func(*blobPack) error{
		"Append":       func(p *blobPack) error { _, _, err := p.Append(brokenSource()); return err },
		"AppendStored": func(p *blobPack) error { _, _, err := p.AppendStored(brokenSource()); return err },
	} {
		t.Run(name, func(t *testing.T) {
			inner := newFakeDurable()
			opened, err := NewCompressedBlobStore(inner).OpenPack("uploads/u1/0")
			if err != nil {
				t.Fatal(err)
			}
			pack := opened.(*blobPack)
			defer pack.Close() //nolint:errcheck
			if _, _, err := pack.Append(bytes.NewReader([]byte("first"))); err != nil {
				t.Fatal(err)
			}
			if err := add(pack); !errors.Is(err, errSource) {
				t.Fatalf("failed append = %v, want the source's error", err)
			}
			if _, _, err := pack.Append(bytes.NewReader([]byte("next"))); !errors.Is(err, errSource) {
				t.Fatalf("Append after a failure = %v, want refusal", err)
			}
			if _, _, err := pack.AppendStored(bytes.NewReader([]byte("next"))); !errors.Is(err, errSource) {
				t.Fatalf("AppendStored after a failure = %v, want refusal", err)
			}
			if err := pack.Commit(context.Background()); !errors.Is(err, errSource) {
				t.Fatalf("Commit after a failure = %v, want refusal", err)
			}
			if inner.raw("uploads/u1/0") != nil {
				t.Fatal("a broken pack was written")
			}
		})
	}
}

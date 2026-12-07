package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"testing"
	"testing/iotest"

	"github.com/Zamua/hostthis/internal/domain"
)

// A stored object cut anywhere reads as an error, never as a shorter file, and
// the decoder pool serves the next read.
func TestCompressedBlobStore_TruncatedObjectNeverReadsShort(t *testing.T) {
	body := make([]byte, 300<<10)
	_, _ = rand.Read(body)
	inner := newFakeDurable()
	c := NewCompressedBlobStore(inner)
	putEncoded(t, c, "uploads/u1/0", body)
	whole := inner.raw("uploads/u1/0")

	n := len(whole)
	for _, cut := range []int{2, 4, 5, 12, n / 2, n - 5, n - 4, n - 1} {
		inner.putRaw("uploads/u1/1", whole[:cut])
		rc, _, err := c.Read(context.Background(), domain.ManifestEntry{Key: "uploads/u1/1"})
		if err == nil {
			_, err = io.ReadAll(rc)
			_ = rc.Close()
		}
		if err == nil {
			t.Fatalf("an object cut at %d of %d bytes read without an error", cut, n)
		}
		if got := readKey(t, c, "uploads/u1/0"); !bytes.Equal(got, body) {
			t.Fatalf("after the cut at %d the whole object read %d bytes", cut, len(got))
		}
	}
}

// brokenReads serves objects whose stream fails after ok bytes.
type brokenReads struct {
	*fakeDurable
	ok int64
}

func (b brokenReads) GetReader(key string) (io.ReadCloser, int64, error) {
	rc, size, err := b.fakeDurable.GetReader(key)
	if err != nil {
		return nil, 0, err
	}
	return io.NopCloser(io.MultiReader(io.LimitReader(rc, b.ok), iotest.ErrReader(errSource))), size, nil
}

// A transport failure is reported as itself, not as a damaged object.
func TestCompressedBlobStore_ReadFailureIsNotDamage(t *testing.T) {
	inner := newFakeDurable()
	putEncoded(t, NewCompressedBlobStore(inner), "uploads/u1/0", []byte("body"))
	for _, ok := range []int64{0, 2, 4} {
		c := NewCompressedBlobStore(brokenReads{inner, ok})
		_, _, err := c.Read(context.Background(), domain.ManifestEntry{Key: "uploads/u1/0"})
		if !errors.Is(err, errSource) || errors.Is(err, errUnframed) || errors.Is(err, errNoFrame) {
			t.Fatalf("read failing after %d bytes = %v, want the transport error", ok, err)
		}
	}
}

func TestCompressedBlobStore_AFailedSourceWritesNothing(t *testing.T) {
	inner := newFakeDurable()
	c := NewCompressedBlobStore(inner)
	c.SpillDir = t.TempDir()
	if _, err := c.StageEncoding(context.Background(), "uploads/u1/0", brokenSource()); !errors.Is(err, errSource) {
		t.Fatalf("StageEncoding = %v, want the source's error", err)
	}
	if inner.raw("uploads/u1/0") != nil {
		t.Fatal("a partial body was stored")
	}
	if left, _ := os.ReadDir(c.SpillDir); len(left) != 0 {
		t.Fatalf("%d spill file(s) left behind", len(left))
	}
}

func TestCompressedBlobStore_DeleteObjectStaysUnderUploads(t *testing.T) {
	inner := newFakeDurable()
	c := NewCompressedBlobStore(inner)
	inner.putRaw("static/app.js", []byte("x"))
	if err := c.DeleteObject(context.Background(), "static/app.js"); err == nil {
		t.Fatal("deleted an object outside uploads/")
	}
	if inner.raw("static/app.js") == nil {
		t.Fatal("the object is gone")
	}
}

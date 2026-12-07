package service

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
	"github.com/Zamua/hostthis/internal/zstdenc"
)

func assertNoStagingFiles(t *testing.T, dir string) {
	t.Helper()
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("%d staging file(s) left behind", len(left))
	}
}

// An incompressible body just under the cap crosses it by the framing alone,
// and only once Close emits the final partial block.
func TestStreamUpload_CapCrossedByTheLastBlockIsRefused(t *testing.T) {
	body := make([]byte, domain.MaxPasteBytes-4)
	_, _ = rand.Read(body)
	// Pin where it trips: streamUpload returns the same error from either place.
	zw, err := zstdenc.NewWriter(&cappedWriter{inner: io.Discard, limit: domain.MaxPasteBytes + len(zstdenc.Magic)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(body); err != nil {
		t.Fatalf("Write = %v, want the cap to hold until Close", err)
	}
	if err := zw.Close(); !errors.Is(err, errCompressedCapExceeded) {
		t.Fatalf("Close = %v, want the compressed cap", err)
	}

	dir := t.TempDir()
	if _, err := streamUpload(bytes.NewReader(body), dir); !errors.Is(err, errCompressedCapExceeded) {
		t.Fatalf("streamUpload = %v, want the compressed cap", err)
	}
	assertNoStagingFiles(t, dir)
}

func TestStreamUpload_AFailedSourceLeavesNoStagingFile(t *testing.T) {
	broke := errors.New("session dropped")
	dir := t.TempDir()
	r := io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("half a paste "), 1<<16)), iotest.ErrReader(broke))
	if _, err := streamUpload(r, dir); !errors.Is(err, broke) {
		t.Fatalf("streamUpload = %v, want the source's error", err)
	}
	assertNoStagingFiles(t, dir)
}

// An archive that ends inside a file fails the deploy: no object, no site.
func TestDeploySite_ArchiveCutInsideAMemberCommitsNothing(t *testing.T) {
	d, _, _, ledger := deployStack(t)
	body := make([]byte, 256<<10)
	_, _ = rand.Read(body)
	arc := gzipTarEntries(t, [][2]string{{"index.html", "<h1>first</h1>"}, {"data.bin", string(body)}})
	owner := "key:cutarchive"
	if _, err := d.Deploy(context.Background(), bytes.NewReader(arc[:len(arc)/2]), ownerOf(owner)); err == nil {
		t.Fatal("a truncated archive deployed")
	}
	noSites(t, owner)
	assertNoObjects(t, ledger)
}

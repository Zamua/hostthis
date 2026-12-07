package ssh_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
	hostssh "github.com/Zamua/hostthis/internal/ssh"
	"github.com/Zamua/hostthis/internal/storage"
	"github.com/Zamua/hostthis/internal/worker"
)

// busyAppendRepo refuses every append because another change is settling.
type busyAppendRepo struct{ *worker.PasteRepo }

func (busyAppendRepo) AppendVersionWithQuotaCheck(context.Context, domain.Slug, string, domain.ContentKind,
	string, domain.Manifest, int, int64, time.Time,
) (domain.AppendResult, error) {
	return domain.AppendResult{}, domain.ErrBusy
}

// A busy paste tells the user to retry, without the storage sentinel's prefix.
func TestUpdate_BusyPasteSaysRetry(t *testing.T) {
	s := startStack(t, withManageRepo(func(r *worker.PasteRepo) service.PasteAdmin { return busyAppendRepo{r} }))
	stdout, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
	slug := extractSlug(stdout)

	_, stderr, exit := s.run(slug, []byte("<!doctype html><p>v2</p>"))
	if exit != hostssh.ExitErr {
		t.Fatalf("exit = %d, want %d (stderr %q)", exit, hostssh.ExitErr, stderr)
	}
	if want := "hostthis: another change to this paste is still settling; retry shortly\n"; stderr != want {
		t.Fatalf("stderr = %q, want %q", stderr, want)
	}
}

// busyBlobs refuses writes with the store-busy sentinel once busy is set.
type busyBlobs struct {
	storage.InnerBlobStore
	busy *atomic.Bool
}

func (b busyBlobs) Put(key string, r io.Reader, size int64) error {
	if b.busy.Load() {
		return fmt.Errorf("blob put %s: %w", key, domain.ErrStoreBusy)
	}
	return b.InnerBlobStore.Put(key, r, size)
}

// A write the blob store could not admit in time tells the user to retry, on
// every synchronous write path.
func TestUpload_StoreBusySaysTryAgain(t *testing.T) {
	var busy atomic.Bool
	s := startStack(t, withSites(), withRawBlobs(func(raw storage.InnerBlobStore) storage.InnerBlobStore {
		return busyBlobs{InnerBlobStore: raw, busy: &busy}
	}))
	pasteOut, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
	arc := makeSiteArchive(t, map[string]string{"index.html": "<h1>v1</h1>"})
	siteOut, _, _ := s.run("", arc)
	busy.Store(true)

	for _, tc := range []struct {
		name  string
		slug  string
		stdin []byte
	}{
		{"new paste", "", []byte("<!doctype html><p>new</p>")},
		{"paste update", extractSlug(pasteOut), []byte("<!doctype html><p>v2</p>")},
		{"site deploy", "", arc},
		{"site redeploy", extractSlug(siteOut), arc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, exit := s.run(tc.slug, tc.stdin)
			if exit != hostssh.ExitErr {
				t.Fatalf("exit = %d, want %d (stderr %q)", exit, hostssh.ExitErr, stderr)
			}
			if want := "hostthis: busy storing other uploads; try again in a minute\n"; stderr != want {
				t.Fatalf("stderr = %q, want %q", stderr, want)
			}
		})
	}
}

// A new paste whose bytes cannot be stored prints no URL, says nothing was
// saved, exits nonzero and leaves no paste behind.
func TestUpload_FailedWriteSavesNothing(t *testing.T) {
	var fail atomic.Bool
	s := startStack(t, withRawBlobs(func(raw storage.InnerBlobStore) storage.InnerBlobStore {
		return failingBlobs{InnerBlobStore: raw, fail: &fail}
	}))
	fail.Store(true)

	stdout, stderr, exit := s.run("", []byte("<!doctype html><p>doomed</p>"))
	if exit != hostssh.ExitErr || stdout != "" {
		t.Fatalf("exit %d stdout %q, want %d and no URL", exit, stdout, hostssh.ExitErr)
	}
	if want := "hostthis: could not store your upload, nothing was saved (ref "; !strings.HasPrefix(stderr, want) || strings.Contains(stderr, "bucket down") {
		t.Fatalf("stderr = %q, want %q... without the internal error", stderr, want)
	}
	if list, _, _ := s.run("list", nil); strings.Contains(list, "http") {
		t.Fatalf("list after the failed upload = %q, want no paste", list)
	}
}

type failingBlobs struct {
	storage.InnerBlobStore
	fail *atomic.Bool
}

func (b failingBlobs) Put(key string, r io.Reader, size int64) error {
	if b.fail.Load() {
		return errors.New("bucket down")
	}
	return b.InnerBlobStore.Put(key, r, size)
}

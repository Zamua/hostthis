package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/storage"
	"github.com/Zamua/hostthis/internal/worker"
	"github.com/Zamua/hostthis/internal/zstdenc"
)

// fakeBlobs is a controllable raw object store for the lifecycle tests: it can
// be told to fail Put and records what it stored and deleted.
type fakeBlobs struct {
	mu       sync.Mutex
	stored   map[string][]byte
	deleted  []string
	failPut  bool
	putCalls int
	// onPut, when non-nil, runs before each Put stores anything.
	onPut func()
}

func newFakeBlobs() *fakeBlobs { return &fakeBlobs{stored: map[string][]byte{}} }

func (f *fakeBlobs) Put(key string, body io.Reader, size int64) error {
	if f.onPut != nil {
		f.onPut()
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(b)) != size {
		return errors.New("precompressed size mismatch")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putCalls++
	if f.failPut {
		return errors.New("simulated blob write failure")
	}
	f.stored[key] = b
	return nil
}

func (f *fakeBlobs) GetReader(key string) (io.ReadCloser, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.stored[key]
	if !ok {
		return nil, 0, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

func (f *fakeBlobs) GetRange(key string, offset, length int64) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.stored[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b[offset : offset+length])), nil
}

func (f *fakeBlobs) DeletePrefix(prefix string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, prefix)
	for key := range f.stored {
		if strings.HasPrefix(key, prefix) {
			delete(f.stored, key)
		}
	}
	return nil
}

func (f *fakeBlobs) has(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.stored[key]
	return ok
}

func (f *fakeBlobs) deletedPrefixes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

// fakeBlobUnit is the production encoding over a fake raw store.
func fakeBlobUnit() BlobUnit { return storage.NewCompressedBlobStore(newFakeBlobs()) }

// newStackWithBlobs wires the real metadata repo with a caller-supplied raw
// blob store under the production encoding.
func newStackWithBlobs(t *testing.T, blobs storage.InnerBlobStore) (*Upload, *worker.PasteRepo) {
	t.Helper()
	repo := newRepo(t)
	return NewUpload(repo, storage.NewCompressedBlobStore(blobs)), repo
}

// publishSpy records what each Publish found in the store.
type publishSpy struct {
	PasteRepo
	blobs  *fakeBlobs
	stored []bool
}

func (r *publishSpy) Publish(ctx context.Context, p domain.Paste, userCap int64, now time.Time, podLink string) (int64, error) {
	r.stored = append(r.stored, r.blobs.has(p.RootEntry().Key))
	return r.PasteRepo.Publish(ctx, p, userCap, now, podLink)
}

// The bytes are durable before the row exists, and the row is ready.
func TestUpload_Create_WritesBytesThenPublishesReady(t *testing.T) {
	blobs := newFakeBlobs()
	inner := newRepo(t)
	repo := &publishSpy{PasteRepo: inner, blobs: blobs}
	u := NewUpload(repo, storage.NewCompressedBlobStore(blobs))
	res, err := u.Create(context.Background(), strings.NewReader("<p>ready</p>"), ownerOf("key:owner"), "", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !slices.Equal(repo.stored, []bool{true}) {
		t.Fatalf("object stored at each publish = %v, want one publish after the write", repo.stored)
	}
	got, err := inner.Get(res.Paste.Slug)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != domain.PasteStatusReady || res.Paste.Status != domain.PasteStatusReady {
		t.Fatalf("status = %q returned %q, want ready", got.Status, res.Paste.Status)
	}
	if deleted := blobs.deletedPrefixes(); len(deleted) != 0 {
		t.Fatalf("a successful create deleted %v", deleted)
	}
}

// A failed write fails the create, publishes nothing, charges nothing and
// deletes what it staged.
func TestUpload_Create_FailedWriteLeavesNoPaste(t *testing.T) {
	blobs := newFakeBlobs()
	blobs.failPut = true
	repo := &publishSpy{PasteRepo: newRepo(t), blobs: blobs}
	u := NewUpload(repo, storage.NewCompressedBlobStore(blobs))
	_, err := u.Create(context.Background(), strings.NewReader("<p>doomed</p>"), ownerOf("key:owner"), "", "")
	if err == nil || !strings.Contains(err.Error(), "blob write: simulated blob write failure") {
		t.Fatalf("create = %v, want the write's error", err)
	}
	if len(repo.stored) != 0 {
		t.Fatalf("published %d times after a failed write", len(repo.stored))
	}
	if deleted := blobs.deletedPrefixes(); len(deleted) != 1 {
		t.Fatalf("deleted prefixes = %v, want the failed upload's", deleted)
	}
}

// An over-quota create is refused by the commit, and its object is deleted.
func TestUpload_Create_RefusedCommitDeletesTheObject(t *testing.T) {
	blobs := newFakeBlobs()
	repo := &refusingRepo{PasteRepo: newRepo(t), err: domain.ErrOverUserQuota}
	u := NewUpload(repo, storage.NewCompressedBlobStore(blobs))
	if _, err := u.Create(context.Background(), strings.NewReader("<p>over</p>"), ownerOf("key:owner"), "", ""); !errors.Is(err, ErrOverQuota) {
		t.Fatalf("create = %v, want over quota", err)
	}
	if len(blobs.stored) != 0 || len(blobs.deletedPrefixes()) != 1 {
		t.Fatalf("stored %d, deleted %v; want the object gone", len(blobs.stored), blobs.deletedPrefixes())
	}
}

// A commit whose outcome is unknown may still publish, so its bytes are kept.
func TestUpload_Create_UnknownCommitKeepsTheObject(t *testing.T) {
	blobs := newFakeBlobs()
	repo := &refusingRepo{PasteRepo: newRepo(t), err: errors.New("lost answer")}
	u := NewUpload(repo, storage.NewCompressedBlobStore(blobs))
	if _, err := u.Create(context.Background(), strings.NewReader("<p>maybe</p>"), ownerOf("key:owner"), "", ""); err == nil {
		t.Fatal("create succeeded")
	}
	if len(blobs.stored) != 1 || len(blobs.deletedPrefixes()) != 0 {
		t.Fatalf("stored %d, deleted %v; want the object kept", len(blobs.stored), blobs.deletedPrefixes())
	}
}

// totalRepo reports a scripted charged total.
type totalRepo struct {
	PasteRepo
	used int
	err  error
}

func (r totalRepo) SumActiveBytesByOwner(string, time.Time) (int, error) { return r.used, r.err }

// An owner with no room left is refused before anything is written; a total
// that cannot be read leaves the decision to the commit.
func TestUpload_Create_PreChecksQuotaBeforeWriting(t *testing.T) {
	for name, tc := range map[string]struct {
		used int
		err  error
		puts int
		want error
	}{
		"full":       {used: domain.UserQuotaBytes, want: ErrOverQuota},
		"unreadable": {err: errors.New("cell unavailable"), puts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			blobs := newFakeBlobs()
			u := NewUpload(totalRepo{PasteRepo: newRepo(t), used: tc.used, err: tc.err}, storage.NewCompressedBlobStore(blobs))
			_, err := u.Create(context.Background(), strings.NewReader("<p>x</p>"), ownerOf("key:owner"), "", "")
			if !errors.Is(err, tc.want) || blobs.putCalls != tc.puts {
				t.Fatalf("create = %v with %d writes, want %v with %d", err, blobs.putCalls, tc.want, tc.puts)
			}
		})
	}
}

// movedRepo refuses the first publish as minted for the wrong pod link.
type movedRepo struct {
	PasteRepo
	published []domain.Paste
}

func (r *movedRepo) SumActiveBytesByOwner(string, time.Time) (int, error) { return 0, nil }

func (r *movedRepo) Publish(_ context.Context, p domain.Paste, _ int64, _ time.Time, _ string) (int64, error) {
	r.published = append(r.published, p)
	if len(r.published) == 1 {
		return 0, &domain.PodMovedError{Link: "abc123"}
	}
	return 0, nil
}

// A moved pod link rewrites the whole body under the new upload id and drops
// the first object.
func TestUpload_Create_PodMoveRewritesTheBody(t *testing.T) {
	blobs := newFakeBlobs()
	repo := &movedRepo{}
	u := NewUpload(repo, storage.NewCompressedBlobStore(blobs))
	if _, err := u.Create(context.Background(), strings.NewReader("<p>pod</p>"), ownerOf("key:owner"), "", ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	first, second := repo.published[0], repo.published[1]
	if blobs.has(first.RootEntry().Key) || !blobs.has(second.RootEntry().Key) {
		t.Fatalf("store holds %v, want only %s", blobs.stored, second.RootEntry().Key)
	}
	if n := len(blobs.stored[second.RootEntry().Key]); n != second.Size+len(zstdenc.Magic) {
		t.Fatalf("rewritten object is %d bytes, want %d", n, second.Size+len(zstdenc.Magic))
	}
}

// A client that leaves during the write gets no paste.
func TestUpload_Create_CancelledWritePublishesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	repo := &publishSpy{PasteRepo: newRepo(t), blobs: newFakeBlobs()}
	u := NewUpload(repo, cancellingBlobs{BlobUnit: fakeBlobUnit(), cancel: cancel})
	if _, err := u.Create(ctx, strings.NewReader("<p>gone</p>"), ownerOf("key:owner"), "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("create = %v, want cancelled", err)
	}
	if len(repo.stored) != 0 {
		t.Fatal("published after the client left")
	}
}

type cancellingBlobs struct {
	BlobUnit
	cancel context.CancelFunc
}

func (b cancellingBlobs) StagePrecompressed(ctx context.Context, _ string, _ io.Reader, _ int64) error {
	b.cancel()
	return ctx.Err()
}

type refusingRepo struct {
	PasteRepo
	err error
}

func (r *refusingRepo) Publish(context.Context, domain.Paste, int64, time.Time, string) (int64, error) {
	return 0, r.err
}

func (f *fakeBlobs) Delete(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, key)
	delete(f.stored, key)
	return nil
}

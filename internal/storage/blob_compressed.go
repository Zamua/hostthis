package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/zstdenc"
)

// zstdDecoderPool reuses streaming zstd decoders across blob reads. A fresh
// zstd.NewReader allocates a large working set (~10 MiB at the klauspost
// defaults) INDEPENDENT of the blob size, so paying it per GET would dominate
// the serve path's allocations. The GC reaps the pool under memory pressure.
//
// New never returns nil: zstd.NewReader(nil) only errors on invalid options.
var zstdDecoderPool = sync.Pool{
	New: func() any {
		d, _ := zstd.NewReader(nil)
		return d
	},
}

// getPooledDecoder borrows a decoder and points it at r via Reset, which
// reconfigures it for a new stream without re-allocating its buffers. A Reset
// error discards the decoder rather than pooling it, so a bad one is never
// handed out again.
func getPooledDecoder(r io.Reader) (*zstd.Decoder, error) {
	d := zstdDecoderPool.Get().(*zstd.Decoder)
	if err := d.Reset(r); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// putPooledDecoder detaches the decoder from its stream and returns it to the
// pool. Reset(nil), NOT Close: Close frees the very buffers the pool exists to
// keep warm. A failed Reset frees the decoder instead of pooling it.
func putPooledDecoder(d *zstd.Decoder) {
	if err := d.Reset(nil); err != nil {
		d.Close()
		return
	}
	zstdDecoderPool.Put(d)
}

// CompressedBlobStore is the service byte plane over a raw object store: it
// owns the at-rest encoding and the per-upload object namespace.
type CompressedBlobStore struct {
	Inner InnerBlobStore
	// SpillDir holds encoding and pack spill files; "" is the OS temp dir.
	SpillDir string
}

// InnerBlobStore is the raw object store under the at-rest encoding. Known
// lengths let the Worker send a Content-Length instead of a chunked body.
type InnerBlobStore interface {
	Put(key string, r io.Reader, size int64) error
	GetReader(key string) (io.ReadCloser, int64, error)
	// GetRange streams length bytes of key starting at offset.
	GetRange(key string, offset, length int64) (io.ReadCloser, error)
	DeletePrefix(prefix string) error
	// Delete removes one object; a missing one succeeds.
	Delete(key string) error
}

func NewCompressedBlobStore(inner InnerBlobStore) *CompressedBlobStore {
	return &CompressedBlobStore{Inner: inner}
}

// StagePrecompressed streams a body already in the at-rest format.
func (c *CompressedBlobStore) StagePrecompressed(ctx context.Context, key string, r io.Reader, size int64) error {
	return putContext(ctx, c.Inner, key, r, size)
}

// AdmitWrite takes the store's admission for a later StagePrecompressed of
// size bytes, failing with domain.ErrStoreBusy when the store stays too busy.
// The returned context must be the one passed to that StagePrecompressed, and
// release called once the write has ended. A store with no admission control
// admits at once.
func (c *CompressedBlobStore) AdmitWrite(ctx context.Context, size int64) (context.Context, func(), error) {
	if inner, ok := c.Inner.(admittingStore); ok {
		return inner.Admit(ctx, size)
	}
	return ctx, func() {}, nil
}

// admittingStore is an inner store that queues its writes.
type admittingStore interface {
	Admit(ctx context.Context, size int64) (context.Context, func(), error)
	contextPutter
}

// contextPutter is an inner store whose writes end when their context does.
type contextPutter interface {
	PutContext(ctx context.Context, key string, r io.Reader, size int64) error
}

// putContext writes through inner, passing ctx along when inner takes one.
func putContext(ctx context.Context, inner InnerBlobStore, key string, r io.Reader, size int64) error {
	if p, ok := inner.(contextPutter); ok {
		return p.PutContext(ctx, key, r, size)
	}
	return inner.Put(key, r, size)
}

// StageEncoding spills the encoded body to disk, so the store receives a known
// length without the payload being held in memory.
func (c *CompressedBlobStore) StageEncoding(ctx context.Context, key string, r io.Reader) (int, error) {
	spill, err := os.CreateTemp(c.SpillDir, "hostthis-blob-*")
	if err != nil {
		return 0, fmt.Errorf("create blob spill: %w", err)
	}
	defer os.Remove(spill.Name()) //nolint:errcheck
	defer spill.Close()           //nolint:errcheck

	enc, err := zstdenc.NewWriter(spill)
	if err != nil {
		return 0, fmt.Errorf("compressed blob write magic: %w", err)
	}
	if _, err := io.Copy(enc, r); err != nil {
		_ = enc.Close()
		return 0, fmt.Errorf("compressed blob encode: %w", err)
	}
	if err := enc.Close(); err != nil {
		return 0, fmt.Errorf("compressed blob close encoder: %w", err)
	}
	total, err := spill.Seek(0, io.SeekCurrent)
	if err == nil {
		_, err = spill.Seek(0, io.SeekStart)
	}
	if err != nil {
		return 0, fmt.Errorf("rewind blob spill: %w", err)
	}
	if err := c.StagePrecompressed(ctx, key, spill, total); err != nil {
		return 0, err
	}
	return int(total) - len(zstdenc.Magic), nil
}

// Read streams the UNCOMPRESSED bytes an entry names, whole object or pack
// slice. The caller MUST Close
// it: Close releases both the zstd decoder and the inner reader. The int64 is
// the inner COMPRESSED length, so it must not be used as a Content-Length. An
// entry without a key never reaches the store (docs/SPEC.md "Entries without
// an object key").
func (c *CompressedBlobStore) Read(_ context.Context, entry domain.ManifestEntry) (io.ReadCloser, int64, error) {
	if entry.Key == "" {
		return nil, 0, domain.ErrNotFound
	}
	ref := entry.Ref()
	var inner io.ReadCloser
	var size int64
	var err error
	if ref.Length > 0 {
		inner, err = c.Inner.GetRange(ref.Key, ref.Offset, ref.Length)
		size = ref.Length
	} else {
		inner, size, err = c.Inner.GetReader(ref.Key)
	}
	if err != nil {
		return nil, 0, err
	}
	dec, err := decodeCompressedStream(inner, entry.Validator())
	if err != nil {
		return nil, 0, err
	}
	return dec, size, nil
}

// OpenPack starts a pack spilled to disk, so the store receives one known
// length without the pack being held in memory.
func (c *CompressedBlobStore) OpenPack(key string) (domain.BlobPack, error) {
	spill, err := os.CreateTemp(c.SpillDir, "hostthis-pack-*")
	if err != nil {
		return nil, fmt.Errorf("create pack spill: %w", err)
	}
	return &blobPack{inner: c.Inner, key: key, spill: spill}, nil
}

// blobPack is a pack being built. Each member is a complete at-rest blob, so a
// slice decodes exactly like a whole object.
type blobPack struct {
	inner InnerBlobStore
	key   string
	spill *os.File
	n     int64
	// broken is set by a failed append, which can leave part of a member in
	// the spill, past the offsets counted so far.
	broken error
}

func (p *blobPack) fail(err error) (int64, int64, error) {
	p.broken = fmt.Errorf("pack unusable after a failed append: %w", err)
	return 0, 0, err
}

// Append encodes r as the next member and returns its stored span.
func (p *blobPack) Append(r io.Reader) (int64, int64, error) {
	if p.broken != nil {
		return 0, 0, p.broken
	}
	off := p.n
	cw := &countingWriter{w: p.spill}
	enc, err := zstdenc.NewWriter(cw)
	if err != nil {
		return p.fail(fmt.Errorf("pack member write magic: %w", err))
	}
	if _, err := io.Copy(enc, r); err != nil {
		_ = enc.Close()
		return p.fail(fmt.Errorf("pack member encode: %w", err))
	}
	if err := enc.Close(); err != nil {
		return p.fail(fmt.Errorf("pack member close encoder: %w", err))
	}
	p.n += cw.n
	return off, cw.n, nil
}

// AppendStored copies r, already one at-rest member, as the next member.
func (p *blobPack) AppendStored(r io.Reader) (int64, int64, error) {
	if p.broken != nil {
		return 0, 0, p.broken
	}
	off := p.n
	n, err := io.Copy(p.spill, r)
	p.n += n
	if err != nil {
		return p.fail(fmt.Errorf("pack member copy: %w", err))
	}
	return off, n, nil
}

// Len is the stored length so far.
func (p *blobPack) Len() int64 { return p.n }

// Commit writes the pack as one object.
func (p *blobPack) Commit(ctx context.Context) error {
	if p.broken != nil {
		return p.broken
	}
	if _, err := p.spill.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind pack spill: %w", err)
	}
	return putContext(ctx, p.inner, p.key, p.spill, p.n)
}

// Close removes the spill.
func (p *blobPack) Close() error {
	_ = p.spill.Close()
	return os.Remove(p.spill.Name())
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// DeleteUpload deletes every object under the upload's prefix.
func (c *CompressedBlobStore) DeleteUpload(_ context.Context, uploadID string) error {
	if !domain.ValidUploadID(uploadID) {
		return fmt.Errorf("blob: invalid upload id %q", uploadID)
	}
	return c.Inner.DeletePrefix(domain.UploadPrefix(uploadID))
}

// ReadStored streams an object's at-rest bytes, undecoded.
func (c *CompressedBlobStore) ReadStored(_ context.Context, key string) (io.ReadCloser, error) {
	rc, _, err := c.Inner.GetReader(key)
	return rc, err
}

// DeleteObject deletes one object of an upload.
func (c *CompressedBlobStore) DeleteObject(_ context.Context, key string) error {
	if !strings.HasPrefix(key, "uploads/") {
		return fmt.Errorf("blob: object %q is not under an upload", key)
	}
	return c.Inner.Delete(key)
}

// errUnframed marks a stored object that lacks the at-rest magic. Every write
// frames its object, so such an object is damaged.
var errUnframed = errors.New("object lacks the at-rest magic")

// errNoFrame marks a stored object holding the magic and nothing after it.
// The encoder writes a frame even for empty input, so such an object is
// damaged rather than empty.
var errNoFrame = errors.New("object holds the at-rest magic and no zstd frame")

// decodeCompressedStream wraps a stored blob stream with decompression and
// closes the underlying reader on every error path. label identifies failures.
func decodeCompressedStream(rc io.ReadCloser, label string) (io.ReadCloser, error) {
	var hdr [len(zstdenc.Magic)]byte
	_, err := io.ReadFull(rc, hdr[:])
	switch {
	case err == io.EOF || err == io.ErrUnexpectedEOF || (err == nil && hdr != zstdenc.Magic):
		err = fmt.Errorf("compressed blob %s: %w", label, errUnframed)
	case err != nil:
		err = fmt.Errorf("compressed blob read header %s: %w", label, err)
	}
	if err != nil {
		_ = rc.Close()
		return nil, err
	}
	// A zero-frame stream decodes as empty without error.
	var first [1]byte
	if _, err := io.ReadFull(rc, first[:]); err != nil {
		_ = rc.Close()
		if err == io.EOF {
			return nil, fmt.Errorf("compressed blob %s: %w", label, errNoFrame)
		}
		return nil, fmt.Errorf("compressed blob read %s: %w", label, err)
	}
	dec, err := getPooledDecoder(io.MultiReader(bytes.NewReader(first[:]), rc))
	if err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("compressed blob %s: zstd reader: %w", label, err)
	}
	return &zstdReadCloser{dec: dec, inner: rc}, nil
}

// zstdReadCloser couples a streaming zstd decoder to its inner reader so Close
// releases both.
type zstdReadCloser struct {
	dec   *zstd.Decoder
	inner io.ReadCloser
}

func (z *zstdReadCloser) Read(b []byte) (int, error) { return z.dec.Read(b) }

func (z *zstdReadCloser) Close() error {
	// Pooled rather than Closed, so the buffers stay warm. Safe even when the
	// caller stopped short of EOF (an aborted download): Reset readies the
	// decoder regardless.
	putPooledDecoder(z.dec)
	z.dec = nil
	return z.inner.Close()
}

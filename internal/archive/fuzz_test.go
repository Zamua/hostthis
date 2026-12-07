package archive_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io/fs"
	"testing"

	"github.com/Zamua/hostthis/internal/archive"
)

// FuzzUntar builds a two-entry archive from the fuzzed parts, so the guards are
// reached rather than the gzip and tar checksums, and also feeds the body as a
// raw stream. Whatever the outcome, only clean relative paths reach the sink,
// and no more bytes than the budget: one past it detects the overflow, which
// fails the upload.
func FuzzUntar(f *testing.F) {
	for _, name := range []string{
		"index.html", "./index.html", "css/style.css", "../escape.html", "a/../../b.html",
		"/absolute.html", `..\windows\evil.html`, ".hostthis-keep", ".hostthis-immutable", "a/", "",
	} {
		f.Add(name, "other.js", []byte("<h1>hi</h1>"), byte(tar.TypeReg), int64(1<<20))
	}
	f.Add("index.html", "evil", []byte("x"), byte(tar.TypeSymlink), int64(1<<20))
	f.Add("index.html", "big.html", bytes.Repeat([]byte("B"), 4096), byte(tar.TypeReg), int64(5000))

	f.Fuzz(func(t *testing.T, first, second string, body []byte, typeflag byte, budget int64) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for _, e := range []struct {
			name string
			flag byte
		}{{first, tar.TypeReg}, {second, typeflag}} {
			hdr := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: e.flag}
			if e.flag == tar.TypeReg {
				hdr.Size = int64(len(body))
			}
			// A header tar cannot express is simply absent from the archive.
			if err := tw.WriteHeader(hdr); err == nil && hdr.Size > 0 {
				_, _ = tw.Write(body)
			}
		}
		_ = tw.Close()
		_ = gz.Close()

		for _, stream := range [][]byte{buf.Bytes(), body} {
			sink := newRecordingSink()
			man, _, err := archive.Untar(bytes.NewReader(stream), sink, budget)
			for p := range sink.files {
				if !fs.ValidPath(p) || p == "." {
					t.Fatalf("path %q reached the sink", p)
				}
			}
			limit := max(budget, 0)
			if err != nil {
				limit++
			}
			if sink.total > limit {
				t.Fatalf("sink took %d bytes on a budget of %d (err %v)", sink.total, budget, err)
			}
			if err != nil {
				continue
			}
			for p := range man.Files {
				if !fs.ValidPath(p) || p == "." {
					t.Fatalf("path %q is in the manifest", p)
				}
			}
		}
	})
}

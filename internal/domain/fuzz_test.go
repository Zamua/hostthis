package domain_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/mime"
)

// FuzzDetectKind holds the classifier to its safety rules: a binary kind needs
// its format signature, and every other kind needs bytes that sniff as text,
// whatever the hint says.
func FuzzDetectKind(f *testing.F) {
	for _, b := range []string{
		"<!doctype html><h1>hi</h1>", "# title\n\ntext", "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n",
		"graph TD\n  A-->B\n", `{"a":1}`, "a,b,c\n1,2,3\n", "main;work 12\n",
		"%PDF-1.7\n", "\x1f\x8b\x08\x00", "\x7fELF\x02\x01", "",
	} {
		for _, hint := range []string{"", "html", "markdown", "pdf", "tgz", "text/plain", "nonsense"} {
			f.Add([]byte(b), hint)
		}
	}
	f.Fuzz(func(t *testing.T, b []byte, hint string) {
		kind, err := domain.DetectKind(b, hint, mime.Detect)
		if err != nil {
			if kind != "" {
				t.Fatalf("refused with kind %q: %v", kind, err)
			}
			return
		}
		switch kind {
		case "":
			t.Fatal("accepted with no kind")
		case domain.KindSite:
			if !domain.HasGzipMagic(b) {
				t.Fatal("site without the gzip signature")
			}
		case domain.KindPDF:
			if !domain.HasPDFMagic(b) {
				t.Fatal("pdf without the PDF signature")
			}
		default:
			head := b[:min(len(b), domain.MIMESniffLen)]
			if ct := mime.Detect(head); !strings.HasPrefix(ct, "text/") {
				t.Fatalf("%q for bytes that sniff as %s (hint %q)", kind, ct, hint)
			}
		}
	})
}

// FuzzParseRange: a satisfiable range lies inside the body, and any other
// verdict carries none.
func FuzzParseRange(f *testing.F) {
	for _, h := range []string{
		"bytes=0-", "bytes=0-99", "bytes=-5", "bytes=-0", "bytes=5-2", "bytes=100-", "bytes=0-1,3-4",
		"items=0-1", " Bytes = 1 - 2", "bytes=99999999999999999999-", "bytes=-99999999999999999999", "",
	} {
		f.Add(h, int64(100))
	}
	f.Fuzz(func(t *testing.T, header string, size int64) {
		if size <= 0 {
			t.Skip("ParseRange is defined for a non-empty body")
		}
		r, verdict := domain.ParseRange(header, size)
		if !slices.Contains([]domain.RangeVerdict{domain.RangeIgnored, domain.RangeSatisfiable, domain.RangeUnsatisfiable}, verdict) {
			t.Fatalf("unknown verdict %d", verdict)
		}
		if verdict != domain.RangeSatisfiable {
			if r != (domain.ByteRange{}) {
				t.Fatalf("verdict %d carries %+v", verdict, r)
			}
			return
		}
		if r.Start < 0 || r.Start >= size || r.Length < 1 || r.Length > size-r.Start {
			t.Fatalf("%q on %d bytes gave %+v", header, size, r)
		}
	})
}

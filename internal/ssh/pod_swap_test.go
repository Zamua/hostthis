package ssh_test

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/Zamua/hostthis/internal/zstdenc"
)

// swap rewrites the pod object holding old to hold other, as an owner can with
// their own pod.
func (p *fakePod) swap(t *testing.T, old, other string) {
	t.Helper()
	var enc bytes.Buffer
	zw, err := zstdenc.NewWriter(&enc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(zw, other); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for path, stored := range p.objects {
		if len(stored) < len(zstdenc.Magic) {
			continue
		}
		if got, err := dec.DecodeAll(stored[len(zstdenc.Magic):], nil); err == nil && string(got) == old {
			p.objects[path] = enc.Bytes()
			return
		}
	}
	t.Fatalf("no pod object holds the %d bytes", len(old))
}

func TestPodSwappedBytesAreNotServed(t *testing.T) {
	s := startPodStack(t, false, false)
	s.link(t)

	out, stderr, code := s.run("", []byte("# reviewed\n"))
	if code != 0 {
		t.Fatalf("paste: %d %s", code, stderr)
	}
	s.upload.WaitFinalize()
	doc := strings.TrimSpace(out) + "?raw"
	// Control: rewriting the same bytes still serves.
	s.pod.swap(t, "# reviewed\n", "# reviewed\n")
	if st, body := httpBody(t, doc); st != http.StatusOK || body != "# reviewed\n" {
		t.Fatalf("rewritten paste: %d %q", st, body)
	}
	// The same length, so only the digest can tell them apart.
	s.pod.swap(t, "# reviewed\n", "# swapped!\n")
	if st, body := httpBody(t, doc); st != http.StatusInternalServerError || strings.Contains(body, "swapped") {
		t.Fatalf("swapped paste: %d %q", st, body)
	}

	// A file of many chunks is sent as it is decoded, so it ends short.
	big := strings.Repeat("x", 2<<20)
	out, stderr, code = s.run("", siteArchive(t, map[string]string{"index.html": "<p>ok</p>", "big.bin": big}))
	if code != 0 {
		t.Fatalf("site: %d %s", code, stderr)
	}
	s.pod.swap(t, big, strings.Repeat("y", 2<<20))
	res, err := http.Get(strings.TrimSuffix(strings.TrimSpace(out), "/") + "/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(res.Body)
	if len(body) >= len(big) {
		t.Fatalf("swapped file arrived whole: %d bytes, err %v", len(body), err)
	}
}

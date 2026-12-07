package storage_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/storage"
	"github.com/Zamua/hostthis/internal/workertest"
)

// A put the Worker refuses transiently is resent whole until it lands or the
// waits run out; any other refusal is final.
func TestWorkerBlob_ResendsATransientRefusal(t *testing.T) {
	body := bytes.Repeat([]byte("hostthis"), 64<<10)
	for name, tc := range map[string]struct {
		statuses []int // answered in turn, the last one repeating
		calls    int
		ok       bool
	}{
		"500 then stored":       {[]int{500, 204}, 2, true},
		"503, 504, then stored": {[]int{503, 504, 204}, 3, true},
		"500 every time":        {[]int{500}, 3, false},
		"400":                   {[]int{400}, 1, false},
		"413":                   {[]int{413}, 1, false},
		"502":                   {[]int{502}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			var got [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got = append(got, b)
				w.WriteHeader(tc.statuses[min(len(got), len(tc.statuses))-1])
			}))
			defer srv.Close()
			s, err := storage.NewWorkerBlobStore(srv.URL, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			s.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			s.RetryWaits = []time.Duration{time.Millisecond, time.Millisecond}
			err = s.Put("uploads/u/0", spillOf(t, body), int64(len(body)))
			srv.Close() // got and logs are settled
			if (err == nil) != tc.ok {
				t.Fatalf("put = %v, want ok %v", err, tc.ok)
			}
			if len(got) != tc.calls {
				t.Fatalf("sent %d times, want %d", len(got), tc.calls)
			}
			for i, b := range got {
				if !bytes.Equal(b, body) {
					t.Fatalf("attempt %d sent %d of %d bytes", i+1, len(b), len(body))
				}
			}
			if n := strings.Count(logs.String(), "put retrying"); n != tc.calls-1 {
				t.Fatalf("logged %d resends, want %d: %s", n, tc.calls-1, logs.String())
			}
		})
	}
}

// A put that landed before its answer was lost is resent to the same key, so
// the Worker must take the same object twice.
func TestWorkerBlob_PutTwiceKeepsTheObject(t *testing.T) {
	s, err := storage.NewWorkerBlobStore(workertest.Endpoint(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("the same bytes")
	for range 2 {
		if err := s.Put("uploads/twice/0", spillOf(t, body), int64(len(body))); err != nil {
			t.Fatal(err)
		}
	}
	rc, size, err := s.GetReader("uploads/twice/0")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close() //nolint:errcheck
	got, err := io.ReadAll(rc)
	if err != nil || size != int64(len(body)) || !bytes.Equal(got, body) {
		t.Fatalf("read %q (size %d), %v", got, size, err)
	}
}

func spillOf(t *testing.T, body []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "spill-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	return f
}

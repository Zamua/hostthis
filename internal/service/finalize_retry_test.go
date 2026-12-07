package service

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/storage"
)

// A new paste's background write outlasts a blob Worker that errors once, and
// is marked failed, with the error logged, when every attempt errors.
func TestUpload_Finalize_ResendsToAFailingBlobWorker(t *testing.T) {
	for name, tc := range map[string]struct {
		failures int32
		want     domain.PasteStatus
	}{
		"errors once":   {1, domain.PasteStatusReady},
		"errors always": {99, domain.PasteStatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			var puts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.Method == http.MethodPut && puts.Add(1) <= tc.failures {
					http.Error(w, "error code: 1101", http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			blobs, err := storage.NewWorkerBlobStore(srv.URL, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			blobs.RetryWaits = []time.Duration{time.Millisecond, time.Millisecond}
			u, repo, done := newStackWithBlobs(t, blobs)
			var logs bytes.Buffer
			u.Logger = slog.New(slog.NewTextHandler(&logs, nil))

			res, err := u.Create(context.Background(), strings.NewReader("<!doctype html><h1>hi</h1>"), ownerOf("key:owner"), "", "")
			if err != nil {
				t.Fatal(err)
			}
			waitFinalize(t, done)
			p, err := repo.Get(res.Paste.Slug)
			if err != nil || p.Status != tc.want {
				t.Fatalf("status = %q, %v, want %q", p.Status, err, tc.want)
			}
			failed := tc.want == domain.PasteStatusFailed
			if got := strings.Contains(logs.String(), "blob write failed"); got != failed {
				t.Fatalf("failure logged %v, want %v: %s", got, failed, logs.String())
			}
			if want := min(tc.failures+1, 3); puts.Load() != want {
				t.Fatalf("puts = %d, want %d", puts.Load(), want)
			}
		})
	}
}

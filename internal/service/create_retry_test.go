package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/storage"
)

// A new paste's write outlasts a blob Worker that errors once; when every
// attempt errors, the create fails with the error and no paste exists.
func TestUpload_Create_ResendsToAFailingBlobWorker(t *testing.T) {
	for name, tc := range map[string]struct {
		failures int32
		ok       bool
	}{
		"errors once":   {1, true},
		"errors always": {99, false},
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
			u, repo := newStackWithBlobs(t, blobs)

			_, err = u.Create(context.Background(), strings.NewReader("<!doctype html><h1>hi</h1>"), ownerOf("key:owner"), "", "")
			if (err == nil) != tc.ok {
				t.Fatalf("create = %v, want success %v", err, tc.ok)
			}
			list, err := repo.ListByOwner("key:owner")
			if err != nil {
				t.Fatal(err)
			}
			if got := len(list) == 1; got != tc.ok {
				t.Fatalf("%d pastes after the create, want one only on success", len(list))
			}
			if want := min(tc.failures+1, 3); puts.Load() != want {
				t.Fatalf("puts = %d, want %d", puts.Load(), want)
			}
		})
	}
}

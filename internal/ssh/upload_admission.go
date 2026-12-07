package ssh

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/Zamua/hostthis/internal/domain"
)

// UploadAdmission bounds how many uploads one process runs at once, since each
// holds an encoder and stream buffers (docs/spec/blobs.md "Upload admission").
// Waiters are admitted FIFO. One owner may hold or wait for at most perOwner
// of the slots, and one client network at most perNetwork, so neither a single
// key nor many keys from one network can take them all.
type UploadAdmission struct {
	limit      int
	perOwner   int
	perNetwork int
	wait       time.Duration
	sem        *semaphore.Weighted
	waiting    atomic.Int64

	minBytes int64         // an admitted upload's least bytes per pacePer
	pacePer  time.Duration // of the server waiting on its client

	mu        sync.Mutex
	byOwner   map[domain.Owner]int // uploads admitted or waiting, per owner
	byNetwork map[string]int       // the same, per client network
}

// OwnerUploadsError refuses an upload whose owner already has Limit uploads
// admitted or waiting.
type OwnerUploadsError struct{ Limit int }

func (e *OwnerUploadsError) Error() string {
	return fmt.Sprintf("%d uploads already running for this key; try again when one finishes", e.Limit)
}

// NetworkUploadsError refuses an upload whose client network already has Limit
// uploads admitted or waiting.
type NetworkUploadsError struct{ Limit int }

func (e *NetworkUploadsError) Error() string {
	return fmt.Sprintf("%d uploads already running from this network; try again when one finishes", e.Limit)
}

// NewUploadAdmission admits at most limit uploads at once, at most perOwner of
// them for one owner; an upload not admitted within wait fails with
// domain.ErrStoreBusy.
func NewUploadAdmission(limit, perOwner int, wait time.Duration) (*UploadAdmission, error) {
	if limit < 1 {
		return nil, fmt.Errorf("upload admission: limit must be >= 1, got %d", limit)
	}
	if perOwner < 1 || perOwner > limit {
		return nil, fmt.Errorf("upload admission: per-key limit must be between 1 and the limit %d, got %d", limit, perOwner)
	}
	if wait <= 0 {
		return nil, fmt.Errorf("upload admission: wait must be positive, got %s", wait)
	}
	return &UploadAdmission{
		limit: limit, perOwner: perOwner, wait: wait,
		sem: semaphore.NewWeighted(int64(limit)), byOwner: map[domain.Owner]int{},
		byNetwork: map[string]int{},
	}, nil
}

// LimitPerNetwork caps the uploads one client network may have admitted or
// waiting at once (no cap until set).
func (a *UploadAdmission) LimitPerNetwork(n int) error {
	if n < 1 || n > a.limit {
		return fmt.Errorf("upload admission: per-network limit must be between 1 and the limit %d, got %d", a.limit, n)
	}
	a.perNetwork = n
	return nil
}

// Limit is the configured number of concurrent uploads.
func (a *UploadAdmission) Limit() int { return a.limit }

// RequirePace fails an admitted upload whose client sends fewer than minBytes
// over per of the server waiting on it; minBytes 0 turns it off.
func (a *UploadAdmission) RequirePace(minBytes int64, per time.Duration) error {
	if minBytes < 0 || (minBytes > 0 && per <= 0) {
		return fmt.Errorf("upload admission: pace must be a non-negative byte count over a positive window, got %d over %s", minBytes, per)
	}
	a.minBytes, a.pacePer = minBytes, per
	return nil
}

// Pace is the configured least bytes per window (0 for none), and the window.
func (a *UploadAdmission) Pace() (int64, time.Duration) { return a.minBytes, a.pacePer }

// PerOwner is the configured number of concurrent uploads for one owner.
func (a *UploadAdmission) PerOwner() int { return a.perOwner }

// PerNetwork is the configured number of concurrent uploads for one network,
// 0 for none.
func (a *UploadAdmission) PerNetwork() int { return a.perNetwork }

// Wait is the configured admission wait limit.
func (a *UploadAdmission) Wait() time.Duration { return a.wait }

// Waiting reports how many callers are queued for a slot.
func (a *UploadAdmission) Waiting() int { return int(a.waiting.Load()) }

// Acquire is AcquireFrom with no known network.
func (a *UploadAdmission) Acquire(ctx context.Context, owner domain.Owner) (release func(), err error) {
	return a.AcquireFrom(ctx, owner, "")
}

// AcquireFrom blocks until a slot frees. It fails at once with
// *OwnerUploadsError when owner is at its limit or *NetworkUploadsError when
// network is ("" counts under the owner only), with domain.ErrStoreBusy once
// the wait limit passes, or with ctx's error if ctx ends first. The returned
// release is safe to call more than once.
func (a *UploadAdmission) AcquireFrom(ctx context.Context, owner domain.Owner, network string) (release func(), err error) {
	if err := a.enter(owner, network); err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, a.wait)
	defer cancel()
	a.waiting.Add(1)
	err = a.sem.Acquire(wctx, 1)
	a.waiting.Add(-1)
	if err != nil {
		a.leave(owner, network)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("upload admission: %w", domain.ErrStoreBusy)
		}
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			a.sem.Release(1)
			a.leave(owner, network)
		})
	}, nil
}

// enter counts one more upload for owner and network, or refuses the first
// of them at its limit.
func (a *UploadAdmission) enter(owner domain.Owner, network string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byOwner[owner] >= a.perOwner {
		return &OwnerUploadsError{Limit: a.perOwner}
	}
	if network != "" && a.perNetwork > 0 && a.byNetwork[network] >= a.perNetwork {
		return &NetworkUploadsError{Limit: a.perNetwork}
	}
	a.byOwner[owner]++
	if network != "" {
		a.byNetwork[network]++
	}
	return nil
}

func (a *UploadAdmission) leave(owner domain.Owner, network string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byOwner[owner]--; a.byOwner[owner] <= 0 {
		delete(a.byOwner, owner)
	}
	if network == "" {
		return
	}
	if a.byNetwork[network]--; a.byNetwork[network] <= 0 {
		delete(a.byNetwork, network)
	}
}

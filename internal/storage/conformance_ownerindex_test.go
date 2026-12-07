package storage_test

// Backend-agnostic conformance for the OWNER INDEX: the listing, count and
// first-seen an owner sees, plus the repair that removes an entry whose paste
// is gone.
//
// Stated against a narrow interface so that a partial adapter can be gated by
// it while it is being built.
//
// The property that matters across backends is not how the index is stored but
// that it AGREES with the pastes: everything inserted appears, and an entry
// whose paste has vanished can be repaired away. The worker adapter keeps a
// denormalized summary in the identity cell.

import (
	"context"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
)

type ownerIndexRepo interface {
	InsertWithQuotaCheck(ctx context.Context, p domain.Paste, userCap int64, now time.Time) error
	Get(domain.Slug) (domain.Paste, error)
	ListByOwner(owner string) ([]domain.Paste, error)
	OwnerSummary(owner string, now time.Time) (domain.OwnerSummary, error)
	OwnerFirstSeen(owner string) (time.Time, error)
	DropStaleOwnerEntry(slug domain.Slug, owner string) (bool, error)
	SetName(slug domain.Slug, name string, wantIdentity domain.Identity, wantCreatedAt time.Time) error
	SumActiveBytesByOwner(owner string, now time.Time) (int, error)
	Delete(slug domain.Slug, wantIdentity domain.Identity, wantCreatedAt time.Time) ([]string, error)
	AppendVersionWithQuotaCheck(ctx context.Context, slug domain.Slug, generation string, kind domain.ContentKind,
		uploadID string, manifest domain.Manifest, size int, userCap int64, now time.Time) (domain.AppendResult, error)
	DeleteVersion(domain.Slug, string, int) (domain.VersionRelease, error)
}

func chargedBytes(t *testing.T, r ownerIndexRepo, owner string) (int, error) {
	t.Helper()
	return r.SumActiveBytesByOwner(owner, fixedNow)
}

// A FAILED paste is not offered to its owner: it charges nothing and cannot be
// served, so listing it would show something they cannot act on.
func conformOwnerListExcludesFailed(t *testing.T, r ownerIndexRepo) {
	const owner = "key:oi-failed"
	p := pasteOf("oi423456", owner, 10)
	p.Status = domain.PasteStatusFailed
	insert(t, r, p)
	got, err := r.ListByOwner(owner)
	if err != nil {
		t.Fatalf("ListByOwner: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("failed paste %s still listed for its owner", p.Slug)
	}
}

// The repair, and the guard that makes it safe: an entry is droppable only when
// its paste is actually gone. Dropping one whose paste exists would remove a
// live paste from its owner's listing, which is worse than the residue.
func conformDropStaleEntryOnlyWhenAbsent(t *testing.T, r ownerIndexRepo) {
	const owner = "key:oi-stale"
	p := pasteOf("oi723456", owner, 10)
	insert(t, r, p)

	dropped, err := r.DropStaleOwnerEntry(p.Slug, owner)
	if err != nil {
		t.Fatalf("DropStaleOwnerEntry on a live paste: %v", err)
	}
	if dropped {
		t.Fatal("dropped the index entry of a paste that still exists")
	}
	if got, err := r.ListByOwner(owner); err != nil || len(got) != 1 {
		t.Fatalf("listing = %d pastes (err %v); want the live paste still there", len(got), err)
	}

	// An owner that never existed has nothing to repair, and asking is not an
	// error: the caller cannot tell "already repaired" from "never there".
	if dropped, err := r.DropStaleOwnerEntry(domain.Slug("oi823456"), owner); err != nil || dropped {
		t.Fatalf("DropStaleOwnerEntry on an absent paste = (%v, %v); want (false, nil)", dropped, err)
	}
}

// The listing must reflect mutable fields, not only membership. A backend can
// otherwise list every paste while serving stale names.
func conformOwnerListReflectsMutation(t *testing.T, r ownerIndexRepo) {
	const owner = "key:oi-fresh"
	p := pasteOf("oi923456", owner, 10)
	p.Name = "before"
	insert(t, r, p)

	if err := r.SetName(p.Slug, "after", domain.Identity(owner), p.CreatedAt); err != nil {
		t.Fatalf("SetName: %v", err)
	}

	got, err := r.ListByOwner(owner)
	if err != nil {
		t.Fatalf("ListByOwner: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("listing = %d pastes; want 1", len(got))
	}
	if got[0].Name != "after" {
		t.Fatalf("listing shows name %q after a rename to %q; the index is stale. "+
			"A denormalised summary must be written by the mutation, not only by the insert.",
			got[0].Name, "after")
	}
}

// Deleting stops the charge and removes the listing entry, and both must hold
// together: a paste absent from the listing while still charging is quota an
// owner cannot see or free, and one charging nothing while still listed offers
// them something that no longer exists.
//
// Also pins the ownership guard, because delete is destructive: a slug deleted
// and re-minted by someone else must not be removable by a request holding the
// old owner's details.
func conformDeleteReleasesAndDelists(t *testing.T, r ownerIndexRepo) {
	const owner = "key:oi-delete"
	doomed := pasteOf("oic23456", owner, 700)
	keep := pasteOf("oid23456", owner, 300)
	insert(t, r, doomed)
	insert(t, r, keep)

	// A foreign owner cannot delete it.
	if _, err := r.Delete(doomed.Slug, domain.Identity("key:someone-else"), doomed.CreatedAt); err == nil {
		t.Fatal("a foreign identity deleted a paste it does not own")
	}
	if n, err := chargedBytes(t, r, owner); err != nil || n != 1000 {
		t.Fatalf("charged = %d after a refused delete (err %v); want 1000 unchanged", n, err)
	}

	if _, err := r.Delete(doomed.Slug, domain.Identity(owner), doomed.CreatedAt); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	n, err := chargedBytes(t, r, owner)
	if err != nil {
		t.Fatalf("charged after delete: %v", err)
	}
	if n != 300 {
		t.Fatalf("charged = %d after deleting the 700; want 300, the survivor", n)
	}
	got, err := r.ListByOwner(owner)
	if err != nil {
		t.Fatalf("ListByOwner: %v", err)
	}
	for _, p := range got {
		if p.Slug == doomed.Slug {
			t.Fatalf("%s still listed after deletion; the listing and the charge must agree", p.Slug)
		}
	}
	if len(got) != 1 {
		t.Fatalf("listing = %d pastes; want 1, the survivor", len(got))
	}
}

// Every retained version is charged and a deleted one is refunded, so changing
// the version set must update the aggregate charge in both directions. The two
// are not mirror images: append can be refused and checks quota first, while a
// version delete cannot be refused and only has an ordering question.
func conformVersionChangesTheCharge(t *testing.T, r ownerIndexRepo) {
	const owner = "key:oi-version"
	p := pasteOf("oie23456", owner, 700)
	insert(t, r, p)

	if _, err := r.AppendVersionWithQuotaCheck(context.Background(), p.Slug, p.Generation,
		domain.KindHTML, "up-v2", domain.Manifest{}, 300, 0, fixedNow); err != nil {
		t.Fatalf("AppendVersionWithQuotaCheck: %v", err)
	}
	if n, err := chargedBytes(t, r, owner); err != nil || n != 1000 {
		t.Fatalf("charged = %d after appending 300 to a 700-byte paste (err %v); want 1000. "+
			"Every retained version counts, so a denormalised size must be updated by the "+
			"version write and not only by the insert.", n, err)
	}

	if _, err := r.DeleteVersion(p.Slug, p.Generation, 1); err != nil {
		t.Fatalf("DeleteVersion(1): %v", err)
	}
	if n, err := chargedBytes(t, r, owner); err != nil || n != 300 {
		t.Fatalf("charged = %d after deleting a 700-byte version from a 1000-byte total (err %v); "+
			"want 300. Deleted versions contribute zero bytes.", n, err)
	}
}

func runOwnerIndexConformance(t *testing.T, name string, newRepo func(t *testing.T) ownerIndexRepo) {
	t.Helper()
	t.Run(name+"/OwnerListExcludesFailed", func(t *testing.T) { conformOwnerListExcludesFailed(t, newRepo(t)) })
	t.Run(name+"/DropStaleEntryOnlyWhenAbsent", func(t *testing.T) {
		conformDropStaleEntryOnlyWhenAbsent(t, newRepo(t))
	})
	t.Run(name+"/OwnerListReflectsMutation", func(t *testing.T) {
		conformOwnerListReflectsMutation(t, newRepo(t))
	})
	t.Run(name+"/DeleteReleasesAndDelists", func(t *testing.T) { conformDeleteReleasesAndDelists(t, newRepo(t)) })
	t.Run(name+"/VersionChangesTheCharge", func(t *testing.T) { conformVersionChangesTheCharge(t, newRepo(t)) })
}

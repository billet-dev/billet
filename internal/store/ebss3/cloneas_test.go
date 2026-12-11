package ebss3

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	storecontract "github.com/billet-dev/billet/internal/store"
)

// A CROSS-KEY CLONE READS ONE KEY AND PUBLISHES UNDER ANOTHER (#1720): its volume is made
// from the source's snapshot, its active lease is held in the source's state, it renews
// there, and a snapshot of it is the target's candidate, consumes the lease and leaves the
// source's generation as it was; a discard releases the lease from the source's state.
func TestACrossKeyCloneReadsOneKeyAndPublishesUnderAnother(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, blocks, _ := testStore(&now)
	base, target := "acme/api/sticky/deps", "acme/api/sticky-ref/0a1b/deps"

	baseCandidate := publishOneGeneration(t, s, base)

	volume, err := s.CloneAs(t.Context(), base, "", target)
	if err != nil {
		t.Fatalf("CloneAs: %v", err)
	}

	if volume.Key != target || volume.Source != base || volume.Generation != baseCandidate.Generation ||
		blocks.createdFrom[volume.Handle] != baseCandidate.Handle {
		t.Fatalf("CloneAs = %+v, created from %q; want the target's volume of the base's snapshot", volume,
			blocks.createdFrom[volume.Handle])
	}

	if active := activeOf(t, s, base); len(active) != 1 || active[0] != volume.Lease.ID {
		t.Fatalf("the base's active leases = %v; want the clone's", active)
	}

	if active := activeOf(t, s, target); len(active) != 0 {
		t.Fatalf("the target holds active leases %v; want none", active)
	}

	now = now.Add(time.Minute)

	if err := s.RenewActive(t.Context(), volume, now.Add(time.Hour)); err != nil {
		t.Fatalf("RenewActive: %v", err)
	}

	volume.Filesystem = storecontract.Filesystem{Type: "ext4", UUID: "fs-2", Clean: true}

	lease, fence, err := s.AcquireWriter(t.Context(), target, "pr-job", time.Minute)
	if err != nil {
		t.Fatalf("AcquireWriter of the target: %v", err)
	}

	candidate, err := s.Snapshot(t.Context(), volume)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	if active := activeOf(t, s, base); len(active) != 0 {
		t.Fatalf("the snapshot left the base's active leases %v", active)
	}

	if err := s.PublishCAS(t.Context(), target, "", candidate, lease, fence); err != nil {
		t.Fatalf("PublishCAS of the target, expecting nothing: %v", err)
	}

	if current, err := s.Current(t.Context(), target); err != nil || current != candidate.Generation {
		t.Fatalf("target's Current = %q, %v; want %q", current, err, candidate.Generation)
	}

	if current, err := s.Current(t.Context(), base); err != nil || current != baseCandidate.Generation {
		t.Fatalf("base's Current = %q, %v; want it untouched", current, err)
	}

	// A DISCARD RELEASES ITS LEASE WHERE IT IS HELD.
	discarded, err := s.CloneAs(t.Context(), base, "", target)
	if err != nil {
		t.Fatalf("a second CloneAs: %v", err)
	}

	if err := s.Discard(t.Context(), discarded); err != nil {
		t.Fatalf("Discard: %v", err)
	}

	if !slices.Contains(blocks.deletedVolume, discarded.Handle) {
		t.Fatal("the discarded clone's volume was not deleted")
	}

	if active := activeOf(t, s, base); len(active) != 0 {
		t.Fatalf("the discard left the base's active leases %v", active)
	}
}

// A CROSS-KEY CLONE IS REFUSED INTO ITSELF AND MISSES WITHOUT A SOURCE.
func TestACrossKeyCloneNeedsTwoKeysAndASource(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, _ := testStore(&now)
	publishOneGeneration(t, s, "acme/api/sticky/deps")

	if _, err := s.CloneAs(t.Context(), "acme/api/sticky/deps", "", "acme/api/sticky/deps"); err == nil ||
		errors.Is(err, storecontract.ErrMiss) || !strings.Contains(err.Error(), "into itself") {
		t.Fatalf("a cross-key clone of a published key into itself: %v; want it refused as such", err)
	}

	if _, err := s.CloneAs(t.Context(), "acme/api/sticky/deps", "", ""); err == nil ||
		errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("a cross-key clone into a key the store refuses: %v; want it refused", err)
	}

	if _, err := s.CloneAs(t.Context(), "acme/api/sticky/none", "", "acme/api/sticky-ref/0a1b/none"); !errors.Is(
		err, storecontract.ErrMiss) {
		t.Fatalf("a cross-key clone of a key with no generation: %v; want a miss", err)
	}
}

// publishOneGeneration publishes one generation of key and answers its candidate.
func publishOneGeneration(t *testing.T, s *Store, key string) storecontract.Candidate {
	t.Helper()

	volume, err := s.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create %s: %v", key, err)
	}

	volume.Filesystem = storecontract.Filesystem{Type: "ext4", UUID: "fs-1", Clean: true}

	lease, fence, err := s.AcquireWriter(t.Context(), key, "default-branch", time.Minute)
	if err != nil {
		t.Fatalf("AcquireWriter %s: %v", key, err)
	}

	candidate, err := s.Snapshot(t.Context(), volume)
	if err != nil {
		t.Fatalf("Snapshot %s: %v", key, err)
	}

	if err := s.PublishCAS(t.Context(), key, "", candidate, lease, fence); err != nil {
		t.Fatalf("PublishCAS %s: %v", key, err)
	}

	return candidate
}

// activeOf is the active lease ids key's state holds.
func activeOf(t *testing.T, s *Store, key string) []string {
	t.Helper()

	state, _, err := s.load(t.Context(), key)
	if err != nil {
		t.Fatalf("load %s: %v", key, err)
	}

	var ids []string
	for id := range state.Active {
		ids = append(ids, id)
	}

	return ids
}

package ceph

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	storecontract "github.com/junioryono/billet/internal/store"
)

// A CROSS-KEY CLONE READS ONE KEY AND PUBLISHES UNDER ANOTHER (#1720): its volume is the
// target's, the source's generation it cloned is protected by an active lease held under
// the source, it renews and publishes as the target's, and the source's generation is left
// as it was.
func TestACrossKeyCloneReadsOneKeyAndPublishesUnderAnother(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	base, target := "acme/api/sticky/deps", "acme/api/sticky-ref/0a1b/deps"

	baseGeneration := publishOne(t, c, base)

	volume, err := c.CloneAs(t.Context(), base, "", target)
	if err != nil {
		t.Fatalf("CloneAs: %v", err)
	}

	if volume.Key != target || volume.Source != base || volume.Generation != baseGeneration ||
		volume.LeaseKey() != base {
		t.Fatalf("CloneAs = %+v; want the target's volume of the base's generation %s, leased under the base",
			volume, baseGeneration)
	}

	var active cacheActive
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][activeKey(volume.Lease.ID)]), &active); err != nil {
		t.Fatalf("decode the active record: %v", err)
	}

	if active.Key != base || active.Generation != baseGeneration {
		t.Fatalf("active record = %+v; want the base's generation, under the base", active)
	}

	if _, err := c.Current(t.Context(), target); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("the target has a generation before anything published to it: %v", err)
	}

	if err := c.RenewActive(t.Context(), volume, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("RenewActive: %v", err)
	}

	lease, fence, err := c.AcquireWriter(t.Context(), target, "pr-job", time.Hour)
	if err != nil {
		t.Fatalf("AcquireWriter of the target: %v", err)
	}

	candidate, err := c.Snapshot(t.Context(), volume)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	if candidate.Key != target {
		t.Fatalf("the candidate is %q's; want the target's", candidate.Key)
	}

	if err := c.PublishCAS(t.Context(), target, "", candidate, lease, fence); err != nil {
		t.Fatalf("PublishCAS of the target, expecting nothing: %v", err)
	}

	if current, err := c.Current(t.Context(), target); err != nil || current != candidate.Generation {
		t.Fatalf("target's Current = %q, %v; want %q", current, err, candidate.Generation)
	}

	if current, err := c.Current(t.Context(), base); err != nil || current != baseGeneration {
		t.Fatalf("base's Current = %q, %v; want it untouched, %q", current, err, baseGeneration)
	}
}

// A CROSS-KEY CLONE'S SOURCE GENERATION OUTLIVES ITS RETENTION while the clone is live, as a
// clone of its own key's does: its active lease is the source's.
func TestEvictionPreservesTheSourceOfALiveCrossKeyClone(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	base, target := "acme/api/sticky/deps", "acme/api/sticky-ref/0a1b/deps"

	baseGeneration := publishOne(t, c, base)

	if _, err := c.CloneAs(t.Context(), base, "", target); err != nil {
		t.Fatalf("CloneAs: %v", err)
	}

	var pointer cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(base)]), &pointer); err != nil {
		t.Fatalf("decode pointer: %v", err)
	}

	pointer.UsedAt = time.Now().Add(-30 * 24 * time.Hour)

	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][pointerKey(base)] = string(encoded)

	// THE IMAGE'S OWN USE TOO, which eviction reads first: only the clone's active record,
	// held under the base, is left to keep it.
	f.metadata[pointer.Handle][cacheMetaPrefix+"used_at"] = pointer.UsedAt.Format(time.RFC3339Nano)

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if current, err := c.Current(t.Context(), base); err != nil || current != baseGeneration {
		t.Fatalf("base's Current after eviction = %q, %v; want %q kept for its live clone", current, err,
			baseGeneration)
	}
}

// A CROSS-KEY CLONE IS REFUSED INTO ITSELF AND MISSES WITHOUT A SOURCE.
func TestACrossKeyCloneNeedsTwoKeysAndASource(t *testing.T) {
	t.Parallel()

	c := cacheClient(t, newCacheFake())
	publishOne(t, c, "acme/api/sticky/deps")

	if _, err := c.CloneAs(t.Context(), "acme/api/sticky/deps", "", "acme/api/sticky/deps"); err == nil ||
		errors.Is(err, storecontract.ErrMiss) || !strings.Contains(err.Error(), "into itself") {
		t.Fatalf("a cross-key clone of a published key into itself: %v; want it refused as such", err)
	}

	if _, err := c.CloneAs(t.Context(), "acme/api/sticky/deps", "", ""); err == nil ||
		errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("a cross-key clone into a key the store refuses: %v; want it refused", err)
	}

	if _, err := c.CloneAs(t.Context(), "acme/api/sticky/none", "", "acme/api/sticky-ref/0a1b/none"); !errors.Is(
		err, storecontract.ErrMiss) {
		t.Fatalf("a cross-key clone of a key with no generation: %v; want a miss", err)
	}
}

// A KEY'S BYTES ARE WHAT RBD COUNTS FOR THE IMAGE ITS POINTER NAMES (#1720): one key's
// current image, summed over its rows; a key asked for with no pointer is left out, and
// another key's image is not counted.
func TestAKeysBytesAreItsPointersImage(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	ref, other := "acme/api/sticky-ref/0a1b/deps", "acme/api/sticky/deps"

	publishOne(t, c, ref)
	publishOne(t, c, other)

	var pointer cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(ref)]), &pointer); err != nil {
		t.Fatalf("decode pointer: %v", err)
	}

	var otherPointer cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(other)]), &otherPointer); err != nil {
		t.Fatalf("decode the other pointer: %v", err)
	}

	f.usage = map[string]int64{
		strings.TrimPrefix(pointer.Handle, c.cfg.CachePool+"/"):      3 << 30,
		strings.TrimPrefix(otherPointer.Handle, c.cfg.CachePool+"/"): 9 << 30,
	}
	// A RECORD THAT DOES NOT READ is counted, never taken for none.
	f.metadata[c.cacheIndex()][cacheMetaPrefix+"pointer.unreadable"] = "{not json"

	bytes, unreadable, err := c.KeyBytes(t.Context(), []string{ref, "acme/api/sticky-ref/none/deps"})
	if err != nil || unreadable != 1 {
		t.Fatalf("KeyBytes: %v, %d unreadable; want one", err, unreadable)
	}

	if len(bytes) != 1 || bytes[ref] != 3<<30 {
		t.Fatalf("KeyBytes = %v; want only the ref's 3 GiB", bytes)
	}
}

// publishOne publishes one generation of key and answers it.
func publishOne(t *testing.T, c *Client, key string) string {
	t.Helper()

	volume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create %s: %v", key, err)
	}

	lease, fence, err := c.AcquireWriter(t.Context(), key, "default-branch", time.Hour)
	if err != nil {
		t.Fatalf("AcquireWriter %s: %v", key, err)
	}

	candidate, err := c.Snapshot(t.Context(), volume)
	if err != nil {
		t.Fatalf("Snapshot %s: %v", key, err)
	}

	if err := c.PublishCAS(t.Context(), key, "", candidate, lease, fence); err != nil {
		t.Fatalf("PublishCAS %s: %v", key, err)
	}

	return candidate.Generation
}

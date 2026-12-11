package ceph

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	storecontract "github.com/billet-dev/billet/internal/store"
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

// A KEY'S BYTES ARE EVERY GENERATION IT HOLDS AND THE WRITER EACH WAS PUBLISHED FROM (#1720):
// a generation is a clone of its writer's snapshot and the writer goes to the trash, where
// rbd du cannot see it, so the writer's own bytes are counted as it is snapshotted and
// recorded with its generation. A superseded generation still in the pool counts; one
// recorded without its writer's count makes its key short, never zero; a compacted one
// holds its bytes itself; a record that does not read is counted.
func TestAKeysBytesAreItsGenerationsAndTheirWriters(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	ref, other, unrecorded := "acme/api/sticky-ref/0a1b/deps", "acme/api/sticky/deps", "acme/api/sticky-ref/0c1d/deps"

	first := publishWriting(t, c, f, ref, "", 2<<30)
	second := publishWriting(t, c, f, ref, first.Generation, 1<<30)
	publishWriting(t, c, f, other, "", 5<<30)
	// NO COUNT FROM RBD: published all the same, its record without one.
	old := publishWriting(t, c, f, unrecorded, "", -1)

	var record cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][generationKey(ref, second.Generation)]),
		&record); err != nil || record.OwnBytes == nil || *record.OwnBytes != 1<<30 {
		t.Fatalf("the generation's record = %+v, %v; want its writer's 1 GiB", record, err)
	}

	image := func(handle string) string { return strings.TrimPrefix(handle, c.cfg.CachePool+"/") }
	f.usage = map[string]int64{image(first.Handle): 100 << 20, image(second.Handle): 50 << 20,
		image(old.Handle): 10 << 20}
	f.metadata[c.cacheIndex()][cacheMetaPrefix+"generation.unreadable"] = "{not json"

	// A GENERATION EVICTION REMOVED, its record not yet: its image is gone, so it holds
	// nothing, whatever its writer held.
	gone, five := c.cfg.CachePool+"/cache-g-gone", int64(5<<30)
	evicted, err := json.Marshal(cachePointer{Key: ref, Generation: "gone", Handle: gone, OwnBytes: &five})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][generationKey(ref, "gone")] = string(evicted)

	count, err := c.KeyBytes(t.Context(), []string{ref, unrecorded, "acme/api/sticky-ref/none/deps"})
	if err != nil || count.Unreadable != 1 {
		t.Fatalf("KeyBytes: %+v, %v; want one record unreadable", count, err)
	}

	if want := int64(2<<30 + 100<<20 + 1<<30 + 50<<20); count.Bytes[ref] != want || count.Short[ref] {
		t.Fatalf("the ref's bytes = %d, short %v; want %d, whole", count.Bytes[ref], count.Short[ref], want)
	}

	if !count.Short[unrecorded] || count.Bytes[unrecorded] != 10<<20 {
		t.Fatalf("a key whose generation has no writer's count = %+v; want its image's 10 MiB, short", count)
	}

	if _, ok := count.Bytes[other]; ok || len(count.Short) != 1 {
		t.Fatalf("KeyBytes = %+v; want only the keys asked about, one short", count)
	}

	// AN IMAGE RBD DU PASSED OVER, as it does one it cannot open, is short, never nothing.
	delete(f.usage, image(second.Handle))

	passed, err := c.KeyBytes(t.Context(), []string{ref})
	if err != nil || !passed.Short[ref] || passed.Bytes[ref] != 2<<30+100<<20+1<<30 {
		t.Fatalf("with an image du passed over, KeyBytes = %+v, %v; want short, its writers' bytes counted",
			passed, err)
	}

	// A COMPACTED GENERATION holds what it has itself, and keeps no writer.
	compacted := candidateVolume(t, c, f, true)
	f.writes[compacted.Handle] = 7 << 30

	lease, fence, err := c.AcquireWriter(t.Context(), compacted.Key, "compacting", time.Hour)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}

	candidate, err := c.Snapshot(t.Context(), compacted)
	if err != nil || candidate.OwnBytes == nil || *candidate.OwnBytes != 0 {
		t.Fatalf("a compacted candidate = %+v, %v; want no writer's bytes of its own", candidate, err)
	}

	if err := c.PublishCAS(t.Context(), compacted.Key, compacted.Generation, candidate, lease, fence); err != nil {
		t.Fatalf("PublishCAS: %v", err)
	}
}

// publishWriting publishes one generation of key, cloned from expected's or made new where
// expected is empty, whose writer rbd says holds written bytes itself, or could not say
// where written is negative; it answers the candidate.
func publishWriting(
	t *testing.T, c *Client, f *cacheFake, key, expected string, written int64,
) storecontract.Candidate {
	t.Helper()

	var (
		volume storecontract.Volume
		err    error
	)

	if expected == "" {
		volume, err = c.Create(t.Context(), key, 1<<30)
	} else {
		volume, err = c.Clone(t.Context(), key, "")
	}

	if err != nil {
		t.Fatalf("a volume of %s: %v", key, err)
	}

	if f.writes == nil {
		f.writes = map[string]int64{}
	}

	if written >= 0 {
		f.writes[volume.Handle] = written
	}

	lease, fence, err := c.AcquireWriter(t.Context(), key, "default-branch", time.Hour)
	if err != nil {
		t.Fatalf("AcquireWriter %s: %v", key, err)
	}

	candidate, err := c.Snapshot(t.Context(), volume)
	if err != nil {
		t.Fatalf("Snapshot %s: %v", key, err)
	}

	if err := c.PublishCAS(t.Context(), key, expected, candidate, lease, fence); err != nil {
		t.Fatalf("PublishCAS %s: %v", key, err)
	}

	return candidate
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

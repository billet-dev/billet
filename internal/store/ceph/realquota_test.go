//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/realsandbox"
)

// A REPOSITORY'S QUOTA ON A REAL CLUSTER (#1720), through the client billet runs, on its own
// keys alone, since a pass of eviction reads the whole pool and the test pool is shared: a
// quota recorded and read back, the pool's rbd du timed, two of the scope's ref keys
// published, one marked past its quota by SetQuotaMarks and the other left, and the marked
// one's generation removed by the proofs the full pass takes of every generation, the other
// kept. Everything it made is removed by its keys' digests and read back absent.
//
// Opt-in, as root, because it writes to a pool and maps devices: BILLET_REAL_CEPH_QUOTA=1,
// with BILLET_CEPH_RBD naming the rbd command and the cluster and pools realsandbox.StoreCeph
// reads, never production's.
func TestARealQuotaTakesOnlyTheKeyItMarked(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_QUOTA") != "1" {
		t.Skip("BILLET_REAL_CEPH_QUOTA is unset; this test writes to a real Ceph pool and maps devices")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}

	tag := hex.EncodeToString(nonce)
	scope := "billet-test-quota/" + tag + "/"
	taken, kept := scope+"sticky-ref/a/deps", scope+"sticky-ref/b/deps"

	var handles []string

	rbd := func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, bin, append(realsandbox.CephArgs(c.cfg), args...)...).CombinedOutput()
	}

	// THE CACHE INDEX, if this test makes it, is removed once nothing is recorded in it, and one
	// it found is left as it was but for the test's own records.
	_, indexErr := rbd(t.Context(), "info", c.cacheIndex())
	madeIndex := indexErr != nil

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		if err := c.metaRemove(ctx, c.cacheIndex(), refQuotaKey(scope)); err != nil {
			t.Errorf("remove the quota record: %v", err)
		}

		var left refQuota
		if found, err := c.readJSON(ctx, refQuotaKey(scope), &left); err != nil || found {
			t.Errorf("the quota record read back: found %v, %v; want it gone", found, err)
		}

		realRemoveKeys(ctx, t, bin, cfg.CachePool, c, handles, taken, kept)

		if !madeIndex {
			return
		}

		out, err := rbd(ctx, "--format", "json", "image-meta", "list", c.cacheIndex())
		if err != nil {
			t.Errorf("cleanup: list the cache index this test made: %v: %s", err, out)

			return
		}

		// NO RECORD AT ALL IS NO OUTPUT AT ALL, not a JSON object (rbd 20.2.0, 2026-12-08).
		var records map[string]string
		if strings.TrimSpace(string(out)) != "" {
			err = json.Unmarshal(out, &records)
		}

		if err != nil || len(records) > 0 {
			t.Logf("cleanup: the cache index this test made holds %d records of others, or could not be read (%v); left", len(records), err)

			return
		}

		if out, err := rbd(ctx, "rm", c.cacheIndex()); err != nil {
			t.Errorf("cleanup: remove the cache index this test made: %v: %s", err, out)
		}
	})

	generations := map[string]string{}

	for _, key := range []string{taken, kept} {
		volume, err := c.Create(t.Context(), key, 64<<20)
		if err != nil {
			t.Fatalf("Create %s: %v", key, err)
		}

		handles = append(handles, volume.Handle)

		if out, err := exec.CommandContext(t.Context(), "mkfs.ext4", "-q", "-F", volume.Device).CombinedOutput(); err != nil {
			t.Fatalf("mkfs.ext4 %s: %v: %s", volume.Device, err, out)
		}

		generations[key] = realPublish(t, c, volume, "")
	}

	// THE QUOTA, recorded once a publication is, as a node records it.
	if err := c.RecordRefQuota(t.Context(), scope, 1<<30); err != nil {
		t.Fatalf("RecordRefQuota: %v", err)
	}

	quotas, _, err := c.RefQuotas(t.Context())
	if err != nil || quotas[scope] != 1<<30 {
		t.Fatalf("RefQuotas = %v, %v; want the scope's 1GiB", quotas, err)
	}

	// THE POOL'S DU, timed, as every eviction pass on a site with a quota runs it.
	started := time.Now()
	count, err := c.KeyBytes(t.Context(), []string{taken, kept})
	took := time.Since(started)

	if err != nil || count.Bytes[taken] <= 0 || count.Bytes[kept] <= 0 {
		t.Fatalf("KeyBytes = %+v, %v; want both keys counted", count, err)
	}

	t.Logf("MEASURED: rbd du of the pool took %s; the keys hold %d and %d bytes", took.Round(time.Millisecond),
		count.Bytes[taken], count.Bytes[kept])

	// UNUSED FOR TWO HOURS, by every record and by the image itself, as a key past its
	// grace is.
	idle := time.Now().UTC().Add(-2 * time.Hour)
	handle := realBackdate(t, c, taken, generations[taken], idle)

	marked, err := c.SetQuotaMarks(t.Context(), []string{scope}, []QuotaMark{{Key: taken, LastUsed: idle}})
	if err != nil || !slices.Equal(marked, []string{taken}) {
		t.Fatalf("SetQuotaMarks = %v, %v; want the taken key alone", marked, err)
	}

	for _, record := range []string{pointerKey(taken), generationKey(taken, generations[taken])} {
		var read cachePointer
		if found, err := c.readJSON(t.Context(), record, &read); err != nil || !found || !read.Expired {
			t.Fatalf("record %s read back = %+v, found %v, %v; want it marked", record, read, found, err)
		}
	}

	var keptPointer cachePointer
	if found, err := c.readJSON(t.Context(), pointerKey(kept), &keptPointer); err != nil || !found || keptPointer.Expired {
		t.Fatalf("the kept key's pointer = %+v, found %v, %v; want it unmarked", keptPointer, found, err)
	}

	name := strings.TrimPrefix(handle, cfg.CachePool+"/")

	var gone bool

	if err := c.withCacheLock(t.Context(), time.Now(), func(now time.Time) error {
		gone, err = c.evictGeneration(t.Context(), name, handle, supersededGrace, now,
			[]string{generationKey(taken, generations[taken])})

		return err
	}); err != nil {
		t.Fatalf("evict the marked generation: %v", err)
	}

	if !gone {
		t.Fatal("the marked generation, unused past the grace, was not removed")
	}

	if _, err := c.rbdCmd(t.Context(), true, "info", handle); err == nil || !isNoSuchFile(err) {
		t.Fatalf("rbd info of the removed generation: %v; want it gone", err)
	}

	var keptRecord cachePointer
	if found, err := c.readJSON(t.Context(), pointerKey(kept), &keptRecord); err != nil || !found {
		t.Fatalf("the kept key's pointer: found %v, %v", found, err)
	}

	if _, err := c.rbdCmd(t.Context(), true, "info", keptRecord.Handle); err != nil {
		t.Fatalf("the kept key's generation: %v; want it there", err)
	}
}

// realBackdate makes key's pointer, its generation's record and its generation's image say it
// was last used at used, and answers the generation's handle.
func realBackdate(t *testing.T, c *Client, key, generation string, used time.Time) string {
	t.Helper()

	var pointer cachePointer
	if found, err := c.readJSON(t.Context(), pointerKey(key), &pointer); err != nil || !found {
		t.Fatalf("read %s's pointer: found %v, %v", key, found, err)
	}

	pointer.UsedAt = used

	for _, record := range []string{pointerKey(key), generationKey(key, generation)} {
		encoded, err := json.Marshal(pointer)
		if err != nil {
			t.Fatal(err)
		}

		if err := c.metaSet(t.Context(), c.cacheIndex(), record, string(encoded)); err != nil {
			t.Fatalf("backdate %s: %v", record, err)
		}
	}

	if err := c.metaSet(t.Context(), pointer.Handle, cacheMetaPrefix+"used_at", used.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("backdate %s's image: %v", key, err)
	}

	return pointer.Handle
}

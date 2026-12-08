package ceph

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

// quotaGeneration records one key's current generation in the fake, last used at used,
// and answers its handle.
func quotaGeneration(t *testing.T, f *cacheFake, c *Client, key string, used time.Time, nonce int) string {
	t.Helper()

	handle := fmt.Sprintf("billet-cache/cache-g-%d-%024d", used.Add(-time.Hour).Unix(), nonce)
	f.images[handle] = true
	f.snapshots[handle+"@g"+fmt.Sprint(nonce)] = true

	pointer := cachePointer{Key: key, Generation: "g" + fmt.Sprint(nonce), Handle: handle, UsedAt: used,
		RetentionHours: 7 * 24}

	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatal(err)
	}

	if f.metadata[c.cacheIndex()] == nil {
		f.metadata[c.cacheIndex()] = map[string]string{}
	}

	f.metadata[c.cacheIndex()][pointerKey(key)] = string(encoded)
	f.metadata[c.cacheIndex()][generationKey(key, pointer.Generation)] = string(encoded)
	f.metadata[handle] = map[string]string{
		cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano),
		cacheMetaPrefix + "key":     cacheDigest(key),
	}

	return handle
}

// A KEY TAKEN PAST ITS REPOSITORY'S QUOTA GOES WITH THE FULL PASS ONCE UNUSED FOR THE GRACE
// (#1720), far inside its retention, by the pass's own proofs: one a job's active record
// holds stays, one used within the grace stays, and a key not taken stays.
func TestAKeyTakenPastItsQuotaGoesOnceUnusedForTheGrace(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now().UTC()
	idle, recent := now.Add(-2*time.Hour), now.Add(-10*time.Minute)

	taken := quotaGeneration(t, f, c, "acme/api/sticky-ref/aa/npm", idle, 1)
	held := quotaGeneration(t, f, c, "acme/api/sticky-ref/bb/npm", idle, 2)
	fresh := quotaGeneration(t, f, c, "acme/api/sticky-ref/cc/npm", recent, 3)
	untouched := quotaGeneration(t, f, c, "acme/api/sticky-ref/dd/npm", idle, 4)

	active, err := json.Marshal(cacheActive{Key: "acme/api/sticky-ref/bb/npm", Handle: held, Generation: "g2",
		Expires: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][activeKey("a-held")] = string(active)

	marked, err := c.ExpireKeys(t.Context(), []string{"acme/api/sticky-ref/aa/npm", "acme/api/sticky-ref/bb/npm",
		"acme/api/sticky-ref/cc/npm", "acme/api/sticky-ref/none/npm"})
	if err != nil {
		t.Fatalf("ExpireKeys: %v", err)
	}

	if want := []string{"acme/api/sticky-ref/aa/npm", "acme/api/sticky-ref/bb/npm",
		"acme/api/sticky-ref/cc/npm"}; !slices.Equal(marked, want) {
		t.Fatalf("marked %v; want %v, the key with no pointer passed over", marked, want)
	}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if f.images[taken] {
		t.Fatal("a key taken past its quota and unused past the grace was kept")
	}

	if _, present := f.metadata[c.cacheIndex()][pointerKey("acme/api/sticky-ref/aa/npm")]; present {
		t.Fatal("the pointer of a key taken past its quota was kept")
	}

	for name, handle := range map[string]string{"held by a job": held, "used within the grace": fresh,
		"not taken": untouched} {
		if !f.images[handle] {
			t.Errorf("a key %s was removed", name)
		}
	}
}

// A USE CLEARS A QUOTA'S MARK (#1720): a key taken and then cloned is no longer the one used
// least recently, and stays until a sweep takes it again.
func TestAUseClearsAQuotasMark(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"
	handle := quotaGeneration(t, f, c, key, time.Now().UTC().Add(-2*time.Hour), 1)

	if _, err := c.ExpireKeys(t.Context(), []string{key}); err != nil {
		t.Fatalf("ExpireKeys: %v", err)
	}

	volume, err := c.Clone(t.Context(), key, "")
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}

	if err := c.Discard(t.Context(), volume); err != nil {
		t.Fatalf("Discard: %v", err)
	}

	var pointer cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(key)]), &pointer); err != nil {
		t.Fatal(err)
	}

	if pointer.Expired {
		t.Fatal("a key used after it was taken is still marked")
	}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if !f.images[handle] {
		t.Fatal("a key used after it was taken was removed")
	}
}

// A REPOSITORY'S QUOTA IS RECORDED IN THE INDEX, READ BACK, AND NOT WRITTEN AGAIN UNCHANGED
// (#1720); a record that does not read is counted, never taken for none.
func TestARefQuotaIsRecordedInTheIndex(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	scope := "dep/site.scoped/untrusted/acme/api/"

	if err := c.RecordRefQuota(t.Context(), scope, 50<<30); err != nil {
		t.Fatalf("RecordRefQuota: %v", err)
	}

	writes := f.countCalls("image-meta", "set")
	if err := c.RecordRefQuota(t.Context(), scope, 50<<30); err != nil {
		t.Fatalf("RecordRefQuota again: %v", err)
	}

	if again := f.countCalls("image-meta", "set"); again != writes {
		t.Fatalf("an unchanged quota was written again (%d writes, then %d)", writes, again)
	}

	if err := c.RecordRefQuota(t.Context(), scope, 20<<30); err != nil {
		t.Fatalf("RecordRefQuota lowered: %v", err)
	}

	f.metadata[c.cacheIndex()][cacheMetaPrefix+"refquota.unreadable"] = "{not json"

	// A RECORD FILED UNDER ANOTHER SCOPE'S NAME is not that scope's quota.
	misfiled, err := json.Marshal(refQuota{Scope: "dep/site.scoped/untrusted/acme/web/", Bytes: 1})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][refQuotaKey("dep/site.scoped/untrusted/acme/cli/")] = string(misfiled)

	quotas, unreadable, err := c.RefQuotas(t.Context())
	if err != nil || unreadable != 2 || len(quotas) != 1 || quotas[scope] != 20<<30 {
		t.Fatalf("RefQuotas = %v, %d unreadable, %v; want the lowered quota and two unreadable", quotas,
			unreadable, err)
	}

	if err := c.RecordRefQuota(t.Context(), "", 1); err == nil {
		t.Fatal("a quota with no scope was recorded")
	}
}

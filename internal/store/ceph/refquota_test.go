package ceph

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
// holds stays, one used within the grace is not even marked, and a key not taken stays.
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

	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{
		{Key: "acme/api/sticky-ref/aa/npm", LastUsed: idle}, {Key: "acme/api/sticky-ref/bb/npm", LastUsed: idle},
		{Key: "acme/api/sticky-ref/cc/npm", LastUsed: recent}, {Key: "acme/api/sticky-ref/none/npm", LastUsed: idle},
	})
	if err != nil {
		t.Fatalf("SetQuotaMarks: %v", err)
	}

	if want := []string{"acme/api/sticky-ref/aa/npm", "acme/api/sticky-ref/bb/npm"}; !slices.Equal(marked, want) {
		t.Fatalf("marked %v; want %v, the key used within the grace and the one with no pointer passed over",
			marked, want)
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

	for name, kept := range map[string]struct{ key, handle string }{
		"held by a job":         {"acme/api/sticky-ref/bb/npm", held},
		"used within the grace": {"acme/api/sticky-ref/cc/npm", fresh},
		"not taken":             {"acme/api/sticky-ref/dd/npm", untouched},
	} {
		if !f.images[kept.handle] {
			t.Errorf("a key %s was removed", name)
		}

		if _, present := f.metadata[c.cacheIndex()][pointerKey(kept.key)]; !present {
			t.Errorf("the pointer of a key %s was removed", name)
		}
	}
}

// A PASS'S MARKS ARE EXACTLY ITS PLAN'S (#1720): a key's pointer and its current generation's
// record are marked, a key used since the plan read it is not, a mark of a key the plan no
// longer takes is withdrawn, and nothing outside the plan's scopes is touched.
func TestAPassesMarksAreExactlyItsPlans(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	idle := time.Now().UTC().Add(-2 * time.Hour)

	taken, since, withdrawn := "acme/api/sticky-ref/aa/npm", "acme/api/sticky-ref/bb/npm", "acme/api/sticky-ref/cc/npm"
	outside := "acme/web/sticky-ref/dd/npm"

	for i, key := range []string{taken, since, withdrawn, outside} {
		quotaGeneration(t, f, c, key, idle, i+1)
	}

	// MARKED BEFORE, the withdrawn key by an earlier pass and the other repository's by its own.
	for _, key := range []string{withdrawn, outside} {
		var pointer cachePointer
		if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(key)]), &pointer); err != nil {
			t.Fatal(err)
		}

		pointer.Expired = true

		encoded, err := json.Marshal(pointer)
		if err != nil {
			t.Fatal(err)
		}

		f.metadata[c.cacheIndex()][pointerKey(key)] = string(encoded)
	}

	// THE PLAN READ the used-since key an hour before its last use.
	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{
		{Key: taken, LastUsed: idle}, {Key: since, LastUsed: idle.Add(-time.Hour)},
	})
	if err != nil {
		t.Fatalf("SetQuotaMarks: %v", err)
	}

	if !slices.Equal(marked, []string{taken}) {
		t.Fatalf("marked %v; want the taken key alone", marked)
	}

	expired := func(name string) bool {
		var record cachePointer
		if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][name]), &record); err != nil {
			t.Fatal(err)
		}

		return record.Expired
	}

	for name, want := range map[string]bool{
		"the taken key's pointer":                  true,
		"the taken key's current generation":       true,
		"the key used since the plan":              false,
		"the key the plan no longer takes":         false,
		"another repository's, outside the scopes": true,
	} {
		record := map[string]string{
			"the taken key's pointer":                  pointerKey(taken),
			"the taken key's current generation":       generationKey(taken, "g1"),
			"the key used since the plan":              pointerKey(since),
			"the key the plan no longer takes":         pointerKey(withdrawn),
			"another repository's, outside the scopes": pointerKey(outside),
		}[name]

		if got := expired(record); got != want {
			t.Errorf("%s is marked %v; want %v", name, got, want)
		}
	}
}

// THE SUPERSEDED SWEEP TAKES A KEY A QUOTA MARKED (#1720), so its bytes go within minutes rather
// than when the full pass's cursor comes round to it.
func TestTheSupersededSweepTakesAMarkedKey(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"
	idle := time.Now().UTC().Add(-2 * time.Hour)
	handle := quotaGeneration(t, f, c, key, idle, 1)

	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}}); err != nil {
		t.Fatalf("SetQuotaMarks: %v", err)
	}

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if f.images[handle] {
		t.Fatal("the superseded sweep kept a key a quota marked")
	}
}

// A USE CLEARS A QUOTA'S MARK (#1720), a clone of the key's current generation as a clone of
// it by name, which is how a Go merge clones its key's newest: the key is no longer the one
// used least recently, and keeps its retention until a sweep takes it again.
func TestAUseClearsAQuotasMark(t *testing.T) {
	t.Parallel()

	for name, generation := range map[string]string{"current": "", "by name": "g1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			c := cacheClient(t, f)
			key := "acme/api/sticky-ref/aa/npm"
			handle := quotaGeneration(t, f, c, key, time.Now().UTC().Add(-2*time.Hour), 1)

			if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"},
				[]QuotaMark{{Key: key, LastUsed: time.Now().UTC().Add(-2 * time.Hour)}}); err != nil {
				t.Fatalf("SetQuotaMarks: %v", err)
			}

			volume, err := c.Clone(t.Context(), key, generation)
			if err != nil {
				t.Fatalf("Clone: %v", err)
			}

			if err := c.Discard(t.Context(), volume); err != nil {
				t.Fatalf("Discard: %v", err)
			}

			for _, record := range []string{pointerKey(key), generationKey(key, "g1")} {
				var read cachePointer
				if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][record]), &read); err != nil {
					t.Fatal(err)
				}

				if read.Expired {
					t.Fatalf("record %s is still marked after the key was used", record)
				}

				// THE USE PASSED, so only the cleared mark keeps it now, as the retention does.
				read.UsedAt = time.Now().UTC().Add(-2 * time.Hour)

				encoded, err := json.Marshal(read)
				if err != nil {
					t.Fatal(err)
				}

				f.metadata[c.cacheIndex()][record] = string(encoded)
			}

			f.metadata[handle][cacheMetaPrefix+"used_at"] = time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)

			if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
				t.Fatalf("Evict: %v", err)
			}

			if !f.images[handle] {
				t.Fatal("a key used after it was taken was removed")
			}
		})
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

	for name, args := range map[string]struct {
		scope string
		bytes int64
	}{"no scope": {"", 1}, "no size": {scope, 0}} {
		if err := c.RecordRefQuota(t.Context(), args.scope, args.bytes); err == nil ||
			!strings.Contains(err.Error(), "needs a scope and a size above zero") {
			t.Errorf("a quota with %s: %v; want it refused as such", name, err)
		}
	}
}

// A QUOTA RECORD OF NO SIZE IS UNREADABLE, never a quota of nothing (#1720), which would take
// every idle ref key of its repository.
func TestAQuotaRecordOfNoSizeIsUnreadable(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	scope := "dep/site.scoped/untrusted/acme/api/"

	zero, err := json.Marshal(refQuota{Scope: scope, Bytes: 0})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()] = map[string]string{refQuotaKey(scope): string(zero)}

	quotas, unreadable, err := c.RefQuotas(t.Context())
	if err != nil || unreadable != 1 || len(quotas) != 0 {
		t.Fatalf("RefQuotas = %v, %d unreadable, %v; want none and one unreadable", quotas, unreadable, err)
	}
}

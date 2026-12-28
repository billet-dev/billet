package ceph

import (
	"context"
	"encoding/json"
	"errors"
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
// holds since its mark stays, one used within the grace is not even marked, and a key not
// taken stays.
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

	// A JOB TAKES THE MARKED KEY ONCE IT IS MARKED, which the pass's own proof keeps.
	active, err := json.Marshal(cacheActive{Key: "acme/api/sticky-ref/bb/npm", Handle: held, Generation: "g2",
		Expires: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][activeKey("a-held")] = string(active)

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

// A PASS'S MARKS ARE EXACTLY ITS PLAN'S (#1720): a taken key's pointer and every generation
// record of it are marked; a key used since the plan read it, by its pointer or its current
// generation, is not; nor one a job's live record holds; a mark of a key the plan no longer
// takes is withdrawn; a key with no pointer, whose removal is under way, keeps its marks; and
// nothing outside the plan's scopes is touched.
func TestAPassesMarksAreExactlyItsPlans(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	idle := time.Now().UTC().Add(-2 * time.Hour)

	taken, since, byName, held := "acme/api/sticky-ref/aa/npm", "acme/api/sticky-ref/bb/npm",
		"acme/api/sticky-ref/ee/npm", "acme/api/sticky-ref/ff/npm"
	withdrawn, going, outside := "acme/api/sticky-ref/cc/npm", "acme/api/sticky-ref/gg/npm", "acme/web/sticky-ref/dd/npm"

	handles := map[string]string{}
	for i, key := range []string{taken, since, byName, held, withdrawn, going, outside} {
		handles[key] = quotaGeneration(t, f, c, key, idle, i+1)
	}

	// AN OLDER GENERATION OF THE TAKEN KEY, which its pointer no longer names.
	older, err := json.Marshal(cachePointer{Key: taken, Generation: "g0", Handle: "billet-cache/cache-g-1-000000000000000000000000",
		UsedAt: idle.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][generationKey(taken, "g0")] = string(older)

	rewrite := func(name string, change func(*cachePointer)) {
		var record cachePointer
		if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][name]), &record); err != nil {
			t.Fatal(err)
		}

		change(&record)

		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}

		f.metadata[c.cacheIndex()][name] = string(encoded)
	}

	// MARKED BEFORE: the withdrawn key by an earlier pass, the other repository's by its own,
	// and the going key's generation, whose pointer a pass removed.
	rewrite(pointerKey(withdrawn), func(r *cachePointer) { r.Expired = true })
	rewrite(pointerKey(outside), func(r *cachePointer) { r.Expired = true })
	rewrite(generationKey(going, "g6"), func(r *cachePointer) { r.Expired = true })
	delete(f.metadata[c.cacheIndex()], pointerKey(going))

	// USED BY NAME since the plan, which refreshes its generation's record alone.
	rewrite(generationKey(byName, "g3"), func(r *cachePointer) { r.UsedAt = time.Now().UTC().Add(-90 * time.Minute) })

	active, err := json.Marshal(cacheActive{Key: held, Handle: handles[held], Generation: "g4",
		Expires: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][activeKey("a-held")] = string(active)

	// THE PLAN READ the used-since key an hour before its last use.
	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{
		{Key: taken, LastUsed: idle}, {Key: since, LastUsed: idle.Add(-time.Hour)},
		{Key: byName, LastUsed: idle}, {Key: held, LastUsed: idle}, {Key: going, LastUsed: idle},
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
		pointerKey(taken):          true,
		generationKey(taken, "g1"): true,
		generationKey(taken, "g0"): true,
		pointerKey(since):          false,
		pointerKey(byName):         false,
		pointerKey(held):           false,
		pointerKey(withdrawn):      false,
		generationKey(going, "g6"): true,
		pointerKey(outside):        true,
	} {
		if got := expired(name); got != want {
			t.Errorf("record %s is marked %v; want %v", name, got, want)
		}
	}
}

// A TAKEN KEY'S WHOLE LINEAGE GOES IN ONE PASS (#1720), not its newest generation alone: the
// generations behind it, each the parent of the writer the next was published from, are
// marked with it, and unwind round by round as the trash is purged between.
func TestATakenKeysWholeLineageGoes(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"

	first := publishWriting(t, c, f, key, "", -1)
	second := publishWriting(t, c, f, key, first.Generation, -1)

	idle := time.Now().UTC().Add(-2 * time.Hour)
	for _, name := range []string{pointerKey(key), generationKey(key, first.Generation), generationKey(key, second.Generation)} {
		var record cachePointer
		if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][name]), &record); err != nil {
			t.Fatal(err)
		}

		record.UsedAt = idle

		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}

		f.metadata[c.cacheIndex()][name] = string(encoded)
	}

	for _, handle := range []string{first.Handle, second.Handle} {
		f.metadata[handle][cacheMetaPrefix+"used_at"] = idle.Format(time.RFC3339Nano)
	}

	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}}); err != nil {
		t.Fatalf("SetQuotaMarks: %v", err)
	}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	for name, handle := range map[string]string{"newest": second.Handle, "older": first.Handle} {
		if f.images[handle] {
			t.Errorf("the %s generation of a taken key was kept", name)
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

	if _, present := f.metadata[c.cacheIndex()][pointerKey(key)]; present {
		t.Fatal("the superseded sweep removed a marked generation and kept its pointer")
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

// markAll marks key's pointer and every generation record of it, as SetQuotaMarks does a key
// it takes.
func markAll(t *testing.T, f *cacheFake, c *Client, key string) {
	t.Helper()

	for name, value := range f.metadata[c.cacheIndex()] {
		if !strings.HasPrefix(name, cacheMetaPrefix+"pointer.") && !strings.HasPrefix(name, cacheMetaPrefix+"generation.") {
			continue
		}

		var record cachePointer
		if err := json.Unmarshal([]byte(value), &record); err != nil {
			t.Fatal(err)
		}

		if record.Key != key {
			continue
		}

		record.Expired = true

		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}

		f.metadata[c.cacheIndex()][name] = string(encoded)
	}
}

// A LONG JOB'S SNAPSHOT CLEARS A MARK MADE WHILE IT RAN (#1720), so a publication that then
// fails does not leave the key it read to go: neither pass takes it, its generation record's
// mark standing under a pointer that no longer has one.
func TestASnapshotClearsAQuotasMark(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"
	first := publishWriting(t, c, f, key, "", -1)

	volume, err := c.Clone(t.Context(), key, "")
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}

	markAll(t, f, c, key)

	if _, err := c.Snapshot(t.Context(), volume); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	var after cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(key)]), &after); err != nil {
		t.Fatal(err)
	}

	if after.Expired || after.Generation != first.Generation {
		t.Fatalf("the pointer after the snapshot = %+v; want %s's, unmarked", after, first.Generation)
	}

	// UNUSED SINCE FOR TWO HOURS by the image's own record, which the passes read.
	f.metadata[first.Handle][cacheMetaPrefix+"used_at"] = time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if !f.images[first.Handle] {
		t.Fatal("a pass removed the generation whose pointer a snapshot unmarked")
	}

	if _, present := f.metadata[c.cacheIndex()][pointerKey(key)]; !present {
		t.Fatal("a pass removed the pointer a snapshot unmarked")
	}
}

// MARKING STOPS AT ITS BUDGET, AND ONLY BETWEEN KEYS (#1720), every writer waiting on the cache
// lock: a key it reached is marked whole, one it did not is left as it was for the next pass,
// and it says it stopped.
func TestMarkingStopsAtItsBudgetBetweenKeys(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	idle := time.Now().UTC().Add(-2 * time.Hour)
	first, second := "acme/api/sticky-ref/aa/npm", "acme/api/sticky-ref/bb/npm"

	for i, key := range []string{first, second} {
		quotaGeneration(t, f, c, key, idle, i+1)
	}

	// THE BUDGET IS SPENT ONCE THE FIRST KEY'S GENERATION RECORD IS MARKED, before its pointer,
	// however often the clock is read: a check inside a key would leave it half marked.
	base := time.Now()
	c.clock = func() time.Time {
		var record cachePointer
		if json.Unmarshal([]byte(f.metadata[c.cacheIndex()][generationKey(first, "g1")]), &record) == nil && record.Expired {
			return base.Add(quotaMarkBudget + time.Second)
		}

		return base
	}

	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"},
		[]QuotaMark{{Key: first, LastUsed: idle}, {Key: second, LastUsed: idle}})
	if !errors.Is(err, ErrQuotaMarkBudget) {
		t.Fatalf("SetQuotaMarks: %v; want it to say it stopped at its budget", err)
	}

	if !slices.Equal(marked, []string{first}) {
		t.Fatalf("marked %v; want the first key alone", marked)
	}

	expired := func(name string) bool {
		var record cachePointer
		if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][name]), &record); err != nil {
			t.Fatal(err)
		}

		return record.Expired
	}

	for name, want := range map[string]bool{
		pointerKey(first): true, generationKey(first, "g1"): true,
		pointerKey(second): false, generationKey(second, "g2"): false,
	} {
		if got := expired(name); got != want {
			t.Errorf("record %s is marked %v; want %v", name, got, want)
		}
	}
}

// A KEY WITH NO POINTER A MARK OF WHICH STANDS IS MARKED WHOLE (#1720), should an earlier
// pass's marks have been cut short, so its lineage goes rather than waiting out its retention.
func TestAPointerlessKeysStandingMarkTakesItsLineage(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"
	idle := time.Now().UTC().Add(-2 * time.Hour)
	quotaGeneration(t, f, c, key, idle, 1)

	older, err := json.Marshal(cachePointer{Key: key, Generation: "g0", Handle: "billet-cache/cache-g-1-000000000000000000000000",
		UsedAt: idle.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][generationKey(key, "g0")] = string(older)

	// A POINTERLESS KEY NO MARK OF WHICH STANDS, a first publication cut short between its
	// record and its pointer, which keeps its retention.
	unmarked := "acme/api/sticky-ref/bb/npm"
	quotaGeneration(t, f, c, unmarked, idle, 2)
	delete(f.metadata[c.cacheIndex()], pointerKey(unmarked))

	// THE NEWEST MARKED, ITS POINTER GONE, the older one never reached.
	var newest cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][generationKey(key, "g1")]), &newest); err != nil {
		t.Fatal(err)
	}

	newest.Expired = true

	encoded, err := json.Marshal(newest)
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][generationKey(key, "g1")] = string(encoded)
	delete(f.metadata[c.cacheIndex()], pointerKey(key))

	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, nil); err != nil {
		t.Fatalf("SetQuotaMarks: %v", err)
	}

	var record cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][generationKey(key, "g0")]), &record); err != nil {
		t.Fatal(err)
	}

	if !record.Expired {
		t.Fatal("the older generation of a pointerless key whose newest is marked was left unmarked")
	}

	var cut cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][generationKey(unmarked, "g2")]), &cut); err != nil {
		t.Fatal(err)
	}

	if cut.Expired {
		t.Fatal("a pointerless key no mark of which stood was marked")
	}
}

// A JOB HOLDING AN OLDER GENERATION OF A KEY HOLDS THE KEY (#1720): its publication expects the
// key's pointer, which a mark would have the full pass remove.
func TestAJobHoldingAnOlderGenerationHoldsItsKey(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"
	idle := time.Now().UTC().Add(-2 * time.Hour)
	quotaGeneration(t, f, c, key, idle, 1)

	active, err := json.Marshal(cacheActive{Key: key, Handle: "billet-cache/cache-g-1-000000000000000000000000", Generation: "g0",
		Expires: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	f.metadata[c.cacheIndex()][activeKey("a-older")] = string(active)

	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}})
	if err != nil {
		t.Fatalf("SetQuotaMarks: %v", err)
	}

	if len(marked) != 0 {
		t.Fatalf("marked %v while a job held an older generation of it", marked)
	}
}

// A MARK CUT SHORT BY A FAILED WRITE NEVER LEAVES A MARKED POINTER OVER AN UNMARKED LINEAGE
// (#1720): the generation records are marked first, so the pointer, still unmarked, keeps its
// generation and its key for the next pass.
func TestAFailedMarkLeavesThePointerUnmarked(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"
	idle := time.Now().UTC().Add(-2 * time.Hour)
	quotaGeneration(t, f, c, key, idle, 1)
	f.failMeta = generationKey(key, "g1")

	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}}); err == nil {
		t.Fatal("SetQuotaMarks answered nil with its generation record's write failing")
	}

	var pointer cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(key)]), &pointer); err != nil {
		t.Fatal(err)
	}

	if pointer.Expired {
		t.Fatal("the pointer was marked over a generation record whose mark failed")
	}
}

// A WITHDRAWAL CUT SHORT BY A FAILED WRITE NEVER LEAVES A MARKED POINTER OVER AN UNMARKED
// LINEAGE (#1720): the pointer is withdrawn first, so a failed write leaves the key marked
// whole, as it was.
func TestAFailedWithdrawalLeavesTheLineageMarked(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/sticky-ref/aa/npm"
	idle := time.Now().UTC().Add(-2 * time.Hour)
	quotaGeneration(t, f, c, key, idle, 1)
	markAll(t, f, c, key)
	f.failMeta = pointerKey(key)

	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, nil); err == nil {
		t.Fatal("SetQuotaMarks answered nil with its pointer's write failing")
	}

	var record cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][generationKey(key, "g1")]), &record); err != nil {
		t.Fatal(err)
	}

	if !record.Expired {
		t.Fatal("a generation record was withdrawn under a pointer still marked")
	}
}

// A KEY THE PLAN COULD NOT JUDGE KEEPS THE MARK IT HAS, AND IS GIVEN NONE (#1733), while another
// the plan no longer takes loses its own.
func TestAKeyLeftUnjudgedKeepsItsMark(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := evictingClient(t, f, f.run)
	idle := time.Now().UTC().Add(-3 * time.Hour)
	marked, unmarked, withdrawn := "acme/api/marked", "acme/api/unmarked", "acme/api/withdrawn"

	for i, key := range []string{marked, unmarked, withdrawn} {
		handle := expiredGeneration(idle, byte('a'+i))
		f.addVolume(handle)

		record := cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: idle, Expired: key != unmarked}
		setIndexRecord(t, f, c, pointerKey(key), record)
		setIndexRecord(t, f, c, generationKey(key, handle), record)
	}

	// AN EARLIER PASS CUT SHORT between a generation's mark and its pointer's.
	half := "acme/api/half"
	handle := expiredGeneration(idle, 'd')
	f.addVolume(handle)
	setIndexRecord(t, f, c, pointerKey(half), cachePointer{Key: half, Generation: handle, Handle: handle, UsedAt: idle})
	setIndexRecord(t, f, c, generationKey(half, handle),
		cachePointer{Key: half, Generation: handle, Handle: handle, UsedAt: idle, Expired: true})

	answered, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{
		{Key: marked, Leave: true}, {Key: unmarked, LastUsed: idle, Leave: true}, {Key: half, Leave: true},
	})
	if err != nil || len(answered) != 0 {
		t.Fatalf("SetQuotaMarks = %v, %v; want no key answered as marked", answered, err)
	}

	if quotaMarked(t, f, c, pointerKey(half)) || !quotaMarked(t, f, c, generationKey(half, handle)) {
		t.Error("a half-marked key left unjudged was changed")
	}

	for key, want := range map[string]bool{marked: true, unmarked: false, withdrawn: false} {
		if got := quotaMarked(t, f, c, pointerKey(key)); got != want {
			t.Errorf("%s is marked %t, want %t", key, got, want)
		}
	}
}

// WITH NO SCOPES ONLY THE KEYS TAKEN ARE TOUCHED (#2712): one marked before keeps its mark, one with
// no pointer whose removal is under way is not marked further, and a key taken is still judged by its
// last use.
func TestNoScopesTouchesOnlyTheKeysTaken(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := evictingClient(t, f, f.run)
	idle := time.Now().UTC().Add(-3 * time.Hour)
	taken, used, marked, going := "acme/api/taken", "acme/api/used", "acme/api/marked", "acme/api/going"

	for i, key := range []string{taken, used, marked} {
		handle := expiredGeneration(idle, byte('a'+i))
		f.addVolume(handle)

		record := cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: idle, Expired: key == marked}
		if key == used {
			record.UsedAt = time.Now().UTC()
		}

		setIndexRecord(t, f, c, pointerKey(key), record)
		setIndexRecord(t, f, c, generationKey(key, handle), record)
	}

	old, published := expiredGeneration(idle, 'd'), expiredGeneration(idle, 'e')
	for _, handle := range []string{old, published} {
		f.addVolume(handle)
		setIndexRecord(t, f, c, generationKey(going, handle),
			cachePointer{Key: going, Generation: handle, Handle: handle, UsedAt: idle, Expired: handle == old})
	}

	answered, err := c.SetQuotaMarks(t.Context(), nil, []QuotaMark{{Key: taken, LastUsed: idle}, {Key: used, LastUsed: idle}})
	if err != nil || !slices.Equal(answered, []string{taken}) {
		t.Fatalf("SetQuotaMarks = %v, %v; want %s alone marked", answered, err, taken)
	}

	for key, want := range map[string]bool{taken: true, used: false, marked: true} {
		if got := quotaMarked(t, f, c, pointerKey(key)); got != want {
			t.Errorf("%s is marked %t, want %t", key, got, want)
		}
	}

	if quotaMarked(t, f, c, generationKey(going, published)) {
		t.Error("a generation of a key that was not taken was marked")
	}
}

// THE SWEEP TAKES WHAT IS SUPERSEDED BEFORE WHAT ONLY A MARK TOOK (#1733), so hundreds of closed
// pull requests' caches never stand between it and a key every job publishes.
func TestTheSweepTakesTheSupersededBeforeTheMarked(t *testing.T) {
	t.Parallel()

	f := newCacheFake()

	var removed []string

	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if i := slices.IndexFunc(args, func(a string) bool { return strings.Contains(a, "/cache-g-") }); i > 0 &&
			removesGeneration(args) {
			removed = append(removed, args[i])
		}

		return f.run(ctx, bin, args)
	})
	now := time.Now().UTC()
	record := func(key, handle string, expired bool) cachePointer {
		return cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: now.Add(-2 * time.Hour), Expired: expired}
	}

	// THE MARKED ONES ARE THE OLDEST, so first by name.
	var marked []string
	for i := range 3 {
		key, handle := fmt.Sprintf("acme/api/closed-%d", i), expiredGeneration(now.Add(time.Duration(i-9)*time.Hour), 'a')
		marked = append(marked, handle)
		f.addVolume(handle)
		setIndexRecord(t, f, c, pointerKey(key), record(key, handle, true))
		setIndexRecord(t, f, c, generationKey(key, handle), record(key, handle, true))
	}

	const hot = "acme/api/go"

	old, current := expiredGeneration(now.Add(-3*time.Hour), 'b'), expiredGeneration(now.Add(-2*time.Hour), 'c')
	f.addVolume(old)
	f.addVolume(current)
	setIndexRecord(t, f, c, pointerKey(hot), record(hot, current, false))
	setIndexRecord(t, f, c, generationKey(hot, old), record(hot, old, false))
	setIndexRecord(t, f, c, generationKey(hot, current), record(hot, current, false))

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if want := append([]string{old}, marked...); !slices.Equal(removed, want) {
		t.Errorf("removed %v, want %v", removed, want)
	}
}

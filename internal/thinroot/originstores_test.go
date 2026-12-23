package thinroot

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// theStore and otherStore are the fake's store and another a node's configuration moves to.
const (
	theStore   = "ceph:fake/billet-cache"
	otherStore = "ceph:other/billet-cache"
)

// keptOf reads the origins owed a release under dir, failing the test on an error.
func keptOf(t *testing.T, h *harness) []OriginRecord {
	t.Helper()

	kept, err := KeptOrigins(t.Context(), h.dir)
	if err != nil {
		t.Fatal(err)
	}

	return kept
}

// AN ORIGIN OF ANOTHER STORE IS KEPT, NEVER RELEASED BY NAME WHERE IT IS NOT (#1503): a node
// whose configuration moved to another store keeps the origin its last volume read, still in
// the store it was made in, and a reclaim there keeps it too; once the node has that store
// again, a reclaim releases it there and forgets it.
func TestAnOriginOfAnotherStoreIsKeptRatherThanReleasedThere(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	origin := h.registry().Origins()[0].Name

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.store.moveStore(otherStore)

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if slices.Contains(h.store.released, origin) || !h.store.heldElsewhere(theStore, origin) {
		t.Fatalf("the origin was released as %v, or is not in the store it was made in", h.store.released)
	}

	if kept := keptOf(t, h); len(kept) != 1 || kept[0] != (OriginRecord{origin, generation, theStore}) {
		t.Fatalf("the origins kept are %+v, want %s of %s in %s", kept, origin, generation, theStore)
	}

	if len(h.registry().Origins()) != 0 {
		t.Fatalf("the registry still names %+v", h.registry().Origins())
	}

	reclaimed, err := h.disk.Reclaim(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if len(reclaimed.Kept) != 1 || reclaimed.Kept[0].Name != origin || slices.Contains(h.store.released, origin) {
		t.Fatalf("a reclaim in another store answered %+v and released %v, want the origin kept", reclaimed,
			h.store.released)
	}

	h.store.moveStore(theStore)

	reclaimed, err = h.disk.Reclaim(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(reclaimed.Owed, []string{origin}) || !slices.Contains(h.store.released, origin) ||
		len(keptOf(t, h)) != 0 {
		t.Fatalf("a reclaim in the origin's own store answered %+v and released %v, want it released and forgotten",
			reclaimed, h.store.released)
	}
}

// A LAUNCH WHOSE GENERATION'S ORIGIN IS IN ANOTHER STORE MAKES ANOTHER HERE (#1503), keeping the
// one there unread; and one a volume still reads stays, the launch made in the store, which
// the registry's one origin a generation cannot hold beside it.
func TestALaunchWhoseOriginIsInAnotherStoreMakesAnotherHere(t *testing.T) {
	t.Parallel()

	t.Run("unread", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)

		old := testPrefix + "000000000000000000000077"
		if err := h.registry().RecordOrigin(old, generation); err != nil {
			t.Fatal(err)
		}

		if err := writeOriginStores(h.dir, map[string]OriginRecord{old: {old, generation, otherStore}}); err != nil {
			t.Fatal(err)
		}

		h.store.elsewhere = map[string]map[string]string{otherStore: {old: generation}}

		if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
			t.Fatal(err)
		}

		if _, ok := h.store.recorded[nameB]; ok {
			t.Fatalf("the launch was made in the store, %v", h.store.recorded)
		}

		origins := h.registry().Origins()
		if len(origins) != 1 || origins[0].Name == old {
			t.Fatalf("the registry records %+v, want a new origin made here", origins)
		}

		records, err := readOriginStores(h.dir)
		if err != nil || records[origins[0].Name].Store != theStore {
			t.Fatalf("the new origin is recorded as %+v (%v), want it in %s", records, err, theStore)
		}

		if kept := keptOf(t, h); len(kept) != 1 || kept[0].Name != old || kept[0].Store != otherStore ||
			slices.Contains(h.store.released, old) {
			t.Fatalf("the origin of another store is kept as %+v, released %v", kept, h.store.released)
		}
	})

	t.Run("read by a volume", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)

		if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
			t.Fatal(err)
		}

		h.store.moveStore(otherStore)

		if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
			t.Fatal(err)
		}

		fallback, ok, err := ReadFallback(h.dir)
		if err != nil || !ok || fallback.Reason != FallbackUnavailable || h.store.recorded[nameB] != otherStore {
			t.Fatalf("the launch's fallback is %+v (%t, %v) and it was recorded in %q, want it made in the store "+
				"as unavailable", fallback, ok, err, h.store.recorded[nameB])
		}

		if len(keptOf(t, h)) != 0 || len(h.registry().Origins()) != 1 {
			t.Fatalf("an origin a volume reads was kept: %+v", keptOf(t, h))
		}
	})
}

// NO LAUNCH BOOTS ANOTHER IMAGE POOL'S GENERATION OF THE NAME (#2412), after a node's image pool was changed: its
// origin is released and another made of this pool's, and one a volume still reads stays, the launch made in the store.
func TestALaunchWhoseOriginIsAnotherImagePoolsMakesAnother(t *testing.T) {
	t.Parallel()

	// lost is a release whose answer never came: the origin may be gone, and is owed still.
	for name, tc := range map[string]struct{ read, lost bool }{
		"read by a volume": {read: true}, "read by none": {}, "its release unanswered": {lost: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			read := tc.read

			old := testPrefix + "000000000000000000000077"
			if err := h.registry().RecordOrigin(old, generation); err != nil {
				t.Fatal(err)
			}

			h.store.mu.Lock()
			h.store.origins[old] = generation
			h.store.mu.Unlock()

			if read {
				if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
					t.Fatal(err)
				}
			}

			h.store.mu.Lock()
			h.store.otherPool = []string{old}
			if tc.lost {
				h.store.releaseErr = errors.New("rbd: (110) Connection timed out")
			}
			if read {
				// NOTHING MORE IS ASKED OF THE STORE to know it stays.
				h.store.listErr = errors.New("rbd: (110) Connection timed out")
			}
			h.store.mu.Unlock()

			if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
				t.Fatal(err)
			}

			origins, inStore := h.registry().Origins(), h.store.recorded[nameB] != ""
			if len(origins) != 1 || (origins[0].Name == old) != read || inStore != read {
				t.Fatalf("the registry records %+v, and the launch was made in the store %t; want the old origin kept and "+
					"the store used only while it is read", origins, inStore)
			}

			// THE NEW ONE'S RECORD OUTLIVES THE OLD ONE'S, which is dropped from the records as they are by then.
			records, err := readOriginStores(h.disk.dir)
			if err != nil || !read && records[origins[0].Name].Store == "" {
				t.Fatalf("the origins' stores are recorded as %+v (%v), want the new one's among them", records, err)
			}

			// WHATEVER BECAME OF THE RELEASE'S ANSWER, no launch is sent to the old one again, and it stays owed.
			if kept := keptOf(t, h); (len(kept) == 1 && kept[0].Name == old) != tc.lost ||
				slices.Contains(h.store.released, old) == (read || tc.lost) {
				t.Fatalf("the launch left %+v owed and released %v; want the old origin released once nothing reads it, "+
					"and owed while that is unanswered", kept, h.store.released)
			}

			h.store.mu.Lock()
			h.store.releaseErr, h.store.listErr = nil, nil
			h.store.mu.Unlock()

			if _, err := h.disk.Reclaim(t.Context()); err != nil {
				t.Fatal(err)
			}

			if len(keptOf(t, h)) != 0 || slices.Contains(h.store.released, old) == read {
				t.Errorf("a reclaim left %+v owed and released %v; want the old origin released only once nothing reads it",
					keptOf(t, h), h.store.released)
			}
		})
	}
}

// AN ORIGIN FROM BEFORE STORES WERE RECORDED IS THIS STORE'S ONLY ONCE ITS LISTING NAMES IT
// (#1503): one it lists is released; one it does not is kept, its store not told, never
// released by name here.
func TestAnOriginFromBeforeStoresIsPlacedByTheListing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	listed, unlisted := testPrefix+"000000000000000000000081", testPrefix+"000000000000000000000082"

	reg := h.registry()
	if err := reg.RecordOrigin(listed, "ubuntu-2404-x64@g1"); err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin(unlisted, "ubuntu-2404-x64@g2"); err != nil {
		t.Fatal(err)
	}

	h.store.origins[listed] = "ubuntu-2404-x64@g1"

	reclaimed, err := h.disk.Reclaim(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(reclaimed.Unread, []string{listed}) || slices.Contains(h.store.released, unlisted) {
		t.Fatalf("the reclaim answered %+v and released %v, want the listed one released alone", reclaimed,
			h.store.released)
	}

	if kept := keptOf(t, h); len(kept) != 1 || kept[0] != (OriginRecord{unlisted, "ubuntu-2404-x64@g2", ""}) {
		t.Fatalf("the origins kept are %+v, want the unlisted one, its store not told", kept)
	}
}

// A RELEASE IS ANSWERED IN THE STORE IT IS BOUND TO, HOWEVER THE CONFIGURATION MOVES WHILE IT RUNS (#1503, #2369):
// bound before anything of it is read, where the origin is, its release and the store asked after it are that one
// cluster's, so the origin it released there is forgotten, never kept owed in a store it was not asked of.
func TestAReleaseIsAnsweredInTheStoreItIsBoundTo(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	origin := h.registry().Origins()[0].Name

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	// THE CONFIGURATION MOVED THE MOMENT THE RELEASE IS BOUND, to a store holding an origin of the same name.
	h.store.mu.Lock()
	h.store.elsewhere = map[string]map[string]string{otherStore: {origin: "b's"}}
	h.store.afterPin = func() {
		h.store.mu.Lock()
		defer h.store.mu.Unlock()

		h.store.elsewhere[theStore] = h.store.origins
		h.store.origins = h.store.elsewhere[otherStore]
		delete(h.store.elsewhere, otherStore)
		h.store.id = otherStore
		h.store.afterPin = nil
	}
	h.store.mu.Unlock()

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.store.mu.Lock()
	moved := h.store.id == otherStore
	releasedInA := slices.Contains(h.store.released, origin+"@"+theStore)
	_, stillInA := h.store.elsewhere[theStore][origin]
	_, keptInB := h.store.origins[origin]
	h.store.mu.Unlock()

	if !moved || !releasedInA || stillInA || !keptInB || len(keptOf(t, h)) != 0 {
		t.Fatalf("moved %t: the origin was released in %s %t (still there %t), B's kept %t, owed %+v; want it "+
			"released in %s alone and forgotten", moved, theStore, releasedInA, stillInA, keptInB, keptOf(t, h),
			theStore)
	}
}

// AN ORIGIN MADE WHILE THE STORE MOVED RECORDS NONE (#1503): the store asked before and after
// the clone disagree, so where it is cannot be told.
func TestAnOriginMadeWhileTheStoreMovedRecordsNone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	h.store.mu.Lock()
	h.store.onStoreID = func(n int) {
		if n == 2 {
			h.store.id = otherStore
		}
	}
	h.store.mu.Unlock()

	// WHETHER THE LAUNCH IS MADE IS NOT WHAT IS HELD: the fake moves only the store's id, so its
	// map succeeds; the record is what this test reads.
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, nil); err != nil {
		t.Logf("the launch answered %v, which this test does not hold", err)
	}

	records, err := readOriginStores(h.dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range records {
		if r.Store != "" {
			t.Fatalf("an origin made while the store moved is recorded in %q", r.Store)
		}
	}

	if len(records) == 0 {
		t.Fatal("the origin made was not recorded")
	}
}

// A RECORD OF THE ORIGINS' STORES THAT CANNOT BE READ MAKES NO ORIGIN AND FAILS NO TEARDOWN
// (#1503): what is owed a release cannot be told, so nothing is made beside it, while a
// volume's discard, which reads only the registry, goes on.
func TestAnUnreadableRecordOfStoresMakesNoOriginAndFailsNoTeardown(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.dir, originStoresFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	created := h.store.created

	if _, err := h.disk.CloneRootRecording(t.Context(), "ubuntu-2404-x64@g9", nameB, 0, nil); err == nil ||
		h.store.created != created {
		t.Fatalf("a launch over an unreadable record answered %v and made %d origin(s)", err,
			h.store.created-created)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatalf("a discard over an unreadable record of origins' stores: %v", err)
	}

	if _, err := KeptOrigins(t.Context(), h.dir); err == nil {
		t.Fatal("the origins kept over an unreadable record were answered as none")
	}
}

// ONLY A KEPT ORIGIN IS FORGOTTEN (#1503): one the registry names is the pool's, and one
// recorded nowhere is nothing of billet's; a kept one goes, its record answered, nothing
// released.
func TestOnlyAKeptOriginIsForgotten(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	origin := h.registry().Origins()[0].Name

	if _, err := ForgetOrigin(t.Context(), h.dir, origin); !errors.Is(err, ErrNotKept) {
		t.Fatalf("forgetting an origin the registry names answered %v", err)
	}

	if _, err := ForgetOrigin(t.Context(), h.dir, testPrefix+"000000000000000000000099"); !errors.Is(err, ErrNotKept) {
		t.Fatalf("forgetting an origin nothing records answered %v", err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.store.moveStore(otherStore)

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	forgot, err := ForgetOrigin(t.Context(), h.dir, origin)
	if err != nil || forgot != (OriginRecord{origin, generation, theStore}) {
		t.Fatalf("forgetting the kept origin answered %+v, %v", forgot, err)
	}

	if len(keptOf(t, h)) != 0 || slices.Contains(h.store.released, origin) || !h.store.heldElsewhere(theStore, origin) {
		t.Fatalf("after the forget, kept %+v and released %v, want nothing kept and nothing released",
			keptOf(t, h), h.store.released)
	}
}

// AN ABANDON KEEPS THE ORIGINS OF ANOTHER STORE AND DOES NOT END THE POOL WHILE ONE IS (#1503):
// it releases what this store holds, forgets the root disks, keeps the other store's origins
// owed and refuses naming them; once they are forgotten, abandoning again ends the pool.
func TestAnAbandonKeepsTheOriginsOfAnotherStore(t *testing.T) {
	t.Parallel()

	dir, store, origins := abandonedNode(t)

	if err := writeOriginStores(dir, map[string]OriginRecord{
		origins[0]: {origins[0], generation + "a", theStore},
		origins[1]: {origins[1], generation + "b", otherStore},
	}); err != nil {
		t.Fatal(err)
	}

	delete(store.origins, origins[1])
	store.elsewhere = map[string]map[string]string{otherStore: {origins[1]: generation}}

	done, err := Abandon(t.Context(), quietLog(), store, dir, testPrefix, gone)
	if !errors.Is(err, ErrOriginsElsewhere) {
		t.Fatalf("an abandon with an origin in another store answered %v", err)
	}

	if slices.Contains(store.released, origins[1]) || !slices.Contains(store.released, origins[0]) ||
		len(done.Kept) != 1 || done.Kept[0].Name != origins[1] || done.Fallback {
		t.Fatalf("the abandon answered %+v and released %v, want this store's released and the other's kept", done,
			store.released)
	}

	if _, err := os.Stat(fallbackPath(dir)); err != nil {
		t.Fatalf("an abandon that kept an origin ended the pool's record of launches made in the store: %v", err)
	}

	if _, err := ForgetOrigin(t.Context(), dir, origins[1]); err != nil {
		t.Fatal(err)
	}

	done, err = Abandon(t.Context(), quietLog(), store, dir, testPrefix, gone)
	if err != nil || !done.Fallback {
		t.Fatalf("abandoning again once nothing is kept answered %+v, %v", done, err)
	}
}

// A RELAUNCH OVER A STALE RECORD, ITS STORE MOVED SINCE, KEEPS THE OLD ORIGIN WHOLE (#1503): the
// stale volume removed, the old origin kept with its generation and store and a new one made,
// the stale record's origin asked about again afterwards changes nothing, and the record of
// origins' stores still reads.
func TestARelaunchOverAStaleRecordKeepsTheOldOriginWhole(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	old := h.registry().Origins()[0].Name

	h.store.moveStore(otherStore)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatalf("the relaunch over the stale record: %v", err)
	}

	kept, err := KeptOrigins(t.Context(), h.dir)
	if err != nil {
		t.Fatalf("the record of origins' stores no longer reads: %v", err)
	}

	if len(kept) != 1 || kept[0] != (OriginRecord{old, generation, theStore}) {
		t.Fatalf("the origins kept are %+v, want %s of %s in %s", kept, old, generation, theStore)
	}

	if slices.Contains(h.store.released, old) {
		t.Fatalf("the old origin was released in a store it was not made in: %v", h.store.released)
	}
}

// A RECORD NO READER WOULD TAKE IS NEVER WRITTEN (#1503): an origin with no generation, or none
// named, refuses the write and leaves the record there as it was.
func TestARecordNoReaderTakesIsNotWritten(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	good := map[string]OriginRecord{"billet-origin-a": {"billet-origin-a", generation, theStore}}
	if err := writeOriginStores(dir, good); err != nil {
		t.Fatal(err)
	}

	for name, bad := range map[string]map[string]OriginRecord{
		"no generation": {"billet-origin-a": {"billet-origin-a", "", theStore}},
		"no name":       {"billet-origin-a": {"", generation, theStore}},
		"another name":  {"billet-origin-a": {"billet-origin-b", generation, theStore}},
	} {
		if err := writeOriginStores(dir, bad); err == nil {
			t.Errorf("a record of %s was written", name)
		}
	}

	if records, err := readOriginStores(dir); err != nil || records["billet-origin-a"] != good["billet-origin-a"] {
		t.Fatalf("the record reads %+v, %v, want it as it was", records, err)
	}
}

// AN ORIGIN THE REGISTRY NO LONGER NAMES IS NOT ASKED ABOUT AGAIN (#1503): it was kept or released
// already, its record whole, so a release of it asks no store and changes nothing.
func TestAnOriginTheRegistryForgotIsLeftAlone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	const kept = testPrefix + "000000000000000000000055"

	if err := writeOriginStores(h.dir, map[string]OriginRecord{kept: {kept, generation, otherStore}}); err != nil {
		t.Fatal(err)
	}

	asked := h.store.storeIDs

	released, err := h.disk.releaseUnread(t.Context(), h.registry(), kept)
	if err != nil || released || h.store.storeIDs != asked || len(h.store.released) != 0 {
		t.Fatalf("a release of an origin the registry forgot answered %t, %v, asked the store %d times and released %v",
			released, err, h.store.storeIDs-asked, h.store.released)
	}

	if records, err := readOriginStores(h.dir); err != nil || records[kept] != (OriginRecord{kept, generation, otherStore}) {
		t.Fatalf("its record reads %+v, %v, want it whole", records, err)
	}
}

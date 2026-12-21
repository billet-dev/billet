package firecracker

import (
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// A HELD BUILD'S CLONE, AND A TEARDOWN'S DISCARD OF A ROOT RECORDED IN A STORE, RUN BOUND TO THAT STORE (#2369):
// what the launch clones and what the teardown discards are answered by the cluster the store was proved to be;
// a build not held is bound the same way, where its launch reads the store it records.
func TestAHeldClonesAndADiscardRunBoundToTheirStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 10 << 30}

	spec := aGoldenBuild()
	spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, 20<<30, "ceph:fake/billet-cache"
	h.launchSpec(t, spec)

	h.disk.mu.Lock()
	clones, resolves := slices.Clone(h.disk.boundClones), slices.Clone(h.disk.resolveStores)
	h.disk.mu.Unlock()

	if len(clones) != 1 || !clones[0] {
		t.Fatalf("the held build's clones ran bound %v, want its one clone bound", clones)
	}

	// ITS GENERATION AND ITS KERNEL RESOLVED UNDER THE SAME BINDING, before anything of the store is read.
	if len(resolves) == 0 || slices.ContainsFunc(resolves, func(s string) bool { return s != spec.ExpectedStore }) {
		t.Errorf("the held build's generation and kernel were resolved bound to %v, want each to %s", resolves,
			spec.ExpectedStore)
	}

	// ITS STORE READ ONCE, its pin's read in the place of the read a launch always made (#2369): the clone and
	// the size bound to it ask nothing again, so binding a launch costs no command it did not run before.
	h.disk.mu.Lock()
	reads := h.disk.storeReads
	h.disk.mu.Unlock()

	if reads != 1 {
		t.Errorf("the held build's launch asked its store %d times, want once", reads)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	h.disk.mu.Lock()
	discards := slices.Clone(h.disk.boundDiscards)
	h.disk.mu.Unlock()

	if len(discards) == 0 || slices.Contains(discards, false) {
		t.Errorf("the teardown's discards ran bound %v, want every one bound", discards)
	}

	unheld := newHarness(t)
	unheld.launchSpec(t, aGoldenBuild())

	unheld.disk.mu.Lock()
	clones = slices.Clone(unheld.disk.boundClones)
	unheld.disk.mu.Unlock()

	// EVERY LAUNCH IS BOUND WHERE IT READS ITS STORE, held or not.
	if len(clones) != 1 || !clones[0] {
		t.Errorf("a build not held cloned bound %v, want its clone bound to the store it records", clones)
	}
}

// A SUSPENSION SNAPSHOTS ITS ROOT BOUND TO THE STORE THE ROOT WAS MADE IN (#2369): what it snapshots, renames and
// removes is that cluster's, whatever the configuration does meanwhile.
func TestASuspensionIsBoundToItsRootsStore(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.RootStore == "" {
		t.Fatalf("the workspace's root records the store %q (%v), want one", res.RootStore, err)
	}

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err != nil {
		t.Fatalf("SuspendWorkspace: %v", err)
	}

	h.disk.mu.Lock()
	stores := slices.Clone(h.disk.snapshotStores)
	h.disk.mu.Unlock()

	if len(stores) == 0 || slices.ContainsFunc(stores, func(s string) bool { return s != res.RootStore }) {
		t.Errorf("the suspension's snapshots were bound to %v, want every one to its root's store %s", stores,
			res.RootStore)
	}
}

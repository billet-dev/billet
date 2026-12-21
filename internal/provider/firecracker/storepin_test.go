package firecracker

import (
	"slices"
	"testing"
)

// A HELD BUILD'S CLONE, AND A TEARDOWN'S DISCARD OF A ROOT RECORDED IN A STORE, RUN BOUND TO THAT STORE (#2369):
// what the launch clones and what the teardown discards are answered by the cluster the store was proved to be;
// a build not held is cloned as before.
func TestAHeldClonesAndADiscardRunBoundToTheirStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 10 << 30}

	spec := aGoldenBuild()
	spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, 20<<30, "ceph:fake/billet-cache"
	h.launchSpec(t, spec)

	h.disk.mu.Lock()
	clones := slices.Clone(h.disk.boundClones)
	h.disk.mu.Unlock()

	if len(clones) != 1 || !clones[0] {
		t.Fatalf("the held build's clones ran bound %v, want its one clone bound", clones)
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

	if len(clones) != 1 || clones[0] {
		t.Errorf("a build not held cloned bound %v, want its clone as before", clones)
	}
}

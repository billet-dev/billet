package firecracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"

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

// storeElsewhereErr is a store's refusal of a cluster it measured to be another store, as the Ceph client says so.
type storeElsewhereErr struct{}

func (storeElsewhereErr) Error() string {
	return "ceph: this node's store is not the one the operation expects"
}
func (storeElsewhereErr) StoreElsewhere() bool { return true }

// A HELD BUILD WHOSE STORE IS MEASURED TO BE ANOTHER IS REFUSED AS A MISMATCH, NEVER AS COULD-NOT-TELL (#2369): its
// binding's refusal of another store ends the build, while a store that cannot be read is asked again.
func TestAHeldLaunchOnAStoreElsewhereIsAMismatch(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"measured elsewhere": {storeElsewhereErr{}, provider.RootStoreMismatch},
		"unreadable":         {errors.New("ceph: read the monitor map: timed out"), provider.RootUnmeasured},
	} {
		h := newHarness(t)
		h.disk.rootStoreErr = c.err

		spec := aGoldenBuild()
		spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, 20<<30, "ceph:fake/billet-cache"

		_, err := h.p.Launch(t.Context(), spec)
		if refused, ok := errors.AsType[*provider.RootRefused](err); !ok || refused.Reason != c.want {
			t.Errorf("%s: a held launch answered %v, want it refused %s", name, err, c.want)
		}
	}
}

// poolLikeDisk is a root disk that binds nothing, as a node's own pool does: it names its pool as where a root is
// made, and makes one it cannot take in the store, recording that store first.
type poolLikeDisk struct {
	RootDisk

	fake  *fakeDisk
	store string
}

func (d poolLikeDisk) RootStoreID(context.Context) (string, error) { return "thin", nil }

func (d poolLikeDisk) RootStoreHolds(context.Context, string, string) error { return nil }

func (d poolLikeDisk) CloneRootRecording(
	ctx context.Context, image, name string, capacity config.ByteSize, record func(string) error,
) (string, error) {
	if err := record(d.store); err != nil {
		return "", err
	}

	return d.fake.CloneRoot(ctx, image, name, capacity)
}

// A LAUNCH HELD TO A STORE BOOTS NOTHING OF ANOTHER'S (#2397): a probe whose command is bound to one store is
// refused on a disk that binds to another, and on a disk that binds nothing its clone is refused before it is
// made in another store, while its own pool's root, which no store holds, is made as before.
func TestALaunchHeldToAStoreBootsNothingOfAnothers(t *testing.T) {
	t.Parallel()

	held := newHarness(t)
	held.disk.rootStore = "ceph:b/billet-cache"

	spec := aSpec()
	spec.ExpectedStore = "ceph:a/billet-cache"

	if _, err := held.p.Launch(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "held to") {
		t.Fatalf("a launch held to A on a disk in B answered %v, want it refused", err)
	}

	held.disk.mu.Lock()
	cloned := len(held.disk.cloned)
	held.disk.mu.Unlock()

	if cloned != 0 {
		t.Errorf("the refused launch cloned %d roots, want none", cloned)
	}

	// ON A DISK THAT BINDS NOTHING, A FALLBACK TO ANOTHER STORE IS REFUSED BEFORE ITS CLONE IS MADE.
	elsewhere := newHarness(t)
	elsewhere.p.disk = poolLikeDisk{RootDisk: elsewhere.disk, fake: elsewhere.disk, store: "ceph:b/billet-cache"}

	if _, err := elsewhere.p.Launch(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "held to") {
		t.Fatalf("a launch held to A falling back to B answered %v, want it refused", err)
	}

	elsewhere.disk.mu.Lock()
	cloned = len(elsewhere.disk.cloned)
	elsewhere.disk.mu.Unlock()

	if cloned != 0 {
		t.Errorf("the refused fallback cloned %d roots, want none", cloned)
	}

	// AND ONE TO ITS OWN STORE IS MADE AS BEFORE.
	own := newHarness(t)
	own.p.disk = poolLikeDisk{RootDisk: own.disk, fake: own.disk, store: "ceph:a/billet-cache"}
	own.launchSpec(t, spec)
}

// A SUSPENSION THAT FINISHES A WOKEN RESUME'S CLEANUP FIRST IS BOUND FROM THE CLEANUP ON (#2369, #2397): what the
// cleanup lets go of, what the suspension snapshots and what it renames are all the root's store's, each step
// bound to it.
func TestASuspensionFinishingAResumeIsBoundFromItsCleanup(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil || res.RootStore == "" {
		t.Fatalf("the workspace's root records the store %q (%v), want one", res.RootStore, err)
	}

	res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err != nil {
		t.Fatalf("SuspendWorkspace: %v", err)
	}

	h.disk.mu.Lock()
	calls := slices.Clone(h.disk.suspensionStores)
	h.disk.mu.Unlock()

	if !slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "unresume ") }) ||
		!slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "snapshot ") }) {
		t.Fatalf("the suspension asked %v, want its resume's cleanup and its own snapshot", calls)
	}

	for _, c := range calls {
		if !strings.HasSuffix(c, "@"+res.RootStore) {
			t.Errorf("the suspension's %q ran bound elsewhere than its root's store %s", c, res.RootStore)
		}
	}
}

// A SUSPENSION WHOSE STORE CANNOT BE BOUND IS ABORTED BEFORE IT FINISHES A WOKEN RESUME'S CLEANUP (#2369): begun
// nowhere, said aborted, and nothing of the resume's let go of.
func TestASuspensionWhoseStoreCannotBeBoundTouchesNoResume(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreErr = errors.New("ceph: read the monitor map: timed out")
	h.disk.mu.Unlock()

	_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose store cannot be bound answered %v, want it aborted", err)
	}

	h.disk.mu.Lock()
	calls := slices.Clone(h.disk.suspensionStores)
	h.disk.mu.Unlock()

	if len(calls) != 0 {
		t.Errorf("the aborted suspension asked the store %v, want nothing", calls)
	}
}

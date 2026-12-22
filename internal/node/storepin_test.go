package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// pinMark marks a context a pinningSizer bound.
type pinMark struct{}

// pinningSizer is a familySizer whose store binds an operation to one cluster, answering pinned as that
// cluster's store or pinErr, and records whether each listing and reclaim ran bound.
type pinningSizer struct {
	*familySizer

	pinned string
	pinErr error

	listedBound, reclaimedBound []bool
}

func (s *pinningSizer) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	if s.pinErr != nil {
		return ctx, "", s.pinErr
	}

	if expected != "" && s.pinned != expected {
		return ctx, "", errors.New("the store is " + s.pinned + ", not " + expected)
	}

	return context.WithValue(ctx, pinMark{}, true), s.pinned, nil
}

func (s *pinningSizer) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	s.listedBound = append(s.listedBound, ctx.Value(pinMark{}) != nil)

	return s.familySizer.GoldenDisks(ctx)
}

func (s *pinningSizer) ReclaimGolden(ctx context.Context, builder string) error {
	s.reclaimedBound = append(s.reclaimedBound, ctx.Value(pinMark{}) != nil)

	return s.familySizer.ReclaimGolden(ctx, builder)
}

// A LISTING AND A RECLAIM HELD TO THE STORE THEIR PLANE NAMES RUN BOUND TO IT (#2369): each is bound to one cluster
// before anything of the store is read, and a binding to another store, or one that cannot be read, refuses it
// with nothing listed or reclaimed.
func TestAListingAndAReclaimRunBoundToTheStoreTheirPlaneNames(t *testing.T) {
	t.Parallel()

	const store = "ceph:a/pool"

	newHost := func(t *testing.T, pinned string, pinErr error) (*Runner, *pinningSizer) {
		t.Helper()

		r, host := launchingRunner(t, nil)
		s := &pinningSizer{familySizer: &familySizer{launchingHost: host, store: store,
			disks: []provider.GoldenDisk{{Builder: "a", Bytes: 8 << 30}}}, pinned: pinned, pinErr: pinErr}
		r.provider = s

		return r, s
	}

	r, s := newHost(t, store, nil)

	var listed nodeapi.WorkspaceResult
	if err := r.goldenDisks(t.Context(), nodeapi.WorkspaceCommand{Store: store}, &listed); err != nil {
		t.Fatalf("goldenDisks: %v", err)
	}

	if len(s.listedBound) != 1 || !s.listedBound[0] || !listed.Listed {
		t.Errorf("the listing ran bound %v (listed %t), want once, bound, whole", s.listedBound, listed.Listed)
	}

	var reclaimed nodeapi.WorkspaceResult
	if err := r.goldenReclaim(t.Context(), nodeapi.WorkspaceCommand{Builders: []string{"a"}, Store: store},
		&reclaimed); err != nil {
		t.Fatalf("goldenReclaim: %v", err)
	}

	if len(s.reclaimedBound) != 1 || !s.reclaimedBound[0] {
		t.Errorf("the reclaim ran bound %v, want once, bound", s.reclaimedBound)
	}

	// BOUND TO ANOTHER STORE, OR NOT BOUND AT ALL: refused, nothing listed or reclaimed.
	for name, host := range map[string]struct {
		pinned string
		err    error
	}{
		"another store": {pinned: "ceph:b/pool"},
		"unreadable":    {err: errors.New("mon dump timed out")},
	} {
		r, s := newHost(t, host.pinned, host.err)

		var out nodeapi.WorkspaceResult
		if err := r.goldenDisks(t.Context(), nodeapi.WorkspaceCommand{Store: store}, &out); err == nil ||
			len(s.listedBound) != 0 || out.Listed {
			t.Errorf("%s: the listing answered %v having listed %d times, want it refused, nothing listed", name, err,
				len(s.listedBound))
		}

		err := r.goldenReclaim(t.Context(), nodeapi.WorkspaceCommand{Builders: []string{"a"}, Store: store}, &out)
		if err == nil || len(s.reclaimedBound) != 0 {
			t.Errorf("%s: the reclaim answered %v having reclaimed %d times, want it refused, nothing reclaimed", name,
				err, len(s.reclaimedBound))
		}

		if host.pinned != "" && !strings.Contains(err.Error(), host.pinned) {
			t.Errorf("%s: the refusal says %q, want it to name the store it was bound to", name, err)
		}
	}
}

// holdingSizer is a pinningSizer whose provider holds a golden build's root to what it reserved.
type holdingSizer struct{ *pinningSizer }

func (holdingSizer) HoldsGoldenRoot() {}

// elsewhere is a store's refusal of a cluster it measured to be another store, as the Ceph client's says so.
type elsewhere struct{}

func (elsewhere) Error() string {
	return "ceph: this node's store is not the one the operation expects"
}
func (elsewhere) StoreElsewhere() bool { return true }

// A HELD BUILD WHOSE STORE IS MEASURED TO BE ANOTHER IS A MISMATCH, NEVER COULD-NOT-TELL (#2369): its binding's
// refusal of another store ends the build as the comparison would, while a store that cannot be read is asked
// again.
func TestAHeldBuildWhoseStoreIsElsewhereIsAMismatch(t *testing.T) {
	t.Parallel()

	const store = "ceph:a/pool"

	for name, c := range map[string]struct {
		err  error
		want nodeapi.RootRefusal
	}{
		"measured elsewhere": {elsewhere{}, nodeapi.RootStoreMismatch},
		"unreadable":         {errors.New("mon dump timed out"), nodeapi.RootUnmeasured},
	} {
		r, host := launchingRunner(t, nil)
		r.provider = holdingSizer{&pinningSizer{familySizer: &familySizer{launchingHost: host, store: store},
			pinErr: c.err}}

		var out nodeapi.WorkspaceResult
		if _, err := r.rootHeldIn(t.Context(), store, &out); err == nil || out.RootRefused != c.want {
			t.Errorf("%s: a held build's store answered %v, refused %q; want %q", name, err, out.RootRefused, c.want)
		}
	}
}

// sharingSizer is a pinningSizer that shares a golden, recording whether each share ran bound.
type sharingSizer struct {
	*pinningSizer

	sharedBound []bool
}

func (s *sharingSizer) ShareGolden(ctx context.Context, _ string, _ provider.SnapshotEvidence) error {
	s.sharedBound = append(s.sharedBound, ctx.Value(pinMark{}) != nil)

	return nil
}

// A GOLDEN'S SHARE IS BOUND TO THE STORE ITS PLANE RECORDED THE DISK IN (#2397): shared in that cluster alone, and
// refused, nothing shared, on a node in another; for a plane that names none it is bound to the node's own.
func TestAGoldensShareIsBoundToTheStoreItsPlaneNames(t *testing.T) {
	t.Parallel()

	const store = "ceph:a/pool"

	newHost := func(t *testing.T, pinned string) (*Runner, *sharingSizer) {
		t.Helper()

		r, host := launchingRunner(t, nil)
		s := &sharingSizer{pinningSizer: &pinningSizer{familySizer: &familySizer{launchingHost: host, store: store},
			pinned: pinned}}
		r.provider = s

		return r, s
	}

	for name, c := range map[string]struct {
		pinned, store string
		shared        []bool
	}{
		"in its store":      {store, store, []bool{true}},
		"in another store":  {"ceph:b/pool", store, nil},
		"named by no plane": {store, "", []bool{true}},
	} {
		r, s := newHost(t, c.pinned)

		var out nodeapi.WorkspaceResult

		err := r.goldenShare(t.Context(), nodeapi.WorkspaceCommand{Snapshot: "gold-1",
			Golden: &nodeapi.SnapshotEvidence{}, Store: c.store}, &out)
		if (err == nil) != (c.shared != nil) || !slices.Equal(s.sharedBound, c.shared) {
			t.Errorf("%s: the share answered %v, shared bound %v; want %v", name, err, s.sharedBound, c.shared)
		}
	}
}

// fingerprintingSizer is a pinningSizer that fingerprints its host, recording whether each ran bound.
type fingerprintingSizer struct {
	*pinningSizer

	asked []bool
}

func (s *fingerprintingSizer) Fingerprint(ctx context.Context, _ string) (string, error) {
	s.asked = append(s.asked, ctx.Value(pinMark{}) != nil)

	return "sha256:fp", nil
}

func (s *fingerprintingSizer) GoldenFingerprint(ctx context.Context, _ string, _ provider.SnapshotEvidence) (string,
	error,
) {
	s.asked = append(s.asked, ctx.Value(pinMark{}) != nil)

	return "sha256:golden", nil
}

func (s *fingerprintingSizer) FetchGolden(ctx context.Context, _ string, _ provider.SnapshotEvidence) error {
	s.asked = append(s.asked, ctx.Value(pinMark{}) != nil)

	return nil
}

// A FINGERPRINT, OF AN IMAGE OR OF A GOLDEN, AND A FETCH ARE ANSWERED OF THE STORE THEIR PLANE NAMES (#2397), bound to
// it, and refused on a node in another, nothing read; for a plane that names none they are bound to the node's own.
func TestAFingerprintAndAFetchAreBoundToTheStoreTheirPlaneNames(t *testing.T) {
	t.Parallel()

	const store = "ceph:a/pool"

	for name, c := range map[string]struct {
		pinned, store string
		asked         []bool
	}{
		"in its store":      {store, store, []bool{true}},
		"in another store":  {"ceph:b/pool", store, nil},
		"named by no plane": {store, "", []bool{true}},
	} {
		image := nodeapi.WorkspaceCommand{Image: "golden", Store: c.store}
		golden := nodeapi.WorkspaceCommand{Snapshot: "gold-1", Golden: &nodeapi.SnapshotEvidence{}, Store: c.store}

		for command, run := range map[string]func(*Runner, *nodeapi.WorkspaceResult) error{
			"an image's fingerprint": func(r *Runner, out *nodeapi.WorkspaceResult) error {
				return r.fingerprint(t.Context(), image, out)
			},
			"a golden's fingerprint": func(r *Runner, out *nodeapi.WorkspaceResult) error {
				return r.fingerprint(t.Context(), golden, out)
			},
			"a fetch": func(r *Runner, out *nodeapi.WorkspaceResult) error {
				return r.goldenFetch(t.Context(), golden, out)
			},
		} {
			r, host := launchingRunner(t, nil)
			s := &fingerprintingSizer{pinningSizer: &pinningSizer{
				familySizer: &familySizer{launchingHost: host, store: store}, pinned: c.pinned}}
			r.provider = s

			var out nodeapi.WorkspaceResult

			err := run(r, &out)
			if (err == nil) != (c.asked != nil) || !slices.Equal(s.asked, c.asked) {
				t.Errorf("%s, %s: answered %v, asked bound %v; want %v", command, name, err, s.asked, c.asked)
			}
		}
	}
}

// buildingHost is a host on store, which binds an operation to it, refuses one expecting another and fails with
// pinErr where it cannot be read, and records whether each launch ran bound.
type buildingHost struct {
	*fakeProvider

	store  string
	pinErr error
	bound  []bool
}

func (h *buildingHost) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	if h.pinErr != nil {
		return ctx, "", h.pinErr
	}

	if expected != "" && expected != h.store {
		return ctx, "", elsewhere{}
	}

	return context.WithValue(ctx, pinMark{}, true), h.store, nil
}

func (h *buildingHost) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	h.bound = append(h.bound, ctx.Value(pinMark{}) != nil)

	return h.fakeProvider.Launch(ctx, spec)
}

// A GOLDEN'S BUILD HOLDING NO ROOT BOOTS FROM THE STORE IT WAS PLACED IN OR NOT AT ALL (#2397): bound to it and
// expecting it, refused for good by a node on another cluster, and asked again of one that cannot read its own,
// nothing launched by either.
func TestAnUnheldBuildBootsFromTheStoreItWasPlacedIn(t *testing.T) {
	t.Parallel()

	const store = "ceph:a/pool"

	for name, c := range map[string]struct {
		on                  string
		pinErr              error
		boots, notAttempted bool
	}{
		"in its store":     {store, nil, true, false},
		"in another store": {"ceph:b/pool", nil, false, false},
		"unreadable":       {store, errors.New("mon dump timed out"), false, true},
	} {
		host := &buildingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
			live: map[string]*provider.Instance{}}, store: c.on, pinErr: c.pinErr}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		cmd := aBuild()
		cmd.Store = store

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)

		if c.boots {
			if !res.OK || !slices.Equal(host.bound, []bool{true}) || host.launched[0].ExpectedStore != store {
				t.Errorf("%s: the build answered %s, launched bound %v; want one launch bound to its store", name,
					res.Error, host.bound)
			}

			continue
		}

		if res.OK || len(host.bound) != 0 || !res.Workspace.NothingStarted ||
			res.Workspace.NotAttempted != c.notAttempted {
			t.Errorf("%s: the build answered %+v having launched %d; want nothing started, not attempted %t", name,
				res.Workspace, len(host.bound), c.notAttempted)
		}
	}
}

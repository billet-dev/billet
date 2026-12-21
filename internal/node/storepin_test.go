package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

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
// refused, nothing shared, on a node in another; a plane that names none is answered as before, unbound.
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
		"named by no plane": {store, "", []bool{false}},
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

// A FINGERPRINT IS ANSWERED OF THE STORE ITS PLANE NAMES (#2397), bound to it, and refused on a node in another,
// nothing read; a plane that names none is answered as before.
func TestAFingerprintIsBoundToTheStoreItsPlaneNames(t *testing.T) {
	t.Parallel()

	const store = "ceph:a/pool"

	for name, c := range map[string]struct {
		pinned, store string
		asked         []bool
	}{
		"in its store":      {store, store, []bool{true}},
		"in another store":  {"ceph:b/pool", store, nil},
		"named by no plane": {store, "", []bool{false}},
	} {
		r, host := launchingRunner(t, nil)
		s := &fingerprintingSizer{pinningSizer: &pinningSizer{
			familySizer: &familySizer{launchingHost: host, store: store}, pinned: c.pinned}}
		r.provider = s

		var out nodeapi.WorkspaceResult

		err := r.fingerprint(t.Context(), nodeapi.WorkspaceCommand{Image: "golden", Store: c.store}, &out)
		if (err == nil) != (c.asked != nil) || !slices.Equal(s.asked, c.asked) {
			t.Errorf("%s: the fingerprint answered %v, asked bound %v; want %v", name, err, s.asked, c.asked)
		}
	}
}

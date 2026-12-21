package workspacectl

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// poolWire is one host over a pool of images, each with its snapshots, answering the family's listing and reclaim and a
// lost root's discard by the rules the store's own code holds (ceph's GoldenDisks, reclaimLocked and DiscardLostRoot,
// each tested there): a listing names golden- disks alone, a reclaim refuses beside its builder's root, and a lost
// root holding a snapshot not named is refused.
type poolWire struct {
	mu     sync.Mutex
	target nodeplane.WorkspaceTarget
	pool   map[string][]string
}

func (w *poolWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	return w.target, name == w.target.Node
}

func (w *poolWire) WorkspaceCommand(_ context.Context, _ string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
	_ nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	res := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}

	switch kind {
	case nodeapi.CommandGoldenDisks:
		res.Workspace.Listed = true

		for name := range w.pool {
			if b, ok := strings.CutPrefix(name, "golden-"); ok {
				res.Workspace.Disks = append(res.Workspace.Disks,
					nodeapi.GoldenDisk{Builder: b, Deployment: netDeployment, Bytes: 8 << 30})
			}
		}
	case nodeapi.CommandGoldenReclaim:
		for _, b := range body.Builders {
			if _, root := w.pool["billet-"+b]; root && w.pool["golden-"+b] != nil {
				return nodeapi.CommandResult{Error: "the builder's root disk is in the pool", Workspace: res.Workspace}, "", nil
			}

			delete(w.pool, "golden-"+b)
			res.Workspace.Reclaimed = append(res.Workspace.Reclaimed, b)
		}
	case nodeapi.CommandLostRootDiscard:
		if slices.ContainsFunc(w.pool["billet-"+body.Compute], func(s string) bool {
			return !slices.Contains(body.Generations, s)
		}) {
			return nodeapi.CommandResult{Error: "holds a snapshot nothing named"}, "", nil
		}

		delete(w.pool, "billet-"+body.Compute)
	}

	return res, "", nil
}

// A BUILDER'S HOST LOST AROUND ITS CAPTURE, THE FAMILY'S RECLAIM AND THE LOST ROOT'S DISCARD BOTH RUNNING, IN EITHER
// ORDER (#2336, #516 stage 4b): a published golden's disk survives every time; a root lost before its capture goes, one
// lost during it stays for a person; and a failed golden's charge ends only once its own disk is out of the store.
func TestALostBuildersRootAndItsFamilyNeverTakeEachOthersDisk(t *testing.T) {
	t.Parallel()

	const snap = "g20261221000000"

	for _, tc := range []struct {
		name      string
		published bool
		// left is what the builder's host left in the pool, by prefix, and want what stays.
		left, want map[string][]string
	}{
		{name: "before its capture", left: map[string][]string{"billet-": {}}, want: map[string][]string{}},
		{name: "during it, its snapshot taken", left: map[string][]string{"billet-": {snap}},
			want: map[string][]string{"billet-": {snap}}},
		{name: "after it, its evidence never recorded", left: map[string][]string{"golden-": {snap}},
			want: map[string][]string{}},
		{name: "after it, published", published: true, left: map[string][]string{"golden-": {snap}},
			want: map[string][]string{"golden-": {snap}}},
	} {
		for order, rootFirst := range map[string]bool{"the root's pass first": true, "the family's first": false} {
			t.Run(tc.name+", "+order, func(t *testing.T) {
				t.Parallel()

				ctx := t.Context()

				db, err := state.Open(ctx, ledgertest.Dir(t))
				if err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { _ = db.Close() })

				a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
				if err != nil {
					t.Fatal(err)
				}

				registerAt(t, a, netHost, nodeapi.Version)

				g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{Scope: "acme/app", RepositoryID: 7777,
					Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})
				if err != nil {
					t.Fatal(err)
				}

				epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, netHolder)
				if err == nil {
					epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch)
				}

				if err == nil && tc.published {
					err = a.RecordGoldenEvidence(ctx, b.ID, epoch, netHolder, netDeployment, workspace.GoldenEvidence{
						Deployment: netDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@" + snap,
						Fingerprint: "sha256:f", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m"})
				}

				if err != nil {
					t.Fatal(err)
				}

				if _, err := a.Decommission(ctx, alloc.DecommissionRequest{Node: netHost, Actor: "ops", Force: true}); err != nil {
					t.Fatal(err)
				}

				if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofOperatorForced, "ops"); err != nil {
					t.Fatal(err)
				}

				if tc.published {
					if err := a.PublishGolden(ctx, g.ID); err != nil {
						t.Fatal(err)
					}
				}

				wire := &poolWire{pool: map[string][]string{}, target: nodeplane.WorkspaceTarget{Node: "host-other",
					Incarnation: netHolder, LedgerEpoch: registerAt(t, a, "host-other", nodeapi.Version), Wire: nodeapi.Version}}
				for prefix, snaps := range tc.left {
					wire.pool[prefix+b.ID] = snaps
				}

				c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
					slog.New(slog.DiscardHandler))
				if err != nil {
					t.Fatal(err)
				}

				passes := []func(context.Context) error{c.reclaimSweep, c.discardLostRoots}
				if rootFirst {
					slices.Reverse(passes)
				}

				for round := range 3 {
					_, listed := wire.pool["golden-"+b.ID]

					for _, pass := range passes {
						if err := pass(ctx); err != nil {
							t.Fatalf("round %d: %v", round, err)
						}
					}

					charges, err := a.WorkspaceStorageCharges(ctx)
					if err != nil {
						t.Fatal(err)
					}

					// CHARGED WHILE ITS DISK WAS LISTED, AND ONLY THEN.
					if (charges.GoldensCharged != 0) != listed {
						t.Errorf("round %d: the goldens are charged %d with the golden's disk listed: %t", round,
							charges.GoldensCharged, listed)
					}
				}

				want := map[string][]string{}
				for prefix, snaps := range tc.want {
					want[prefix+b.ID] = snaps
				}

				if len(wire.pool) != len(want) {
					t.Errorf("the pool holds %v, want %v", wire.pool, want)
				}

				for name, snaps := range want {
					if got, ok := wire.pool[name]; !ok || !slices.Equal(got, snaps) {
						t.Errorf("%s is %v (%t), want it kept with %v", name, got, ok, snaps)
					}
				}
			})
		}
	}
}

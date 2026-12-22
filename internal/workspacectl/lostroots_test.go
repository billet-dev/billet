package workspacectl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// poolWire is one host over a pool of images, each with its snapshots, answering the family's listing and reclaim and a
// lost root's discard by the rules the store's own code holds (ceph's GoldenDisks and DiscardLostRoot, each tested
// there): a listing names golden- disks alone, and a lost root holding a snapshot not named is refused.
type poolWire struct {
	mu     sync.Mutex
	target nodeplane.WorkspaceTarget
	pool   map[string][]string
	// far is a second host, none when it has no name. silent loses the answers of the hosts it names about a lost root,
	// and untaken leaves those asks untaken until they are given up on, which the plane answers with no error. asked is
	// the host of every such ask, and unbounded counts those with no bound of their own.
	far       nodeplane.WorkspaceTarget
	silent    map[string]bool
	untaken   bool
	asked     []string
	unbounded int
}

func (w *poolWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	if name != "" && name == w.far.Node {
		return w.far, true
	}

	return w.target, name == w.target.Node
}

func (w *poolWire) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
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
			delete(w.pool, "golden-"+b)
			res.Workspace.Reclaimed = append(res.Workspace.Reclaimed, b)
		}
	case nodeapi.CommandLostRootDiscard:
		w.asked = append(w.asked, node)

		if by, ok := ctx.Deadline(); !ok || time.Until(by) > lostRootTimeout {
			w.unbounded++
		}

		if w.untaken {
			<-ctx.Done()

			return nodeapi.CommandResult{Error: "no node process took the command",
				Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}, "", nil
		}

		if w.silent[node] {
			return nodeapi.CommandResult{}, "", errors.New("the answer was not heard in time")
		}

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

// WHETHER A LOST ROOT MAY BE ASKED FOR NOW (#2336): a held one only for a recovery this process found refused by nothing,
// at the epoch it found it at, which a controller that restarted has not; and none sooner than its pace.
func TestALostRootIsDueOnlyOnceNothingHoldsIt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }

	for _, tc := range []struct {
		name string
		root alloc.LostRoot
		// admitted is the epoch this process admitted the recovery at, none for one that restarted.
		admitted int64
		want     bool
	}{
		{name: "never asked for", want: true},
		{name: "held", root: alloc.LostRoot{Held: true}},
		{name: "held, a recovery this process never checked", root: alloc.LostRoot{Held: true, Recovering: true, WorkspaceEpoch: 7}},
		{name: "held, one it checked at another epoch", root: alloc.LostRoot{Held: true, Recovering: true, WorkspaceEpoch: 7}, admitted: 6},
		{name: "held, one it checked", root: alloc.LostRoot{Held: true, Recovering: true, WorkspaceEpoch: 7}, admitted: 7, want: true},
		{name: "held, checked, no recovery asked now", root: alloc.LostRoot{Held: true, WorkspaceEpoch: 7}, admitted: 7},
		{name: "asked just under its pace ago", root: alloc.LostRoot{AskedAt: ago(10*time.Minute - time.Second)}},
		{name: "asked its pace ago", root: alloc.LostRoot{AskedAt: ago(10 * time.Minute)}, want: true},
		{name: "asked at a time still to come", root: alloc.LostRoot{AskedAt: ago(-time.Hour)}, want: true},
	} {
		c := &Controller{now: func() time.Time { return now }}
		tc.root.Workspace = "w1"

		if tc.admitted != 0 {
			c.noteRecoveryAdmitted(workspace.Workspace{ID: "w1", Epoch: tc.admitted})
		}

		if got := c.lostRootDue(&tc.root); got != tc.want {
			t.Errorf("%s: due %t, want %t", tc.name, got, tc.want)
		}
	}
}

// THE STORE'S HOSTS ARE ASKED IN TURN (#2336), so one that cannot answer never keeps another from being asked.
func TestALostRootsStoresHostsAreAskedInTurn(t *testing.T) {
	t.Parallel()

	nodes := []string{"a", "b", "c"}
	for last, want := range map[string]string{"": "a", "a": "b", "b": "c", "c": "a", "bb": "c", "gone": "a"} {
		if got := lostRootHost(nodes, last); got != want {
			t.Errorf("after %q the host asked is %s, want %s", last, got, want)
		}
	}
}

// owedLostRoots is a controller over a ledger owing n lost roots in a store of two hosts, netHost and netHost+"-far".
func owedLostRoots(t *testing.T, n int) (*Controller, *alloc.Allocator, *poolWire) {
	t.Helper()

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

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		for i := range n {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO workspace_computes
				(id, kind, node, provider, store_id, vcpu, memory, phase, gone_proof, created_at)
				VALUES ('%032d', 'browser_session', 'n', 'firecracker', '%s', 1, 1, 'gone', 'operator_forced', 't')`, i, netStore)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	target := func(node string) nodeplane.WorkspaceTarget {
		return nodeplane.WorkspaceTarget{Node: node, Incarnation: netHolder, LedgerEpoch: registerAt(t, a, node, nodeapi.Version),
			Wire: nodeapi.Version}
	}

	wire := &poolWire{silent: map[string]bool{}, pool: map[string][]string{}, target: target(netHost), far: target(netHost + "-far")}

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	return c, a, wire
}

// A PASS ASKS FOR A FEW AND ENDS AT SILENCE (#2336): the host that gave no answer is then left alone, the store's other
// asked in its place, and the root it was asked for goes to the other in its turn too, each ask bounded.
func TestAPassAsksForAFewLostRootsAndStopsAtSilence(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	near, far := netHost, netHost+"-far"
	c, a, wire := owedLostRoots(t, lostRootsAPass+2)
	wire.silent[near] = true

	owed := func() []alloc.LostRoot {
		t.Helper()

		roots, err := a.LostRoots(ctx)
		if err != nil {
			t.Fatal(err)
		}

		return roots
	}

	if err := c.discardLostRoots(ctx); err == nil || !slices.Equal(wire.asked, []string{near}) {
		t.Errorf("a pass whose first ask got no answer = %v after asking %v, want its failure and one", err, wire.asked)
	}

	if roots := owed(); len(roots) != lostRootsAPass+2 ||
		!strings.Contains(roots[len(roots)-1].Detail, "answer could not be told") {
		t.Errorf("after silence the ledger owes %+v, want every root and the one asked for last, saying so", roots)
	}

	// FIVE ARE DUE: a pass asks the other host for four, the next for the fifth, and the one after for none, the sixth
	// asked for too lately.
	want := []string{near}
	for pass, n := range []int{lostRootsAPass, 1, 0} {
		for range n {
			want = append(want, far)
		}

		if err := c.discardLostRoots(ctx); err != nil || !slices.Equal(wire.asked, want) {
			t.Errorf("pass %d brought the asks to %v (%v), want %v", pass, wire.asked, err, want)
		}
	}

	// BOTH ANSWER NOW, and the turn is the other's.
	wire.silent[near] = false
	later := time.Now().Add(lostRootEvery)
	c.now = func() time.Time { return later.Add(time.Minute) }

	if err := c.discardLostRoots(ctx); err != nil || len(owed()) != 0 || !slices.Equal(wire.asked, append(want, far)) {
		t.Errorf("once its pace allowed it the sixth left %+v after asking %v (%v), want it discarded by %s", owed(),
			wire.asked, err, far)
	}

	if wire.unbounded != 0 {
		t.Errorf("%d asks had no bound of their own", wire.unbounded)
	}
}

// WHERE NO HOST OF THE STORE ANSWERS, EACH IS LEFT ALONE FOR ITS PACE (#2336), however many roots are owed: a pass then asks
// nothing and holds nothing up.
func TestAStoreNobodyAnswersForHoldsUpNoPass(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c, _, wire := owedLostRoots(t, lostRootsAPass+2)
	wire.silent[netHost], wire.silent[netHost+"-far"] = true, true

	for range 2 {
		if err := c.discardLostRoots(ctx); err == nil {
			t.Error("a pass whose ask got no answer said nothing of it")
		}
	}

	if err := c.discardLostRoots(ctx); err != nil || len(wire.asked) != 2 {
		t.Errorf("with every host silent a pass brought the asks to %v (%v), want none more", wire.asked, err)
	}

	later := time.Now().Add(lostRootEvery + time.Minute)
	c.now = func() time.Time { return later }

	if err := c.discardLostRoots(ctx); err == nil || len(wire.asked) != 3 {
		t.Errorf("once their pace allowed it the asks are %v (%v), want one more", wire.asked, err)
	}
}

// AN ASK NO PROCESS OF THE HOST TOOK IN TIME IS SILENCE (#2336), though the plane answers it with no error.
func TestALostRootsAskNobodyTookIsSilence(t *testing.T) {
	t.Parallel()

	c, _, wire := owedLostRoots(t, 2)
	wire.untaken = true

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	if err := c.discardLostRoots(ctx); err == nil || len(wire.asked) != 1 || !c.lostRootSilent(netHost) {
		t.Errorf("a pass whose ask nobody took = %v after asking %v, want it ended and the host left alone", err, wire.asked)
	}
}

// A RECOVERY'S ADMISSION IS ITS LAST CHECK'S (#2336): one a later pass could not make again stands for nothing, unless its
// suspensions were given up already.
func TestARecoverysAdmissionIsItsLastChecks(t *testing.T) {
	t.Parallel()

	c, _, _ := owedLostRoots(t, 0)
	ws := workspace.Workspace{ID: "w1", Epoch: 7}

	unread, cancel := context.WithCancel(t.Context())
	cancel()

	for _, discarded := range []bool{false, true} {
		c.noteRecoveryAdmitted(ws)

		if discarded {
			c.noteRecoveryDiscarded(ws)
		}

		if err := c.recover(unread, ws); err == nil {
			t.Fatal("a recovery whose ledger could not be read went on")
		}

		if got := c.recoveryAdmitted(ws.ID, ws.Epoch); got != discarded {
			t.Errorf("with its suspensions given up %t, an unread check left the recovery admitted %t", discarded, got)
		}
	}
}

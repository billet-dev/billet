package app

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

const lostRootHost = "ctl-other"

// lostMidSuspend is a workspace whose host was lost while it suspended it, decommissioned, and its VMM asserted gone,
// with another host of its store in contact at wire: its root, still in the store, carries the suspension.
func lostMidSuspend(t *testing.T, wire int) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, workspace.Workspace) {
	t.Helper()

	ctl, a, w, _, ws := lostMidSuspendOnLedger(t, wire)

	return ctl, a, w, ws
}

// lostMidSuspendOnLedger is lostMidSuspend, and the ledger's handle.
func lostMidSuspendOnLedger(t *testing.T, wire int) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire,
	*state.DB, workspace.Workspace,
) {
	t.Helper()

	ctx := t.Context()
	ctl, a, w, db, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}})
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)
	atAgentWire(t, a, w, nodeapi.Version)

	w.mu.Lock()
	w.suspendLost = true
	w.mu.Unlock()

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 1)

	if gens, err := a.Generations(ctx, ws.ID); err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationWriting {
		t.Fatalf("the suspend whose answer was lost left %+v (%v), want one generation writing", gens, err)
	}

	loseCurrentHost(t, a, w, ws.ID, wire)

	return ctl, a, w, db, ws
}

// lostMidResumeOnLedger is a workspace suspended whole and resumed, its host lost before the resume answered: the
// suspension is claimed, never run as far as anybody knows, and the lost root, a clone of it, carries it.
func lostMidResumeOnLedger(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *state.DB,
	workspace.Workspace,
) {
	t.Helper()

	ctx := t.Context()
	ctl, a, w, db, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}})
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)
	atAgentWire(t, a, w, nodeapi.Version)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	w.mu.Lock()
	w.loseResume = true
	w.mu.Unlock()

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	passes(t, ctl, 1)
	loseCurrentHost(t, a, w, ws.ID, nodeapi.Version)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery {
		t.Fatalf("the workspace is %s (%v), want it to need recovery", got.State, err)
	}

	if gens, err := a.Generations(ctx, ws.ID); err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationClaimed {
		t.Fatalf("the lost resume left %+v (%v), want one generation claimed", gens, err)
	}

	return ctl, a, w, db, got
}

// loseCurrentHost loses the host of the workspace id's VMM, decommissioned and the VMM asserted gone, with another host
// of its store in contact at wire and the root still in the store.
func loseCurrentHost(t *testing.T, a *alloc.Allocator, w *scriptedWire, id string, wire int) {
	t.Helper()

	ctx := t.Context()

	if _, err := a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: lostRootHost, GoldenStore: ctlStore, Provider: config.ProviderFirecracker, VCPU: 16,
		Memory: 64 * config.GiB, WireMin: nodeapi.MinVersion, WireMax: wire, WireVersion: wire, RunsWorkspaces: true,
		BuildsGoldens: true, SuspendsWorkspaces: true,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	w.mu.Lock()
	w.others, w.offline, w.rootCarries = []string{lostRootHost}, map[string]bool{ctlNode: true}, true
	w.wires[lostRootHost] = wire
	w.mu.Unlock()

	if _, err := a.Decommission(ctx, alloc.DecommissionRequest{Node: ctlNode, Actor: "ops", Force: true}); err != nil {
		t.Fatalf("Decommission: %v", err)
	}

	ws, err := a.Workspace(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofOperatorForced, "ops"); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}
}

// lostRootAsks is every ask to discard a lost root, and the hosts asked.
func (w *scriptedWire) lostRootAsks() ([]nodeapi.WorkspaceCommand, []string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	var (
		asks []nodeapi.WorkspaceCommand
		to   []string
	)

	for i := range w.asked {
		if w.asked[i].Kind == nodeapi.CommandLostRootDiscard {
			asks, to = append(asks, *w.asked[i].Workspace), append(to, w.to[i])
		}
	}

	return asks, to
}

// A HOST LOST MID-SUSPEND, ITS WORKSPACE THEN DESTROYED, FINISHES (#2336): the suspension's discard is refused while
// the lost root carries it, so the destroy waits for that root, which goes on the destroy's decision and not on its
// end. Before anybody decides anything the root is asked of nobody.
func TestADestroyAfterAHostLostMidSuspendFinishes(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, w, ws := lostMidSuspend(t, nodeapi.Version)

	passes(t, ctl, 3)

	if asks, _ := w.lostRootAsks(); len(asks) != 0 {
		t.Fatalf("a root nobody had given up was asked for: %+v", asks)
	}

	if err := ctl.Request(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	if got := settleTo(t, ctl, ws.ID, a, workspace.StateDestroyed); got.State != workspace.StateDestroyed {
		t.Fatalf("the workspace is %s, want destroyed", got.State)
	}

	gens, err := a.Generations(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	asks, to := w.lostRootAsks()
	if len(asks) != 1 || to[0] != lostRootHost || asks[0].Compute != ws.CurrentCompute || asks[0].Store != ctlStore ||
		len(asks[0].Generations) != 1 || asks[0].Generations[0] != gens[0].ID {
		t.Errorf("the lost root was asked for as %+v of %v, want once of %s, naming its store and its suspension", asks, to,
			lostRootHost)
	}

	if roots, err := a.LostRoots(ctx); err != nil || len(roots) != 0 {
		t.Errorf("after its proof the ledger owes %+v (%v)", roots, err)
	}
}

// A RECOVERY REFUSED FOR HAVING NO GOLDEN GIVES NOTHING UP (#2336): neither the suspension nor the root that carries it
// is asked for; and one that waits for room alone gives the root up, its request still outstanding.
func TestARecoveryGivesUpALostRootOnlyOnceNothingRefusesIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, w, ws := lostMidSuspend(t, nodeapi.Version)

	if err := a.RetireGolden(ctx, ws.GoldenID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	passes(t, ctl, 3)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.Request != workspace.RequestNone || !strings.Contains(got.Recovery, "its recovery was refused") {
		t.Fatalf("a recovery with no golden is %s asking %q for %q (%v), want it refused", got.State, got.Request,
			got.Recovery, err)
	}

	if asks, _ := w.lostRootAsks(); len(asks) != 0 || w.count(nodeapi.CommandWorkspaceDiscard) != 0 {
		t.Errorf("a refused recovery asked for the lost root %+v and %d discards, want nothing given up", asks,
			w.count(nodeapi.CommandWorkspaceDiscard))
	}

	ctl, a, w, ws = lostMidSuspend(t, nodeapi.Version)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.Request != workspace.RequestRecover {
		t.Fatalf("the recovery is %s asking %q (%v), want it waiting for room", got.State, got.Request, err)
	}

	if asks, _ := w.lostRootAsks(); len(asks) != 1 {
		t.Errorf("a recovery waiting for room alone asked for the lost root %d times, want once", len(asks))
	}
}

// A LOST ROOT REFUSED IS SAID AND LEFT, NOT ASKED FOR ON EVERY PASS, AND NO HOST BELOW ITS WIRE IS ASKED (#2336).
func TestALostRootRefusedStaysOwedAndSaysWhy(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, w, ws := lostMidSuspend(t, nodeapi.Version)

	w.mu.Lock()
	w.lostRootWhy = "it is open by client.7"
	w.mu.Unlock()

	if err := ctl.Request(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 4)

	if asks, _ := w.lostRootAsks(); len(asks) != 1 {
		t.Errorf("a refused root was asked for %d times in four passes, want once until its pace allows another", len(asks))
	}

	if roots, err := a.LostRoots(ctx); err != nil || len(roots) != 1 || roots[0].Detail != "it is open by client.7" {
		t.Errorf("the ledger owes %+v (%v), want the root and why it is still there", roots, err)
	}

	ctl, a, w, ws = lostMidSuspend(t, nodeapi.VersionLostRootDiscard-1)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 3)

	asks, _ := w.lostRootAsks()
	if roots, err := a.LostRoots(ctx); err != nil || len(asks) != 0 || len(roots) != 1 ||
		!strings.Contains(roots[0].Detail, "no host of its store at wire 138 or newer") {
		t.Errorf("with only an older host the root was asked for %d times and is %+v (%v), want it owed and said", len(asks),
			roots, err)
	}
}

// A RECOVERY'S CHECKS ARE REMEMBERED BY THE PROCESS THAT MADE THEM ALONE (#2336): a controller that restarted, or took
// over, holds the root until the checks pass again. Its golden retired meanwhile, they do not, and nothing is given up.
func TestARestartedControllerChecksTheRecoveryAgain(t *testing.T) {
	t.Parallel()

	for name, retired := range map[string]bool{"the golden is still there": false, "the golden was retired": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, w, ws := lostMidSuspend(t, nodeapi.Version)

			w.mu.Lock()
			w.lostRootWhy = "it is open by client.7"
			w.mu.Unlock()

			if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
				t.Fatal(err)
			}

			// ADMITTED AND ASKED FOR ONCE, REFUSED BY THE STORE, so the root is still there; and held all along as
			// the ledger says it, which is what billet check reads.
			passes(t, ctl, 1)

			roots, err := a.LostRoots(ctx)
			if asks, _ := w.lostRootAsks(); len(asks) != 1 || err != nil || len(roots) != 1 || !roots[0].Held ||
				!roots[0].Recovering {
				t.Fatalf("after one pass the root was asked for %d times and is %+v (%v)", len(asks), roots, err)
			}

			if retired {
				if err := a.RetireGolden(ctx, ws.GoldenID); err != nil {
					t.Fatal(err)
				}
			}

			// PAST ITS PACE, so only the checks can hold it.
			next, err := workspacectl.New(a, w, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
				workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(grantedAccess{}),
				workspacectl.WithGenerationKeys(fixedGenerationKeys{}),
				workspacectl.WithClock(func() time.Time { return time.Now().Add(time.Hour) }))
			if err != nil {
				t.Fatal(err)
			}

			passes(t, next, 1)

			want := 2
			if retired {
				want = 1
			}

			if asks, _ := w.lostRootAsks(); len(asks) != want {
				t.Errorf("the restarted controller brought the asks to %d, want %d", len(asks), want)
			}
		})
	}
}

// A RECOVERY ITS BEGINNING WOULD REFUSE GIVES NOTHING UP (#2336): its golden is published and no host left can restore it,
// which only placing it finds, so that is asked before the root and the suspension go. The suspension is a whole one a
// resume claimed: one never finished is nothing to lose.
func TestARecoveryWithAStaleGoldenGivesNothingUp(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, w, db, ws := lostMidResumeOnLedger(t)

	g, err := a.Golden(ctx, ws.GoldenID)
	if err != nil {
		t.Fatal(err)
	}

	// THE HOST LEFT SAID ANOTHER FINGERPRINT, under the registration it holds now.
	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM node_fingerprints WHERE node = '`+lostRootHost+`'`); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `INSERT INTO node_fingerprints (node, image, fingerprint, node_epoch, observed_at)
			SELECT name, '`+g.FingerprintKey()+`', 'sha256:another', epoch, 't' FROM nodes WHERE name = '`+lostRootHost+`'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 3)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.Request != workspace.RequestNone || !strings.Contains(got.Recovery, "its recovery was refused") {
		t.Fatalf("a recovery from a stale golden is %s asking %q for %q (%v), want it refused", got.State, got.Request,
			got.Recovery, err)
	}

	if asks, _ := w.lostRootAsks(); len(asks) != 0 || w.count(nodeapi.CommandWorkspaceDiscard) != 0 {
		t.Errorf("a recovery its beginning refused asked for the lost root %+v and %d discards, want nothing given up", asks,
			w.count(nodeapi.CommandWorkspaceDiscard))
	}

	if gens, err := a.Generations(ctx, ws.ID); err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationClaimed {
		t.Errorf("after a refused recovery its suspension is %+v (%v), want it as it was", gens, err)
	}
}

// THE RECOVERY'S DEADLOCK (#2336): the suspension its recovery gives up is refused while the lost root carries it, so the
// root, which waits for the recovery's decision and not for that discard's end, goes between two asks for it.
func TestARecoveryAfterAHostLostMidResumeGivesUpWhatItsRootCarried(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, w, _, ws := lostMidResumeOnLedger(t)

	gens, err := a.Generations(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 3)

	var kinds []nodeapi.CommandKind

	w.mu.Lock()

	for i := range w.asked {
		if k := w.asked[i].Kind; k == nodeapi.CommandLostRootDiscard || k == nodeapi.CommandWorkspaceDiscard {
			kinds = append(kinds, k)
		}
	}

	w.mu.Unlock()

	if want := []nodeapi.CommandKind{nodeapi.CommandWorkspaceDiscard, nodeapi.CommandLostRootDiscard,
		nodeapi.CommandWorkspaceDiscard}; !slices.Equal(kinds, want) {
		t.Errorf("the recovery asked for %v, want the suspension refused, the root, then the suspension", kinds)
	}

	asks, to := w.lostRootAsks()
	if len(asks) != 1 || asks[0].Compute != gens[0].ClaimedBy || to[0] != lostRootHost ||
		!slices.Equal(asks[0].Generations, []string{gens[0].ID}) {
		t.Errorf("the lost root was asked for as %+v of %v, want %s once, naming %s", asks, to, gens[0].ClaimedBy, gens[0].ID)
	}
}

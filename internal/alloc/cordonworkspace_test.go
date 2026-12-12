package alloc

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// A CORDONED HOST IS STILL ASKED WHAT EMPTIES IT, AND NOTHING THAT ADDS TO IT (#1673): its
// owner's suspend of a workspace running there is recorded and begun, so the drain the cordon
// waits on can end without a removal; a fork, whose view is held on the source's host, is
// refused as a host that cannot say now, never as one that said it does not fork.
func TestACordonedHostTakesASuspendAndNoFork(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "source")

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	wire := max(ForksWireVersion, WorkspaceWireVersion, WorkspaceRecoveryWireVersion)
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.ForksWorkspaces, reg.SuspendsWorkspaces = true, true

	next, err := a.RegisterNode(ctx, reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RecordNodeFingerprint(ctx, wsHost, next, wsImage, wsFingerprint); err != nil {
		t.Fatal(err)
	}

	if err := a.CordonNode(ctx, wsHost, "ops@example"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}

	_, _, _, err = a.ForkWorkspace(ctx, ws.ID, "forked", "", "test", 0, octocatOnTest)
	if !errors.Is(err, ErrWorkspaceRefused) || errors.Is(err, ErrHostCannot) ||
		!strings.Contains(err.Error(), "is cordoned by its operator") {
		t.Fatalf("a fork of a workspace on a cordoned host = %v, want refused as a cordoned host", err)
	}

	// A CORDONED HOST THAT SAID IT DOES NOT SUSPEND IS STILL ErrHostCannot, never asked.
	reg.SuspendsWorkspaces = false
	if _, err := a.RegisterNode(ctx, reg); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); !errors.Is(err, ErrHostCannot) {
		t.Fatalf("a suspend on a cordoned host that does not suspend = %v, want ErrHostCannot", err)
	}

	reg.SuspendsWorkspaces = true
	if _, err := a.RegisterNode(ctx, reg); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("a suspend on a cordoned host = %v, want recorded", err)
	}

	asked := wsOf(t, a, ws.ID)
	if asked.Request != workspace.RequestSuspend {
		t.Fatalf("the recorded request is %q, want a suspend", asked.Request)
	}

	if _, err := a.BeginSuspend(ctx, ws.ID, asked.Epoch); err != nil {
		t.Fatalf("BeginSuspend on a cordoned host = %v, want begun", err)
	}

	// THE SUSPENSION ONLY THIS HOST RESUMES IS NAMED BY ITS DRAIN, so a host decommissioned
	// on a drained answer is not taken to hold nothing of it.
	held, err := a.NodeDrainState(ctx, wsHost)
	if err != nil {
		t.Fatal(err)
	}
	if len(held.Suspended) != 1 || held.Suspended[0] != ws.ID {
		t.Fatalf("the drain state names suspensions %v, want %s's", held.Suspended, ws.ID)
	}
}

// A CORDON IS THE ONLY REASON A SUSPEND IS TAKEN ON A HOST OUT OF PLACEMENT (#1673): a pool
// host whose release is asked for is out for the release too, and a suspend there would pin a
// generation to a host being handed back.
func TestACordonedHostWhoseReleaseIsAskedIsNoSuspendsHost(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	ctx := t.Context()
	node := joinedPoolNode(t, a)

	if err := a.CordonNode(ctx, node, "ops@example"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}

	cordoned := func() map[string]workspaceCaps {
		t.Helper()
		var out map[string]workspaceCaps
		if err := a.db.View(ctx, func(q querier) error {
			var err error
			out, err = readCordonedSuspendCaps(ctx, q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if _, ok := cordoned()[node]; !ok {
		t.Fatalf("a cordoned pool host with no release asked is not among the hosts a suspend may be asked of")
	}

	if _, err := a.RequestPoolRelease(ctx, "pa", "retire it"); err != nil {
		t.Fatalf("RequestPoolRelease: %v", err)
	}

	if _, ok := cordoned()[node]; ok {
		t.Errorf("a cordoned pool host whose release is asked is still asked a suspend")
	}
}

// A CORDONED POOL HOST IS NEVER IDLE FOR THE SHRINK (#1673), in the list the scaler reads or
// in the release's own re-read: an operator's cordon is no proposal to hand the host back.
func TestACordonedPoolHostIsNotIdleForTheShrink(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	ctx := t.Context()
	node := joinedPoolNode(t, a)

	if idle, err := a.PoolIdleHosts(ctx); err != nil || len(idle) != 1 {
		t.Fatalf("before the cordon: %+v, %v; want the host idle, or this proves nothing", idle, err)
	}

	if err := a.CordonNode(ctx, node, "ops@example"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}

	now = now.Add(time.Hour)
	if idle, err := a.PoolIdleHosts(ctx); err != nil || len(idle) != 0 {
		t.Errorf("a cordoned host is listed idle: %+v, %v", idle, err)
	}
	if err := a.ReleaseIdlePoolHost(ctx, "pa", now, 0, "idle past idle_after", PoolReady{}); !errors.Is(err,
		ErrPoolHostNotIdle) {
		t.Errorf("an idle release of a cordoned host = %v, want ErrPoolHostNotIdle", err)
	}
	if o := readOrder(t, a, "pa"); !o.ReleaseRequested.IsZero() {
		t.Error("the shrink asked for a cordoned host's release")
	}
}

// A RESUME PUTS A HOST BACK INTO PLACEMENT ONLY WHEN NOTHING ELSE KEEPS IT OUT (#1673): a pool
// host whose release is asked for stays out, as its next registration would keep it.
func TestAResumeLeavesAPoolHostWhoseReleaseIsAskedOutOfPlacement(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	ctx := t.Context()
	node := joinedPoolNode(t, a)

	drained := func() int64 {
		t.Helper()
		var out int64
		if err := a.db.View(ctx, func(q querier) error {
			return q.QueryRowContext(ctx, `SELECT drained FROM nodes WHERE name = $1`, node).Scan(&out)
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if err := a.CordonNode(ctx, node, "ops@example"); err != nil {
		t.Fatal(err)
	}
	if cleared, err := a.UncordonNode(ctx, node); err != nil || !cleared {
		t.Fatalf("UncordonNode: %v, %v", cleared, err)
	}
	if got := drained(); got != 0 {
		t.Fatalf("a resumed pool host with no release asked reads drained %d, want back in placement", got)
	}

	if err := a.CordonNode(ctx, node, "ops@example"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RequestPoolRelease(ctx, "pa", "retire it"); err != nil {
		t.Fatalf("RequestPoolRelease: %v", err)
	}
	if cleared, err := a.UncordonNode(ctx, node); err != nil || !cleared {
		t.Fatalf("UncordonNode: %v, %v", cleared, err)
	}
	if got := drained(); got != 1 {
		t.Errorf("a resumed pool host whose release is asked reads drained %d, want still out of placement", got)
	}
}

// A CORDONED HOST IS JUDGED ON ITS OWN WORD AS ANY IS (#1430): one running workspaces that says it does
// not suspend answers an outstanding suspend; one running none now holds it.
func TestACordonedHostAnswersASuspendOnlyOnItsOwnWord(t *testing.T) {
	for _, tc := range []struct {
		name     string
		runs     bool
		answered bool
	}{
		{"running workspaces, not suspending", true, true},
		{"running none now", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()

			a, epoch := newWorkspaceAllocator(t)
			keyed(t, a)
			ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "cordoned")

			if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
				t.Fatalf("RequestWorkspace suspend: %v", err)
			}

			if err := a.CordonNode(ctx, wsHost, "ops@example"); err != nil {
				t.Fatalf("CordonNode: %v", err)
			}

			reg := testRegistration(wsHost, config.ProviderFirecracker)
			reg.VCPU, reg.Memory = 8, 16*config.GiB
			reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
			reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = tc.runs, true, wsStore

			if _, err := a.RegisterNode(ctx, reg); err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			_, err := a.BeginSuspend(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch)
			if answered := errors.Is(err, ErrHostCannot); answered != tc.answered {
				t.Fatalf("BeginSuspend on a cordoned host = %v, want answered %t", err, tc.answered)
			}

			got := wsOf(t, a, ws.ID)
			if tc.answered && (got.Request != workspace.RequestNone || got.SuspendRefusal != workspace.SuspendHostCannot) {
				t.Fatalf("the suspend is request %q, refusal %q, want answered", got.Request, got.SuspendRefusal)
			}

			if !tc.answered && (got.Request != workspace.RequestSuspend || got.SuspendRefusal != "") {
				t.Fatalf("the suspend is request %q, refusal %q, want held", got.Request, got.SuspendRefusal)
			}
		})
	}
}

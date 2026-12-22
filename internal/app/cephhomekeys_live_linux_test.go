//go:build linux

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// liveKey is a key a live test gave: whose homes, whose home and for which compute.
type liveKey struct {
	homes   *CephFSHomes
	owner   agentauth.Owner
	compute string
}

// settleLiveKeys revokes every key and removes each one's home, asking again until each is proved absent or two
// minutes have passed, and fails the test naming what it leaves.
func settleLiveKeys(t *testing.T, keys []liveKey) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
	defer cancel()

	settle := func() error {
		var errs []error

		held := map[agentauth.Owner]bool{}

		for _, k := range keys {
			if err := k.homes.homes.Revoke(ctx, k.owner, k.compute); err != nil {
				held[k.owner] = true
				errs = append(errs, fmt.Errorf("revoke %s's key for %s: %w", k.owner, k.compute, err))
			}
		}

		// EACH HOME ON ITS OWN, and only once its own keys are revoked.
		for _, k := range keys {
			if held[k.owner] {
				continue
			}

			remover, ok := k.homes.homes.(homeRemoverClient)
			if !ok {
				return errors.New("the homes client removes nothing")
			}

			home, err := remover.State(ctx, k.owner)
			if err == nil && home.Incarnation != "" {
				err = remover.Remove(ctx, k.owner, home, liveCleanupRemoval, liveCephReady)
			}

			if err == nil {
				home, err = remover.State(ctx, k.owner)
			}

			if err != nil || home.Incarnation != "" {
				errs = append(errs, fmt.Errorf("subvolume %s: incarnation %q: %w", k.homes.homes.Name(k.owner),
					home.Incarnation, err))
			}
		}

		return errors.Join(errs...)
	}

	err := settle()
	for err != nil && ctx.Err() == nil {
		time.Sleep(5 * time.Second)

		err = settle()
	}

	if err != nil {
		t.Errorf("LEFT on the cluster: %v", err)
	}
}

// A KEY A RESTORED LEDGER FORGOT IS REVOKED ON A REAL CLUSTER, ITS SESSION EVICTED, AND NO OTHER KEY IS (#1279):
// the controller's own pass over the control plane's own CephFS homes. In one owner's home are the key of the
// workspace the controller started, recorded as every start's is, and one made with no record, whose session is held
// by ceph-fuse while the sweep runs. Beside it, in the same volume and group, a second deployment's home holds a key.
//
// After the pass the forgotten key is not listed and its session writes nothing more; the running workspace's key and
// the other deployment's are both listed still, and the check names the other's home and count. Its cluster, identity
// and variables are TestLiveACephFSHomeIsRemovedFromItsOperatorsCommand's:
//
//	BILLET_LIVE_CEPHFS_REMOVAL=1 BILLET_TEST_CEPHFS_CONF=... \
//	go test -count=1 -timeout=20m -run '^TestLiveAForgottenCephFSKeyIsRevoked$' -v ./internal/app
func TestLiveAForgottenCephFSKeyIsRevoked(t *testing.T) {
	if os.Getenv("BILLET_LIVE_CEPHFS_REMOVAL") != "1" {
		t.Skip("BILLET_LIVE_CEPHFS_REMOVAL is not 1; this test makes and removes homes on a real CephFS volume")
	}

	ctx, conf, fuseImage, cephCfg := liveCephSetup(t)

	// TWO DEPLOYMENTS MINTED FOR THIS RUN, over one volume and group.
	var deployments []string

	homesOf := func(which string) *CephFSHomes {
		t.Helper()

		deployment, err := state.DeploymentID(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := realsandbox.DropHomesMarkers(t, deployment); err != nil {
				t.Errorf("%v", err)
			}
		})

		deployments = append(deployments, deployment)

		homes, err := NewCephFSHomes(cephCfg, deployment)
		if err != nil {
			t.Fatalf("NewCephFSHomes: %v", err)
		}

		t.Cleanup(homes.Close)
		t.Logf("%s is deployment %s", which, deployment)

		return homes
	}

	mine, theirs := homesOf("this control plane"), homesOf("the other")

	remover, ok := mine.homes.(homeRemoverClient)
	if !ok {
		t.Fatal("the homes client removes nothing")
	}

	// THE CLEANUP'S OWN CAPS, before anything is made.
	if err := remover.RemovalAvailable(ctx); err != nil {
		t.Fatalf("the provisioning identity cannot remove a home (it needs ceph.ProvisioningCaps): %v", err)
	}

	owner, stranger := liveOwner(t), liveOwner(t)
	keys := []liveKey{{mine, owner, liveCephComputeOwner}, {theirs, stranger, liveCephComputeHeld}}

	// THE ONLY TWO HOMES THIS RUN REMOVES, named before either is made.
	t.Logf("HOMES OF THIS RUN in %s/%s: %s %s", cephCfg.FS, cephCfg.Group, mine.homes.Name(owner),
		theirs.homes.Name(stranger))

	t.Cleanup(func() { settleLiveKeys(t, keys) })

	clock := &tokenClock{t: time.Now()}
	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(mine))

	wire.mu.Lock()
	wire.homes = []string{config.HomesCephFS}
	wire.mu.Unlock()

	// THE OWNER'S WORKSPACE, STARTED BY THE CONTROLLER, its key recorded and then made.
	holdLiveHome(t, ctl, a, owner)

	// ITS COMPUTE IN THE CLEANUP before a pass can start it and make its key.
	open, err := a.OpenWorkspaceComputes(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("the open computes are %+v, %v, want the workspace's alone", open, err)
	}

	running := open[0].ID
	keys = append(keys, liveKey{mine, owner, running})

	passes(t, ctl, 3)

	if homes, err := a.ComputeHomes(ctx, running); err != nil || len(homes) != 1 {
		t.Fatalf("the start recorded %+v, %v, want its home's key", homes, err)
	}

	never := func(context.Context) error { return nil }

	forgotten, err := mine.homes.EnsureFenced(ctx, owner, liveCephComputeOwner, never)
	if err != nil {
		t.Fatalf("make the key no record names: %v", err)
	}

	// AS A DEPLOYMENT FROM BEFORE THERE WERE MARKERS WOULD, the one mine made taken away: neither is made again while
	// the group holds a home not proved its own.
	if _, err := theirs.homes.EnsureFenced(ctx, stranger, liveCephComputeHeld, never); !errors.Is(err,
		ceph.ErrAnotherDeployment) {
		t.Fatalf("the other deployment's give beside this one's marker: %v, want it refused", err)
	}

	if err := realsandbox.DropHomesMarkers(t, deployments...); err != nil {
		t.Fatal(err)
	}

	if _, err := theirs.homes.EnsureFenced(ctx, stranger, liveCephComputeHeld, never); err != nil {
		t.Fatalf("make the other deployment's key: %v", err)
	}

	listed := func(h *CephFSHomes, o agentauth.Owner) []string {
		t.Helper()

		got, err := h.HomeKeys(ctx, h.HomeName(nodeapi.HomeOwner{Org: o.Org, User: o.User}))
		if err != nil {
			t.Fatalf("HomeKeys: %v", err)
		}

		out := make([]string, 0, len(got.Keys))
		for _, k := range got.Keys {
			out = append(out, k.Compute)
		}

		slices.Sort(out)

		return out
	}

	both := []string{liveCephComputeOwner, running}
	slices.Sort(both)

	if got := listed(mine, owner); !slices.Equal(got, both) {
		t.Fatalf("before the sweep the home's keys are for %v, want %v", got, both)
	}

	var passErr, before, after error

	writes := func(root int) error {
		fd, err := unix.Openat(root, "held", unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return err
		}

		_, err = unix.Write(fd, []byte("x"))

		return errors.Join(err, unix.Fsync(fd), unix.Close(fd))
	}

	// THE RUNNING WORKSPACE'S OWN KEY, read before the sweep, its session held across it: nothing after gives it again.
	kept, err := mine.homes.EnsureFenced(ctx, owner, running, never)
	if err != nil {
		t.Fatalf("read the running workspace's key: %v", err)
	}

	var keptBefore, keptAfter, mounted error

	sweep := func(c context.Context, root int) error {
		before = writes(root)

		clock.advance(time.Hour + time.Minute)

		began := time.Now()
		passErr = ctl.Pass(ctx)
		t.Logf("MEASURED: the pass that swept and revoked took %s", time.Since(began).Round(time.Millisecond))

		after = writes(root)

		// THE SESSION'S BOUND IS NOT WHAT ENDED IT: past it the harness kills ceph-fuse, and a write then fails for
		// that.
		return c.Err()
	}

	keptMounted := throughCephHome(ctx, conf, fuseImage, kept, t.TempDir(), func(_ context.Context, root int) error {
		keptBefore = writes(root)
		mounted = throughCephHome(ctx, conf, fuseImage, forgotten, t.TempDir(), sweep)
		keptAfter = writes(root)

		return nil
	})
	if err := errors.Join(keptMounted, keptBefore, keptAfter); err != nil {
		t.Errorf("the running workspace's session across the sweep: %v", err)
	}

	// THE MOUNT'S OWN END MAY SAY THE EVICTION TOO, so it is reported and decides nothing.
	t.Logf("MEASURED: the held session's mount ended with: %v", mounted)

	if before != nil {
		t.Fatalf("the forgotten key's session could not write before the sweep, so its end proves nothing: %v", before)
	}

	if passErr != nil {
		t.Fatalf("Pass: %v", passErr)
	}

	if errors.Is(mounted, context.DeadlineExceeded) || errors.Is(mounted, context.Canceled) {
		t.Fatalf("the held session outlasted its bound, so what ended it is not known: %v", mounted)
	}

	// A CEPH-FUSE THAT DIED answers ENOTCONN; one evicted is there and refuses the write itself, with ESHUTDOWN
	// (measured 2026-12-22, Ceph 20.2.3).
	if !errors.Is(after, unix.ESHUTDOWN) {
		t.Errorf("after its key was revoked the held session's write answered %v, want its eviction's refusal", after)
	}

	t.Logf("MEASURED: after the sweep the held session's write answered: %v", after)

	if got := listed(mine, owner); !slices.Equal(got, []string{running}) {
		t.Errorf("after the sweep the home's keys are for %v, want the running workspace's alone", got)
	}

	// THE SAME KEY MOUNTS AFRESH, given again by nothing since.
	if err := throughCephHome(ctx, conf, fuseImage, kept, t.TempDir(), func(_ context.Context, root int) error {
		return writes(root)
	}); err != nil {
		t.Errorf("the running workspace's key after the sweep: %v", err)
	}

	if owed := keysOwed(t, a, liveCephComputeOwner); len(owed) != 0 {
		t.Errorf("the forgotten key is still owed at %v", owed)
	}

	if got := listed(theirs, stranger); !slices.Equal(got, []string{liveCephComputeHeld}) {
		t.Errorf("the other deployment's keys are for %v, want its one key kept", got)
	}

	report, err := reportHomeKeys(ctx, mine, a)
	want := UnprovedHome{Name: theirs.HomeName(nodeapi.HomeOwner{Org: stranger.Org, User: stranger.User}), Keys: 1}

	if err != nil || !slices.Contains(report.Unproved, want) || len(report.Forgotten)+len(report.Uncertain) != 0 {
		t.Errorf("the check reported %+v, %v, want %+v among the homes not proved ours", report, err, want)
	}

	if owed, err := a.OwedClosedComputeHomes(ctx); err != nil || slices.ContainsFunc(owed, func(h alloc.ComputeHome) bool {
		return h.Compute == liveCephComputeHeld
	}) {
		t.Errorf("the other deployment's key was recorded owed: %+v, %v", owed, err)
	}
}

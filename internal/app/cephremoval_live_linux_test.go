//go:build linux

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/state"
)

// The computes the live CephFS test's keys are named for, one an owner.
const (
	liveCephComputeOwner = "c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0"
	liveCephComputeHeld  = "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"
)

// liveCephReady is a removal's ready: a minute, asked now.
func liveCephReady(ctx context.Context) (context.Context, context.CancelFunc, error) {
	c, cancel := context.WithTimeout(ctx, time.Minute)

	return c, cancel, nil
}

// throughCephHome mounts home with its own key at a directory of its own under the host's temporary directory,
// with ceph-fuse in the foreground under this call's watch, and runs do on the mounted root's descriptor, proved
// the mount's by its device, never the directory under it.
//
// EVERYTHING THAT TOUCHES THE MOUNT runs in one session goroutine (waiting for it, opening and proving its root, the
// work, and closing the root), under a bound. One that outlasts it, or a ceph-fuse that ends under it, has ceph-fuse
// killed and the mount detached lazily before anything here touches the filesystem again, which fails what the
// session is blocked on; the session is joined before the mount is undone, and the mount is undone once, proved gone
// by its device before its directory, which no test removes recursively, is removed.
func throughCephHome(ctx context.Context, conf string, home agentauth.Home, keyringDir string,
	do func(ctx context.Context, root int) error,
) error {
	keyring := filepath.Join(keyringDir, "home.keyring")
	if err := os.WriteFile(keyring, []byte("[client."+home.Entity+"]\n\tkey = "+home.Key.Reveal()+"\n"),
		0o600); err != nil {
		return err
	}

	// NOT t.TempDir, whose removal is recursive and would walk a mount left attached.
	dir, err := os.MkdirTemp("", "billet-cephfs-home-")
	if err != nil {
		return err
	}

	var under unix.Stat_t
	if err := unix.Stat(dir, &under); err != nil {
		return errors.Join(err, os.Remove(dir))
	}

	// MOUNTED is the directory on another device than the one it was made on; a stat that fails (a mount whose
	// process is gone answers ENOTCONN) could not tell, and is undone as one mounted.
	mounted := func() (bool, error) {
		var st unix.Stat_t
		if err := unix.Stat(dir, &st); err != nil {
			return true, err
		}

		return st.Dev != under.Dev, nil
	}

	var out bytes.Buffer

	cmd := exec.Command("ceph-fuse", "-f", "--conf", conf, "--id", home.Entity, "--keyring", keyring, //nolint:noctx // its end is this call's to judge: killed, then detached
		"--client_fs", home.FS, "-r", home.Path, dir)
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second

	if err := cmd.Start(); err != nil {
		return errors.Join(err, os.Remove(dir))
	}

	exited := make(chan error, 1)

	go func() { exited <- cmd.Wait() }()

	waited := false

	// awaitExit takes ceph-fuse's end within d, false where it has not ended.
	awaitExit := func(d time.Duration) bool {
		if waited {
			return true
		}

		select {
		case <-exited:
			waited = true
		case <-time.After(d):
		}

		return waited
	}

	// abandon kills ceph-fuse and detaches the mount lazily, touching nothing of the filesystem, so whatever the
	// session is blocked on fails.
	abandon := func() error {
		var errs []error

		if !waited {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				errs = append(errs, fmt.Errorf("kill ceph-fuse: %w", err))
			}
		}

		detachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()

		if o, err := exec.CommandContext(detachCtx, "fusermount", "-uz", dir).CombinedOutput(); err != nil {
			errs = append(errs, fmt.Errorf("fusermount -uz: %w: %s", err, strings.TrimSpace(string(o))))
		}

		if !awaitExit(15 * time.Second) {
			errs = append(errs, errors.New("ceph-fuse did not exit once killed"))
		}

		return errors.Join(errs...)
	}

	// undo unmounts and removes the directory, once the session has ended: the mount asked to go, ceph-fuse's end
	// taken (killed if it does not end), and the directory removed only once it is no mount.
	undo := func() error {
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()

		var errs []error

		for _, args := range [][]string{{"-u", dir}, {"-uz", dir}} {
			// A MOUNT THAT CANNOT BE STATTED is undone as one there.
			if m, mErr := mounted(); mErr == nil && !m {
				break
			}

			if o, err := exec.CommandContext(undoCtx, "fusermount", args...).CombinedOutput(); err != nil {
				errs = append(errs, fmt.Errorf("fusermount %v: %w: %s", args, err, strings.TrimSpace(string(o))))
			}
		}

		if !awaitExit(15 * time.Second) {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				errs = append(errs, fmt.Errorf("kill ceph-fuse: %w", err))
			}

			if !awaitExit(15 * time.Second) {
				errs = append(errs, errors.New("ceph-fuse did not exit once killed"))
			}
		}

		if m, err := mounted(); m {
			return errors.Join(append(errs, fmt.Errorf("LEFT: %s is still mounted; unmount it by hand", dir), err)...)
		}

		return errors.Join(append(errs, os.Remove(dir))...)
	}

	sessionCtx, cancelSession := context.WithTimeout(ctx, 3*time.Minute)
	defer cancelSession()

	session := make(chan error, 1)

	go func() {
		session <- func() error {
			// THE MOUNT, within a minute.
			for deadline := time.Now().Add(time.Minute); ; {
				if m, err := mounted(); err == nil && m {
					break
				}

				if time.Now().After(deadline) || sessionCtx.Err() != nil {
					return errors.New("ceph-fuse did not mount within a minute")
				}

				time.Sleep(200 * time.Millisecond)
			}

			root, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}

			var st unix.Stat_t
			if err := unix.Fstat(root, &st); err != nil || st.Dev == under.Dev {
				return errors.Join(errors.New("the root opened is not the mount's"), err, unix.Close(root))
			}

			// THE DESCRIPTOR IS THE SESSION'S, closed before it answers.
			return errors.Join(do(sessionCtx, root), unix.Close(root))
		}()
	}()

	select {
	case err := <-session:
		return errors.Join(err, undo())
	case exitErr := <-exited:
		waited = true

		// CEPH-FUSE ENDED UNDER THE SESSION: what it is blocked on fails once the mount is detached.
		detachErr := abandon()

		select {
		case sErr := <-session:
			return errors.Join(fmt.Errorf("ceph-fuse ended: %w: %s", exitErr, strings.TrimSpace(out.String())), sErr,
				detachErr, undo())
		case <-time.After(30 * time.Second):
			return errors.Join(errors.New("LEFT: the work on the home did not end once ceph-fuse ended"), detachErr)
		}
	case <-sessionCtx.Done():
		detachErr := abandon()

		select {
		case sErr := <-session:
			return errors.Join(errors.New("the work on the home outlasted its bound"), sErr, detachErr, undo())
		case <-time.After(30 * time.Second):
			return errors.Join(errors.New("LEFT: the work on the home did not end once its mount was detached"),
				detachErr)
		}
	}
}

// A FILLED CEPHFS HOME IS REMOVED FROM ITS OPERATOR'S COMMAND, AND ONE A WORKSPACE HOLDS IS NOT (#1465), against a
// real CephFS volume: the operator's RemoveHomeRemoval, as `billet workspaces homes remove` runs it, against a ledger
// bound to its deployment by that deployment's controller claim, over the control plane's own CephFS homes.
//
// #1465's done-when, on CephFS: two owners of the run's own, each home listed empty, then filled with liveTree through
// its owner's own key, mounted with ceph-fuse at the home's own path, and listed under that same key (no Ensure
// between, which would apply the home's settings again), every listing through the mounted root's descriptor. The
// one a workspace holds is refused before anything is removed: its subvolume is the incarnation it was filled as, its
// root's mode is the one listed before, and it holds liveTree exactly, every type, mode, content and target. The
// other's, listed holding liveTree and still the incarnation it was filled as just before, is removed: the ledger
// records it done, the cluster says the subvolume is absent, and the home given again under the owner's name is
// another incarnation, a fresh subvolume, which listed through its own key holds nothing.
//
// It runs as root with ceph-fuse and fusermount, against the throwaway cluster the real homes tests write to
// (realsandbox.Homes, never production's), with the same variables (BILLET_TEST_CEPHFS_CONF, _FS, _GROUP, _USER,
// _KEYRING), its identity holding the caps a removal needs (ceph.ProvisioningCaps). Every subvolume it makes is of a
// deployment minted for this run, and its cleanup, within a deadline of its own, revokes every key it gave and removes
// every subvolume, failing the test naming any it cannot prove absent:
//
//	BILLET_LIVE_CEPHFS_REMOVAL=1 BILLET_TEST_CEPHFS_CONF=... \
//	go test -count=1 -run '^TestLiveACephFSHomeIsRemovedFromItsOperatorsCommand$' -v ./internal/app
func TestLiveACephFSHomeIsRemovedFromItsOperatorsCommand(t *testing.T) {
	if os.Getenv("BILLET_LIVE_CEPHFS_REMOVAL") != "1" {
		t.Skip("BILLET_LIVE_CEPHFS_REMOVAL is not 1; this test removes homes from a real CephFS volume and is opt-in")
	}

	// NEVER PRODUCTION'S CLUSTER (#1701), refused before anything is made.
	conf := realsandbox.Homes(t)
	if conf == "" {
		t.Skip("BILLET_TEST_CEPHFS_CONF is unset")
	}

	if os.Geteuid() != 0 {
		t.Skip("ceph-fuse mounts the homes, which only root may do")
	}

	// THE MOUNT AND ITS UNDOING, both there before anything is made.
	for _, bin := range []string{"ceph-fuse", "fusermount"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s is needed to fill and list the homes: %v", bin, err)
		}
	}

	// THE RUN ENDS BEFORE THE TEST BINARY'S DEADLINE, whose panic would skip every cleanup, with room for its endings;
	// and within eight minutes however long the binary allows.
	runEnd := time.Now().Add(8 * time.Minute)
	if dl, ok := t.Deadline(); ok && dl.Add(-liveCleanupReserve).Before(runEnd) {
		runEnd = dl.Add(-liveCleanupReserve)
	}

	if time.Until(runEnd) < 3*time.Minute {
		t.Fatalf("this test needs -test.timeout of at least 8m, leaving its endings %s; its run has %s",
			liveCleanupReserve, time.Until(runEnd).Round(time.Second))
	}

	ctx, cancelRun := context.WithDeadline(t.Context(), runEnd)
	defer cancelRun()

	user := os.Getenv("BILLET_TEST_CEPHFS_USER")
	if user == "" {
		user = config.DefaultHomesUser(os.Getenv("BILLET_TEST_CEPHFS_FS"), os.Getenv("BILLET_TEST_CEPHFS_GROUP"))
	}

	cephCfg := config.CephFSHomesConfig{ConfPath: conf, FS: os.Getenv("BILLET_TEST_CEPHFS_FS"),
		Group: os.Getenv("BILLET_TEST_CEPHFS_GROUP"), User: user, KeyringPath: os.Getenv("BILLET_TEST_CEPHFS_KEYRING"),
		Size: 100 * config.MiB}

	// THE DEPLOYMENT'S IDENTITY, minted for this run, so its homes are named apart from any other run's; and its
	// ledger bound to it by the controller's claim, as a running control plane's is.
	cfg := socketConfig(t)

	deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Server.Workspaces = &config.WorkspacesConfig{Homes: &config.HomesConfig{Backend: config.HomesCephFS,
		CephFS: &cephCfg}}

	ctl, a, _, db, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil, nil)

	// TWO OWNERS OF THIS RUN'S OWN: one whose home is removed, and one a workspace holds, whose removal is refused.
	owner, held := liveOwner(t), liveOwner(t)
	holdLiveHome(t, ctl, a, held)

	if _, err := db.ClaimController(t.Context(), "live-cephfs-removal", deployment); err != nil {
		t.Fatalf("claim the controller: %v", err)
	}

	t.Logf("this run is deployment %s, owner %d/%d, held owner %d/%d", deployment, owner.Org, owner.User, held.Org,
		held.User)

	homes, err := NewCephFSHomes(cephCfg, deployment)
	if err != nil {
		t.Fatalf("NewCephFSHomes: %v", err)
	}
	defer homes.Close()

	remover, ok := homes.homes.(homeRemoverClient)
	if !ok {
		t.Fatal("the control plane's CephFS homes client removes nothing")
	}

	computes := map[agentauth.Owner]string{owner: liveCephComputeOwner, held: liveCephComputeHeld}

	// ARMED FOR AN OWNER only once their home is proved absent before this run gave them anything: every incarnation
	// under their name after that, under a deployment minted for this run, is this run's.
	armed := map[agentauth.Owner]bool{}

	// CLEANUP FIRST, before anything is made, within a deadline of its own: each owner's key revoked, and, for an
	// owner armed, whatever home is under their name removed and proved absent.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
		defer cancel()

		for o, compute := range computes {
			if err := homes.homes.Revoke(cleanupCtx, o, compute); err != nil {
				t.Errorf("LEFT: revoke %s's key for %s: %v; its home %s is left for the cluster's owner", o, compute, err,
					homes.homes.Name(o))

				continue
			}

			if !armed[o] {
				continue
			}

			incarnation, err := remover.Incarnation(cleanupCtx, o)
			if err == nil && incarnation != "" {
				err = remover.Remove(cleanupCtx, o, incarnation, liveCephReady)
			}

			if err == nil {
				incarnation, err = remover.Incarnation(cleanupCtx, o)
			}

			if err != nil || incarnation != "" {
				t.Errorf("LEFT: subvolume %s in %s/%s could not be proved absent (incarnation %q, %v)",
					homes.homes.Name(o), cephCfg.FS, cephCfg.Group, incarnation, err)
			}
		}
	})

	listed := func(home agentauth.Home) liveListing {
		t.Helper()

		var got liveListing

		if err := throughCephHome(ctx, conf, home, t.TempDir(), func(_ context.Context, root int) error {
			var err error
			got, err = listLiveHome(root)

			return err
		}); err != nil {
			t.Fatalf("list home %s: %v", home.Path, err)
		}

		return got
	}

	// grant gives o a key to their home, which every mount of it until its revocation uses.
	grant := func(o agentauth.Owner) agentauth.Home {
		t.Helper()

		home, err := homes.homes.Ensure(ctx, o, computes[o])
		if err != nil {
			t.Fatalf("give %s a key to their home: %v", o, err)
		}

		return home
	}

	// EACH HOME LISTED EMPTY, its root's mode kept, filled through its owner's own key, the incarnation it was filled
	// as kept, and listed under the same key holding the tree whole.
	filledAs := map[agentauth.Owner]string{}
	rootOf := map[agentauth.Owner]string{}
	grants := map[agentauth.Owner]agentauth.Home{}

	for _, o := range []agentauth.Owner{owner, held} {
		if before, err := remover.Incarnation(ctx, o); err != nil || before != "" {
			t.Fatalf("%s's home before this run gave them anything: incarnation %q, %v; want it absent", o, before, err)
		}

		armed[o] = true
		grants[o] = grant(o)

		before := listed(grants[o])
		if len(before.entries) != 0 {
			t.Fatalf("%s's home holds %v before this run wrote anything; nothing is written to it", o, before.entries)
		}

		rootOf[o] = before.root

		if err := throughCephHome(ctx, conf, grants[o], t.TempDir(), fillLiveHome); err != nil {
			t.Fatalf("fill %s's home: %v", o, err)
		}

		incarnation, err := remover.Incarnation(ctx, o)
		if err != nil || incarnation == "" {
			t.Fatalf("%s's home once filled: incarnation %q, %v; want it there", o, incarnation, err)
		}

		filledAs[o] = incarnation

		if got := listed(grants[o]); got.root != rootOf[o] || !slices.Equal(got.entries, liveTree) {
			t.Fatalf("%s's home holds %+v once filled; want its root %s and %v", o, got, rootOf[o], liveTree)
		}
	}

	// REFUSED WHILE A WORKSPACE HOLDS THE HOME, before anything is removed: no removal is recorded, the subvolume is
	// the incarnation it was filled as, and it holds what it held, listed under the key it was filled with.
	if _, err := RemoveHomeRemoval(ctx, cfg, a, db, held.Org, held.User, "operator live", ""); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "not destroyed") {
		t.Fatalf("the held owner's removal answered %v; want it refused for their workspace", err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, held.Org, held.User); err != nil || open {
		t.Fatalf("a refused removal left an open record: %v, %v", open, err)
	}

	if got, err := remover.Incarnation(ctx, held); err != nil || got != filledAs[held] {
		t.Fatalf("the held owner's home after the refused removal: incarnation %q, %v; want %s", got, err,
			filledAs[held])
	}

	if got := listed(grants[held]); got.root != rootOf[held] || !slices.Equal(got.entries, liveTree) {
		t.Fatalf("the held owner's home holds %+v after the refused removal; want it intact, its root %s and %v",
			got, rootOf[held], liveTree)
	}

	t.Logf("MEASURED: a removal of a home a workspace holds was refused, the home intact (%d entries)", len(liveTree))

	// THE OWNER'S KEY REVOKED, as a workspace's is once its compute is gone, and the home still the incarnation it was
	// filled and listed as, just before its removal is asked.
	if err := homes.homes.Revoke(ctx, owner, computes[owner]); err != nil {
		t.Fatalf("revoke the owner's key: %v", err)
	}

	if got, err := remover.Incarnation(ctx, owner); err != nil || got != filledAs[owner] {
		t.Fatalf("the owner's home before its removal: incarnation %q, %v; want the one filled, %s", got, err,
			filledAs[owner])
	}

	began := time.Now()

	got, err := RemoveHomeRemoval(ctx, cfg, a, db, owner.Org, owner.User, "operator live", "")
	if err != nil || got.ID == "" || !got.Removed || got.Open || got.Abandoned || got.Org != owner.Org ||
		got.User != owner.User || got.Target != filledAs[owner] {
		t.Fatalf("RemoveHomeRemoval = %+v, %v; want the removal done, for owner %+v and incarnation %s", got, err,
			owner, filledAs[owner])
	}

	t.Logf("MEASURED: a filled home removed from its operator's command in %s", time.Since(began).Round(time.Millisecond))

	recorded, found, err := a.HomeRemoval(ctx, got.ID)
	if err != nil || !found || !recorded.Removed || recorded.Open || recorded.Target != filledAs[owner] {
		t.Fatalf("the ledger's removal %s: %+v, found %v, %v; want it recorded removed for incarnation %s", got.ID,
			recorded, found, err, filledAs[owner])
	}

	if gone, err := remover.Incarnation(ctx, owner); err != nil || gone != "" {
		t.Fatalf("the owner's home after its removal: incarnation %q, %v; want it absent", gone, err)
	}

	// LISTED THROUGH A FRESH SUBVOLUME: the home given again under the owner's name is another incarnation, which
	// holds nothing.
	if got := listed(grant(owner)); len(got.entries) != 0 {
		t.Fatalf("the owner's home given again holds %v after its removal; want nothing", got.entries)
	}

	fresh, err := remover.Incarnation(ctx, owner)
	if err != nil || fresh == "" || fresh == filledAs[owner] {
		t.Fatalf("the owner's home given again: incarnation %q, %v; want a fresh one, not %s", fresh, err,
			filledAs[owner])
	}

	t.Logf("MEASURED: a filled home (%d entries) removed, its name given again as incarnation %s holding nothing, "+
		"after %s", len(liveTree), fresh, filledAs[owner])
}

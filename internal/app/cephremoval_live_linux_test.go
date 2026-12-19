//go:build linux

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// mountedAt reports whether dir is a mount point, as this process's mount table says; a table it cannot read is an
// error, never no.
func mountedAt(dir string) (bool, error) {
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}

	for line := range strings.SplitSeq(string(table), "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[4] == dir {
			return true, nil
		}
	}

	return false, nil
}

// listLiveDir is the manifest of everything under dir, a mounted home, sorted, following no link.
func listLiveDir(dir string) ([]string, error) {
	var out []string

	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}

		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}

		rel = filepath.ToSlash(rel)

		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}

		perm := uint32(fi.Mode().Perm())

		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}

			out = append(out, manifestLine(rel, "l", perm, target))
		case fi.Mode().IsRegular():
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}

			out = append(out, manifestLine(rel, "f", perm, string(body)))
		case fi.IsDir():
			out = append(out, manifestLine(rel, "d", perm, ""))
		default:
			out = append(out, manifestLine(rel, "?", perm, ""))
		}

		return nil
	})

	slices.Sort(out)

	return out, err
}

// fillLiveTree makes liveTree under dir, a mounted home, following no link.
func fillLiveTree(dir string) error {
	for _, d := range []string{".claude", ".claude/projects", "locked"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			return err
		}
	}

	for _, f := range []string{".claude/projects/session.jsonl", ".claude/settings.json", "locked/secret", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(liveContent), 0o600); err != nil {
			return err
		}
	}

	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link")); err != nil {
		return err
	}

	// A DIRECTORY ITS OWNER MAY NOT WRITE, made so last, once what it holds is in it.
	return os.Chmod(filepath.Join(dir, "locked"), 0o500)
}

// A FILLED CEPHFS HOME IS REMOVED FROM ITS OPERATOR'S COMMAND, AND ONE A WORKSPACE HOLDS IS NOT (#1465), against a
// real CephFS volume: the operator's RemoveHomeRemoval, as `billet workspaces homes remove` runs it, against a ledger
// bound to its deployment by that deployment's controller claim, over the control plane's own CephFS homes.
//
// #1465's done-when, on CephFS: two owners of the run's own, each home filled with liveTree through its owner's own
// key, mounted with ceph-fuse at the home's own path, and listed under that same key (no Ensure between, which would
// apply the home's settings again). The one a workspace holds is refused before anything is removed: its subvolume
// is the incarnation it was filled as, and it holds liveTree exactly, every type, mode, content and target. The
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

	// THE RUN ENDS BEFORE THE TEST BINARY'S DEADLINE, whose panic would skip every cleanup, with room for the cleanup's
	// own; and within eight minutes however long the binary allows.
	runEnd := time.Now().Add(8 * time.Minute)
	if dl, ok := t.Deadline(); ok && dl.Add(-3*time.Minute).Before(runEnd) {
		runEnd = dl.Add(-3 * time.Minute)
	}

	if time.Until(runEnd) < 3*time.Minute {
		t.Fatalf("this test needs -test.timeout of at least 6m, leaving its cleanup 3m; it has %s",
			time.Until(runEnd).Round(time.Second))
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

	// CLEANUP FIRST, before anything is made, within a deadline of its own: each owner's key revoked, and whatever
	// home is under its name, which under this run's deployment is this run's, removed and proved absent.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
		defer cancel()

		for o, compute := range computes {
			if err := homes.homes.Revoke(cleanupCtx, o, compute); err != nil {
				t.Errorf("LEFT: revoke %s's key for %s: %v; its home %s is left for the cluster's owner", o, compute, err,
					homes.homes.Name(o))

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

	// through mounts home with its own key, runs do on the mount's directory, and unmounts it: every mount undone on
	// every path, proved gone from the mount table before its directory, made outside any directory a test removes
	// recursively, is removed, and only by os.Remove.
	through := func(home agentauth.Home, do func(dir string) error) (err error) {
		t.Helper()

		keyring := filepath.Join(t.TempDir(), "home.keyring")
		if err := os.WriteFile(keyring, []byte("[client."+home.Entity+"]\n\tkey = "+home.Key.Reveal()+"\n"),
			0o600); err != nil {
			return err
		}

		// NOT t.TempDir, whose removal is recursive and would walk a mount left attached.
		dir, err := os.MkdirTemp("", "billet-cephfs-home-") //nolint:usetesting // removed only by os.Remove, once unmounted
		if err != nil {
			return err
		}

		defer func() {
			undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()

			if mounted, mErr := mountedAt(dir); mErr != nil || mounted {
				out, uErr := exec.CommandContext(undoCtx, "fusermount", "-u", dir).CombinedOutput()
				if uErr != nil {
					err = errors.Join(err, uErr, errors.New(strings.TrimSpace(string(out))))
				}
			}

			if mounted, mErr := mountedAt(dir); mErr != nil || mounted {
				err = errors.Join(err, fmt.Errorf("LEFT: %s is still mounted; unmount it by hand", dir), mErr)

				return
			}

			err = errors.Join(err, os.Remove(dir))
		}()

		mountCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()

		var out bytes.Buffer

		cmd := exec.CommandContext(mountCtx, "ceph-fuse", "--conf", conf, "--id", home.Entity, "--keyring", keyring,
			"--client_fs", home.FS, "-r", home.Path, dir)
		cmd.Stdout, cmd.Stderr = &out, &out

		if err := cmd.Run(); err != nil {
			return errors.Join(err, errors.New(strings.TrimSpace(out.String())))
		}

		if mounted, err := mountedAt(dir); err != nil || !mounted {
			return errors.Join(fmt.Errorf("ceph-fuse answered but %s is not mounted", dir), err)
		}

		return do(dir)
	}

	listed := func(home agentauth.Home) []string {
		t.Helper()

		var got []string

		if err := through(home, func(dir string) error {
			var err error
			got, err = listLiveDir(dir)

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

	// EACH HOME FILLED through its owner's own key, the incarnation it was filled as kept, and listed under the same
	// key holding the tree whole.
	filledAs := map[agentauth.Owner]string{}
	grants := map[agentauth.Owner]agentauth.Home{}

	for _, o := range []agentauth.Owner{owner, held} {
		grants[o] = grant(o)

		if err := through(grants[o], fillLiveTree); err != nil {
			t.Fatalf("fill %s's home: %v", o, err)
		}

		incarnation, err := remover.Incarnation(ctx, o)
		if err != nil || incarnation == "" {
			t.Fatalf("%s's home once filled: incarnation %q, %v; want it there", o, incarnation, err)
		}

		filledAs[o] = incarnation

		if got := listed(grants[o]); !slices.Equal(got, liveTree) {
			t.Fatalf("%s's home holds %v once filled; want %v", o, got, liveTree)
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

	if got := listed(grants[held]); !slices.Equal(got, liveTree) {
		t.Fatalf("the held owner's home holds %v after the refused removal; want it intact, %v", got, liveTree)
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
	if got := listed(grant(owner)); len(got) != 0 {
		t.Fatalf("the owner's home given again holds %v after its removal; want nothing", got)
	}

	fresh, err := remover.Incarnation(ctx, owner)
	if err != nil || fresh == "" || fresh == filledAs[owner] {
		t.Fatalf("the owner's home given again: incarnation %q, %v; want a fresh one, not %s", fresh, err,
			filledAs[owner])
	}

	t.Logf("MEASURED: a filled home (%d entries) removed, its name given again as incarnation %s holding nothing, "+
		"after %s", len(liveTree), fresh, filledAs[owner])
}

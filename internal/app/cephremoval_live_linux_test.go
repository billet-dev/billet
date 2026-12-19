//go:build linux

package app

import (
	"bytes"
	"context"
	"errors"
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

// A FILLED CEPHFS HOME IS REMOVED FROM ITS OPERATOR'S COMMAND, AND ONE A WORKSPACE HOLDS IS NOT (#1465), against a
// real CephFS volume: the operator's RemoveHomeRemoval, as `billet workspaces homes remove` runs it, against a ledger
// bound to its deployment by that deployment's controller claim, over the control plane's own CephFS homes.
//
// #1465's done-when, on CephFS: two owners of the run's own, each home filled with liveTree through its owner's own
// key, mounted with ceph-fuse at the home's own path. The one a workspace holds is refused before anything is
// removed, and its home is listed intact through a key given again. The other's is removed: the ledger records it
// done, the cluster says the subvolume is absent, and the home given again under the owner's name is another
// incarnation, a fresh subvolume, which listed through its own key holds nothing.
//
// It runs as root with ceph-fuse, against the throwaway cluster the real homes tests write to (realsandbox.Homes, never
// production's), with the same variables (BILLET_TEST_CEPHFS_CONF, _FS, _GROUP, _USER, _KEYRING), its identity holding
// the caps a removal needs (ceph.ProvisioningCaps). Every subvolume it makes is of a deployment minted for this run,
// and its cleanup removes them and fails the test naming any it cannot prove absent:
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

	if _, err := exec.LookPath("ceph-fuse"); err != nil {
		t.Fatalf("ceph-fuse is needed to fill and list the homes: %v", err)
	}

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

	// CLEANUP FIRST, before anything is made: each owner's key revoked, and whatever home is under its name, which
	// under this run's deployment is this run's, removed and proved absent.
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		for o, compute := range computes {
			if err := homes.homes.Revoke(ctx, o, compute); err != nil {
				t.Errorf("LEFT: revoke %s's key for %s: %v; its home %s is left for the cluster's owner", o, compute, err,
					homes.homes.Name(o))

				continue
			}

			incarnation, err := remover.Incarnation(ctx, o)
			if err == nil && incarnation != "" {
				err = remover.Remove(ctx, o, incarnation, liveCephReady)
			}

			if err == nil {
				incarnation, err = remover.Incarnation(ctx, o)
			}

			if err != nil || incarnation != "" {
				t.Errorf("LEFT: subvolume %s in %s/%s could not be proved absent (incarnation %q, %v)",
					homes.homes.Name(o), cephCfg.FS, cephCfg.Group, incarnation, err)
			}
		}
	})

	ctx := t.Context()

	// through mounts o's home with a key given to compute, runs do on the mount's directory, and unmounts it.
	through := func(o agentauth.Owner, do func(dir string) error) error {
		t.Helper()

		home, err := homes.homes.Ensure(ctx, o, computes[o])
		if err != nil {
			return err
		}

		keyring := filepath.Join(t.TempDir(), "home.keyring")
		if err := os.WriteFile(keyring, []byte("[client."+home.Entity+"]\n\tkey = "+home.Key.Reveal()+"\n"),
			0o600); err != nil {
			return err
		}

		dir := t.TempDir()

		var out bytes.Buffer

		cmd := exec.CommandContext(ctx, "ceph-fuse", "--conf", conf, "--id", home.Entity, "--keyring", keyring,
			"--client_fs", home.FS, "-r", home.Path, dir)
		cmd.Stdout, cmd.Stderr = &out, &out

		if err := cmd.Run(); err != nil {
			return errors.Join(err, errors.New(strings.TrimSpace(out.String())))
		}

		doErr := do(dir)

		if out, err := exec.CommandContext(context.WithoutCancel(ctx), "fusermount", "-u", dir).CombinedOutput(); err != nil {
			return errors.Join(doErr, err, errors.New(strings.TrimSpace(string(out))))
		}

		return doErr
	}

	listed := func(o agentauth.Owner) []string {
		t.Helper()

		var got []string

		if err := through(o, func(dir string) error {
			return filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
				if err != nil || p == dir {
					return err
				}

				rel, err := filepath.Rel(dir, p)
				got = append(got, filepath.ToSlash(rel))

				return err
			})
		}); err != nil {
			t.Fatalf("list %s's home: %v", o, err)
		}

		slices.Sort(got)

		return got
	}

	// EACH HOME FILLED through its owner's own key, then the key revoked, as a workspace's ends with its compute.
	for _, o := range []agentauth.Owner{owner, held} {
		if err := through(o, fillLiveTree); err != nil {
			t.Fatalf("fill %s's home: %v", o, err)
		}

		if err := homes.homes.Revoke(ctx, o, computes[o]); err != nil {
			t.Fatalf("revoke %s's key: %v", o, err)
		}
	}

	heldIncarnation, err := remover.Incarnation(ctx, held)
	if err != nil || heldIncarnation == "" {
		t.Fatalf("the held owner's home: incarnation %q, %v; want it there", heldIncarnation, err)
	}

	// REFUSED WHILE A WORKSPACE HOLDS THE HOME, before anything is removed: no removal is recorded, the subvolume is
	// the same incarnation, and it holds what it held.
	if _, err := RemoveHomeRemoval(ctx, cfg, a, db, held.Org, held.User, "operator live", ""); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "not destroyed") {
		t.Fatalf("the held owner's removal answered %v; want it refused for their workspace", err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, held.Org, held.User); err != nil || open {
		t.Fatalf("a refused removal left an open record: %v, %v", open, err)
	}

	if got, err := remover.Incarnation(ctx, held); err != nil || got != heldIncarnation {
		t.Fatalf("the held owner's home after the refused removal: incarnation %q, %v; want %s", got, err,
			heldIncarnation)
	}

	if got := listed(held); !slices.Equal(got, liveTree) {
		t.Fatalf("the held owner's home holds %v after the refused removal; want it intact, %v", got, liveTree)
	}

	if err := homes.homes.Revoke(ctx, held, computes[held]); err != nil {
		t.Fatalf("revoke the held owner's listing key: %v", err)
	}

	t.Logf("MEASURED: a removal of a home a workspace holds was refused, the home intact (%d entries)", len(liveTree))

	// REMOVED: done by the ledger's word, and absent by the cluster's.
	incarnation, err := remover.Incarnation(ctx, owner)
	if err != nil || incarnation == "" {
		t.Fatalf("the owner's home: incarnation %q, %v; want it there", incarnation, err)
	}

	began := time.Now()

	got, err := RemoveHomeRemoval(ctx, cfg, a, db, owner.Org, owner.User, "operator live", "")
	if err != nil || got.ID == "" || !got.Removed || got.Open || got.Abandoned || got.Org != owner.Org ||
		got.User != owner.User || got.Target != incarnation {
		t.Fatalf("RemoveHomeRemoval = %+v, %v; want the removal done, for owner %+v and incarnation %s", got, err,
			owner, incarnation)
	}

	t.Logf("MEASURED: a filled home removed from its operator's command in %s", time.Since(began).Round(time.Millisecond))

	recorded, found, err := a.HomeRemoval(ctx, got.ID)
	if err != nil || !found || !recorded.Removed || recorded.Open || recorded.Target != incarnation {
		t.Fatalf("the ledger's removal %s: %+v, found %v, %v; want it recorded removed for incarnation %s", got.ID,
			recorded, found, err, incarnation)
	}

	if gone, err := remover.Incarnation(ctx, owner); err != nil || gone != "" {
		t.Fatalf("the owner's home after its removal: incarnation %q, %v; want it absent", gone, err)
	}

	// LISTED THROUGH A FRESH SUBVOLUME: the home given again under the owner's name is another incarnation, which
	// holds nothing.
	if got := listed(owner); len(got) != 0 {
		t.Fatalf("the owner's home given again holds %v after its removal; want nothing", got)
	}

	fresh, err := remover.Incarnation(ctx, owner)
	if err != nil || fresh == "" || fresh == incarnation {
		t.Fatalf("the owner's home given again: incarnation %q, %v; want a fresh one, not %s", fresh, err, incarnation)
	}

	t.Logf("MEASURED: a filled home (%d entries) removed, its name given again as incarnation %s holding nothing, "+
		"after %s", len(liveTree), fresh, incarnation)
}

// fillLiveTree makes liveTree under dir, a mounted home, following no link.
func fillLiveTree(dir string) error {
	for _, d := range []string{".claude", ".claude/projects", "locked"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			return err
		}
	}

	for _, f := range []string{".claude/projects/session.jsonl", ".claude/settings.json", "locked/secret", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("billet live test\n"), 0o600); err != nil {
			return err
		}
	}

	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link")); err != nil {
		return err
	}

	// A DIRECTORY ITS OWNER MAY NOT WRITE, made so last, once what it holds is in it.
	return os.Chmod(filepath.Join(dir, "locked"), 0o500)
}

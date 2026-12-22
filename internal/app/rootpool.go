package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/provider/tart"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinpool"
	"github.com/billet-dev/billet/internal/thinroot"
)

// A NODE MOVED TO A ROOT POOL STILL REMOVES THE GENERATIONS ITS EARLIER CAPTURES NAMED
// (#1267): a builder's clone made before the move is discarded through its store, and so
// is what its capture left on it. Without this, every such builder's teardown would keep
// its jail, safely and for ever.
var _ firecracker.CaptureGenerations = (*thinroot.Disk)(nil)

// AND NAMES THE STORE EACH ROOT DISK IS KEPT IN (#1285): a jail records it before its clone,
// and a teardown discards only there. Without this a node on a root pool records nothing,
// and a store configured since is discarded in as before.
var _ firecracker.RootStores = (*thinroot.Disk)(nil)

// rootPoolOpenTimeout bounds a node's start on its root pool: the drive's proof, the
// pool's activation and the reclaim of origins no volume reads, each under its own
// command bounds.
const rootPoolOpenTimeout = 5 * time.Minute

// nodeProvider is the provider a node runs: NewProvider's, except that a Firecracker
// node with node.firecracker.root_pool boots its guests from that pool (ADR-033).
//
// NOT NewProvider: `billet images` builds its probes' provider through that, and its
// probes keep RBD clones, so nothing but the node makes or reclaims volumes in the
// node's pool.
//
// afterBase runs once a Firecracker node's chroot base is proved to hold every jail of its
// deployment, before anything is built over it: a node's start registers its jail uids
// there (#1336), on the base its uid claims are under.
func nodeProvider(
	ctx context.Context, cfg *config.Config, deployment string, probe bool, afterBase ...func() error,
) (provider.Provider, error) {
	// ONLY ON THE CLUSTER ITS OPERATOR DECLARED (#2398), asked before anything is recorded or acted on.
	if err := holdDeclaredCluster(ctx, cfg, slog.Default()); err != nil {
		return nil, err
	}

	// NEVER WITHOUT A POOL ITS REGISTRY STILL RECORDS ROOT DISKS OR ORIGINS ON (#1573), asked
	// before anything is recorded: only the pool's purge removes a volume and only its
	// reclaim releases an origin, a clone in the store, so a node started without the pool
	// leaves both for ever.
	if cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Firecracker == nil ||
		cfg.Node.Firecracker.RootPool == nil {
		if err := refuseAbandonedPool(ctx, cfg.Node.StateDir); err != nil {
			return nil, err
		}
	}

	// EVERY JAIL UNDER THE BASE IT NAMES, whichever disk it boots from (#1085).
	if cfg.Node.Provider == config.ProviderFirecracker && cfg.Node.Firecracker != nil {
		// AND THE NAME THEY RUN AS, which the ledger charges them to (#1081): asked first,
		// so a refusal records no base either.
		if err := checkJailName(cfg.Node.StateDir, cfg.Node.Firecracker.ChrootBase, deployment,
			cfg.Node.Name); err != nil {
			return nil, err
		}

		if err := holdJailRoot(cfg.Node.StateDir, cfg.Node.Firecracker.ChrootBase, deployment); err != nil {
			return nil, err
		}

		for _, step := range afterBase {
			if err := step(); err != nil {
				return nil, err
			}
		}
	}

	if cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Firecracker == nil ||
		cfg.Node.Firecracker.RootPool == nil {
		prov, err := NewProvider(cfg, deployment)
		if err != nil {
			return nil, err
		}

		// A NODE'S OWN TART PROVIDER RECORDS ITS STORE (#1460), here, where the node holds its state directory,
		// and is held to it before anything uses it; an upgrade's probe, beside the running node, records nothing.
		if p, ok := prov.(*tart.Provider); ok {
			hold := p.RecordStore
			if probe {
				hold = p.HoldStore
			}

			if err := hold(ctx); err != nil {
				return nil, err
			}
		}

		return prov, nil
	}

	if cfg.Node.Ceph == nil {
		return nil, errors.New("billet: node.ceph is missing; a root pool's origins are clones of golden " +
			"images in the site's cluster")
	}

	store, err := ceph.New(*cfg.Node.Ceph, RootDiskStoreOptions(cfg, deployment)...)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, rootPoolOpenTimeout)
	defer cancel()

	disk, err := openRootPool(ctx, cfg, deployment, store, thinpool.Exec)
	if err != nil {
		return nil, err
	}

	// A JOB'S ROOT ON THE POOL AND EVERY OTHER DISK IN THE STORE (#707), through the one client.
	return firecracker.New(deployment, *cfg.Node.Firecracker, PoolRootDisk(disk, store), FirecrackerOptions(cfg)...)
}

// refuseAbandonedPool answers nil when the root pool registry under dir records no root
// disk and no origin, as on a node that never had a pool, and refuses otherwise, whatever
// the node's provider: a node configured without its pool would leave each for ever
// (#1573). A registry that cannot be read is could-not-tell, which refuses too. Naming the
// pool again lets its purge and reclaim remove them while the pool can be activated; a
// failed drive keeps them until it is replaced and `thin-pool init` made again.
func refuseAbandonedPool(ctx context.Context, dir string) error {
	// NO STATE DIRECTORY, NO REGISTRY: never the process's working directory read in its place.
	if dir == "" {
		return nil
	}

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		return fmt.Errorf("billet: node.firecracker.root_pool is not configured, and whether this node's root pool "+
			"still records root disks could not be told: %w", err)
	}

	// AND THE ORIGINS OWED A RELEASE THE REGISTRY NO LONGER NAMES (#1503): one kept for another
	// store still pins its generation there, which a node started without its pool never releases.
	kept, err := thinroot.KeptOrigins(ctx, dir)
	if err != nil {
		return fmt.Errorf("billet: node.firecracker.root_pool is not configured, and whether this node's root pool "+
			"still owes origins a release could not be told: %w", err)
	}

	volumes, origins := len(reg.Volumes()), len(reg.Origins())+len(kept)
	if volumes == 0 && origins == 0 {
		return nil
	}

	return fmt.Errorf("billet: node.firecracker.root_pool is not configured, and this node's root pool registry "+
		"(%s) still records %d root disk(s) and %d origin(s), which only the pool's purge and reclaim remove; name "+
		"the pool in node.firecracker.root_pool again, drain the node, and take the pool away once `billet node "+
		"thin-pool recorded --state-dir %s` records none (a failed drive keeps them until it is replaced, or until "+
		"`billet node thin-pool abandon` ends a pool whose drive is gone for good, as the root pool's documentation "+
		"says); an origin kept for another store, which `billet check` names, goes once a node with that store "+
		"releases it or `billet node thin-pool forget-origin` forgets it", dir, volumes, origins, dir)
}

// openRootPool proves the pool's drive is its alone, activates the pool (never
// making one: that is `billet node thin-pool init`'s), and answers the root disk
// over it, its unread origins reclaimed. A reclaim that fails is said and does not
// stop the node, since an origin left behind costs pool space, not correctness.
//
// A POOL THAT CANNOT BE PROVED OR ACTIVATED STOPS NOTHING (#707): the drive is a
// consumable, and the node keeps its capacity on the site's store meanwhile, its
// disk asking for the pool again as it purges. That is said, at error, here, and in
// the record `billet check` and the node's metrics read.
func openRootPool(
	ctx context.Context, cfg *config.Config, deployment string, store thinroot.Store, run thinpool.Runner,
) (*thinroot.Disk, error) {
	rp := cfg.Node.Firecracker.RootPool
	prefix := ceph.OriginPrefixFor(deployment, cfg.Node.Name)

	var disk *thinroot.Disk

	pool, err := provePool(ctx, rp, run, cfg.Node.StateDir)
	if err != nil {
		slog.Default().Error("the root pool cannot be proved and activated, so this node's root disks are made in the "+
			"site's store until it can", "error", err)

		var named *thinpool.Pool

		named, err = thinpool.New(thinpool.PoolName, rp.Metadata, rp.Data, run)
		if err != nil {
			return nil, err
		}

		disk, err = thinroot.NewDegraded(slog.Default(), store, named, cfg.Node.StateDir, prefix,
			rp.FillLimitPercent, func(ctx context.Context) (*thinpool.Pool, error) {
				return provePool(ctx, rp, run, cfg.Node.StateDir)
			})
	} else {
		disk, err = thinroot.New(slog.Default(), store, pool, cfg.Node.StateDir, prefix, rp.FillLimitPercent)
	}

	if err != nil {
		return nil, err
	}

	// A DIRECT-I/O LOOP OVER EACH LAUNCH'S VOLUME, where the node asks for it (#1498), and
	// only on proof, asked before each loop, that the host's udev keeps a loop over a guest's
	// root from its probe, LVM and md (#1719): measured on 2026-12-08, the host's LVM
	// activated a volume group a guest wrote into its root as soon as a loop was attached
	// over the volume without it.
	if rp.DirectLoops {
		// ASKED ONCE NOW, so its answer is said at the start, and again before every loop.
		proved := newDirectLoopsGate(slog.Default(), deploy.GuestDisksRuleFiles)
		proved()
		disk.WithDirectLoops(proved)
	}

	reclaimed, err := disk.Reclaim(ctx)
	if err != nil {
		slog.Default().Warn("could not reclaim every root pool origin no volume reads; the next start will try "+
			"again", "error", err)
	}

	if n := len(reclaimed.Unread) + len(reclaimed.Owed) + len(reclaimed.Unrecorded); n > 0 {
		slog.Default().Info("reclaimed root pool origins no volume reads", "unread", reclaimed.Unread,
			"owed", reclaimed.Owed, "unrecorded", reclaimed.Unrecorded)
	}

	// KEPT FOR ANOTHER STORE (#1503), never released here by name: said at every start until a
	// node with that store releases them or an operator forgets them.
	for _, kept := range reclaimed.Kept {
		slog.Default().Warn("a root pool origin is kept for a store that is not this node's; a node configured "+
			"with that store releases it, or `billet node thin-pool forget-origin` forgets it once it is removed "+
			"there", "origin", kept.Name, "generation", kept.Generation, "store", kept.Store)
	}

	return disk, nil
}

// provePool proves the configured pool's drive is its alone and activates the pool on
// the devices proved, never making one.
func provePool(ctx context.Context, rp *config.RootPoolConfig, run thinpool.Runner, stateDir string,
) (*thinpool.Pool, error) {
	configured, err := thinpool.New(thinpool.PoolName, rp.Metadata, rp.Data, run)
	if err != nil {
		return nil, err
	}

	proved, err := thinpool.ProveDedicated(ctx, run, configured)
	if err != nil {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool is not on a drive of its own: %w", err)
	}

	// THE POOL THE REGISTRY DESCRIBES, BEFORE IT IS ACTIVATED (#1496): at the start and at every
	// reopen, so a drive holding another pool (moved from another node, or made again by init)
	// is never used over the registry's thin ids, and the node stays on the store meanwhile.
	if err := thinroot.BindPool(ctx, stateDir, proved.Identity); err != nil {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool: %w", err)
	}

	// THE POOL IS ACTIVATED ON THE DEVICES PROVED, by kernel path, never on the
	// configured links again, which udev could reassign meanwhile; and proved once
	// more once it holds them, the same attachment of the same drive.
	pool, err := thinpool.New(thinpool.PoolName, proved.Metadata, proved.Data, run)
	if err != nil {
		return nil, err
	}

	if err := pool.Activate(ctx); err != nil {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool: %w", err)
	}

	again, err := thinpool.ProveDedicated(ctx, run, pool)
	if err != nil || again != proved {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool changed while it was activated (%+v, then %+v): %w",
			proved, again, err)
	}

	// AND BOUND TO THAT ATTACHMENT (#1496): the node addresses the pool by name from here on,
	// so every change asks again that it is still on what was proved.
	if err := pool.Bind(again); err != nil {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool: %w", err)
	}

	return pool, nil
}

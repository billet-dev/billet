package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinpool"
	"github.com/billet-dev/billet/internal/thinroot"
)

// ForgetRoot forgets the root disk a lease's lifecycle record keeps for a store that is not this node's
// (#1383), through a provider over the node's store alone, never its root pool, which a stopped node's
// command does not activate: a pool node's root record is judged as its pool's disk judges one, a
// volume in the pool always the node's, and a clone in a store only where it is the one the node has.
// It answers the store the root disk was kept for.
func ForgetRoot(ctx context.Context, cfg *config.Config, lease string) (string, error) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Firecracker == nil {
		return "", errors.New("a lease's root record is a Firecracker node's, and this config names none")
	}

	if cfg.Node.Ceph == nil {
		return "", errors.New("node.ceph is missing: the store a root disk is kept for is judged against the " +
			"node's own")
	}

	// A VOLUME THE POOL'S REGISTRY NAMES IS THE POOL'S TO DISCARD, whether or not the config names the pool
	// now: forgotten, it would stay on the pool for good, pinning its origin, once the pool is named again.
	if err := refuseRegisteredVolume(cfg.Node.StateDir, lease); err != nil {
		return "", err
	}

	deployment, known, err := PeekNodeDeploymentID(cfg)
	if err != nil {
		return "", err
	}

	if !known {
		return "", errors.New("this host's deployment identity is not known, so whose the lease is cannot be told")
	}

	client, err := ceph.New(*cfg.Node.Ceph, RootDiskStoreOptions(cfg, deployment)...)
	if err != nil {
		return "", err
	}

	p, err := firecracker.New(deployment, *cfg.Node.Firecracker, forgetRootDisk(cfg, client), FirecrackerOptions(cfg)...)
	if err != nil {
		return "", err
	}

	return p.ForgetRoot(ctx, lease)
}

// refuseRegisteredVolume refuses while the root pool registry under dir names a volume of lease, or
// cannot be read: a node's root pool keeps its registry beside its state, and one with no registry
// there records none.
func refuseRegisteredVolume(dir, lease string) error {
	if dir == "" {
		return errors.New("the node has no state directory, so whether its root pool holds the lease cannot be told")
	}

	// NO VOLUMES LOCK: the caller holds the node state directory's lock, which every writer of the
	// registry holds too, and the registry is replaced by a rename, so no read sees half of one.
	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		return fmt.Errorf("whether the node's root pool holds %s could not be told: %w", lease, err)
	}

	if _, held := reg.Lookup(lease); held {
		return fmt.Errorf("the node's root pool registry still names a volume of %s, which only the pool's purge "+
			"discards: name the pool in node.firecracker.root_pool again and let the node finish the lease", lease)
	}

	return nil
}

// forgetRootDisk is the disk a forget judges a root record by: the store's, and on a node configured with
// a root pool, the pool's judgement of its own volumes beside it.
func forgetRootDisk(cfg *config.Config, client *ceph.Client) firecracker.RootDisk {
	if cfg.Node.Firecracker.RootPool != nil {
		return poolStoreJudge{cephRootDisk{client}}
	}

	return cephRootDisk{client}
}

// poolStoreJudge is a pool node's store, judging a root record as the pool's disk does
// (thinroot.Disk.RootStoreHolds) without opening the pool: a volume in it is always the node's.
type poolStoreJudge struct{ cephRootDisk }

var _ firecracker.RootStores = poolStoreJudge{}

// PinRootStore is the pool's judgement, as RootStoreHolds is: its own volumes bind nothing (#2369).
func (d poolStoreJudge) PinRootStore(ctx context.Context, name, recorded string) (context.Context, error) {
	if recorded == thinroot.RootStore {
		return ctx, nil
	}

	return d.cephRootDisk.PinRootStore(ctx, name, recorded)
}

// RootStoreHolds is the pool's judgement: its own volumes held, a store's clone only in the store now.
func (d poolStoreJudge) RootStoreHolds(ctx context.Context, name, recorded string) error {
	if recorded == thinroot.RootStore {
		return nil
	}

	return d.cephRootDisk.RootStoreHolds(ctx, name, recorded)
}

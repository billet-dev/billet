package app

import (
	"context"
	"errors"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/store/ceph"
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

	var disk firecracker.RootDisk = cephRootDisk{client}
	if cfg.Node.Firecracker.RootPool != nil {
		disk = poolStoreJudge{cephRootDisk{client}}
	}

	p, err := firecracker.New(deployment, *cfg.Node.Firecracker, disk, FirecrackerOptions(cfg)...)
	if err != nil {
		return "", err
	}

	return p.ForgetRoot(ctx, lease)
}

// poolStoreJudge is a pool node's store, judging a root record as the pool's disk does
// (thinroot.Disk.RootStoreHolds) without opening the pool: a volume in it is always the node's.
type poolStoreJudge struct{ cephRootDisk }

var _ firecracker.RootStores = poolStoreJudge{}

// RootStoreHolds is the pool's judgement: its own volumes held, a store's clone only in the store now.
func (d poolStoreJudge) RootStoreHolds(ctx context.Context, name, recorded string) error {
	if recorded == thinroot.RootStore {
		return nil
	}

	return d.cephRootDisk.RootStoreHolds(ctx, name, recorded)
}

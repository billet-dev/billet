package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

// AbandonRootPool ends the root pool node.firecracker.root_pool names, whose drive is
// gone for good (#1579): it proves the drive gone, releases every origin of this node in
// the site's store, and only then forgets the pool's records under node.state_dir, so a
// node may then run without the pool. The caller holds the node's state directory and
// has proved the node stopped and drained.
func AbandonRootPool(ctx context.Context, cfg *config.Config, deployment string) (thinroot.Abandoned, error) {
	rp, err := abandonedPool(cfg)
	if err != nil {
		return thinroot.Abandoned{}, err
	}

	store, err := ceph.New(*cfg.Node.Ceph, RootDiskStoreOptions(cfg, deployment)...)
	if err != nil {
		return thinroot.Abandoned{}, err
	}

	return abandonRootPool(ctx, cfg, rp, deployment, store, thinpool.Exec)
}

// abandonedPool is the pool cfg names, which an abandon proves gone, and the store its
// origins are in.
func abandonedPool(cfg *config.Config) (*config.RootPoolConfig, error) {
	switch {
	case cfg.Node == nil:
		return nil, errors.New("billet: a root pool is a node's, and this config has no node section")
	case cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Firecracker == nil ||
		cfg.Node.Firecracker.RootPool == nil:
		return nil, errors.New("billet: node.firecracker.root_pool names no pool; keep it naming the pool whose " +
			"drive is gone until it is abandoned, since the abandon proves those devices gone")
	case cfg.Node.Ceph == nil:
		return nil, errors.New("billet: node.ceph is missing; a root pool's origins are clones in the site's cluster")
	}

	return cfg.Node.Firecracker.RootPool, nil
}

func abandonRootPool(ctx context.Context, cfg *config.Config, rp *config.RootPoolConfig, deployment string,
	store thinroot.Store, run thinpool.Runner,
) (thinroot.Abandoned, error) {
	return thinroot.Abandon(ctx, slog.Default(), store, cfg.Node.StateDir, ceph.OriginPrefixFor(deployment,
		cfg.Node.Name), func(ctx context.Context) error {
		return thinpool.ProveGone(ctx, run, rp.Metadata, rp.Data)
	})
}

package app

import (
	"context"
	"errors"
	"fmt"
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
		return poolGone(ctx, cfg.Node.StateDir, rp.Metadata,
			func(ctx context.Context) error { return thinpool.ProveGone(ctx, run, rp.Metadata, rp.Data) },
			func(ctx context.Context) (string, error) { return thinpool.Identity(ctx, run, rp.Metadata) })
	})
}

// poolGone proves the pool the registry under stateDir describes gone: its drive's devices
// gone (proveGone), or the pool at the configured metadata partition another one, its
// identity read and not the one recorded (#1496), which a drive replaced and given a pool of
// its own by `thin-pool init` is. An identity that cannot be read, or none recorded to
// compare it with, proves nothing.
func poolGone(ctx context.Context, stateDir, metadata string, proveGone func(context.Context) error,
	identity func(context.Context) (string, error),
) error {
	goneErr := proveGone(ctx)
	if goneErr == nil {
		return nil
	}

	recorded, found, err := thinroot.ReadPoolIdentity(stateDir)
	if err != nil || !found {
		return errors.Join(goneErr, err)
	}

	there, err := identity(ctx)
	if err != nil {
		return errors.Join(goneErr, fmt.Errorf("which pool the drive at %s holds could not be told: %w",
			metadata, err))
	}

	if there == recorded {
		return goneErr
	}

	return nil
}

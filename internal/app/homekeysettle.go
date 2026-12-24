package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// ErrHomeKeyNotSettled is a compute's home key an operator asked to have recorded revoked, and which is not.
var ErrHomeKeyNotSettled = errors.New("not recorded revoked")

// HomeKeyCluster is a cluster an operator names to ask whether a key is gone from it (#1280).
type HomeKeyCluster struct{ Conf, ID, Keyring string }

// homeKeyReader is what a settlement asks of that cluster: ceph.HomeKeyReader, or a test's.
type homeKeyReader interface {
	Pin(ctx context.Context) (context.Context, string, error)
	Gone(ctx context.Context, place, entity, compute string) error
}

// homeKeyLedger is what a settlement reads and writes of the ledger.
type homeKeyLedger interface {
	ComputeHomes(ctx context.Context, compute string) ([]alloc.ComputeHome, error)
	OwedClosedComputeHomes(ctx context.Context) ([]alloc.ComputeHome, error)
	SettleComputeHome(ctx context.Context, compute, place, by string) (bool, error)
}

// controllerHomeKeys is where the control plane's own homes are and what it names a key there; nil where it
// provisions none on CephFS, so revokes none.
type controllerHomeKeys interface {
	Where(ctx context.Context) (string, error)
	Entity(owner nodeapi.HomeOwner, compute string) string
}

// SettleHomeKey records compute's keys on cluster revoked by an operator's hand (#1280), and answers those it
// recorded and those still owed on another cluster.
//
// ONLY WHAT THE CONTROL PLANE CANNOT DO, AND ONLY ON PROOF. The compute is proved gone; the key is one the
// controller cannot revoke itself, given at a place its homes have left or under a name it no longer makes; and the
// cluster the key was given on, by its own fsid, answers that the key does not exist. A key still there is refused,
// and so is anything that could not be told.
func SettleHomeKey(ctx context.Context, cfg *config.Config, a *alloc.Allocator, ledger LedgerBinding, compute string,
	cluster HomeKeyCluster, by string,
) (settled, elsewhere []alloc.ComputeHome, err error) {
	deployment, err := homesDeployment(cfg.Server.IdentityDir, cfg.Server.DeploymentID)
	if err != nil {
		return nil, nil, err
	}

	if err := ledgerOf(ctx, ledger, deployment); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrHomeKeyNotSettled, err)
	}

	var own controllerHomeKeys

	if cfg.HomesBackend() == config.HomesCephFS {
		homes, err := NewCephFSHomes(*cfg.Server.Workspaces.Homes.CephFS, deployment)
		if err != nil {
			return nil, nil, err
		}
		defer homes.Close()

		own = homes
	}

	// ONE COPY OF THE CONF FOR EVERY QUESTION, as the control plane keeps of its own.
	conf, remove, err := PinnedHomesConf(cluster.Conf)
	if err != nil {
		return nil, nil, err
	}
	defer remove()

	reader, err := ceph.NewHomeKeyReader(conf, cluster.ID, cluster.Keyring)
	if err != nil {
		return nil, nil, err
	}

	return settleHomeKey(ctx, a, own, reader, compute, by)
}

func settleHomeKey(ctx context.Context, a homeKeyLedger, own controllerHomeKeys, reader homeKeyReader,
	compute, by string,
) (settled, elsewhere []alloc.ComputeHome, err error) {
	owed, err := owedAndClosed(ctx, a, compute)
	if err != nil {
		return nil, nil, err
	}

	ctx, fsid, err := reader.Pin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: which cluster was named could not be told: %w", ErrHomeKeyNotSettled, err)
	}

	var here []alloc.ComputeHome

	for _, h := range owed {
		at, err := ceph.HomesPlaceFSID(h.Place)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrHomeKeyNotSettled, err)
		}

		if at == fsid {
			here = append(here, h)
		} else {
			elsewhere = append(elsewhere, h)
		}
	}

	if len(here) == 0 {
		return nil, elsewhere, fmt.Errorf("%w: the cluster named is %s, and compute %s's key was given at %s",
			ErrHomeKeyNotSettled, fsid, compute, elsewhere[0].Place)
	}

	if own != nil {
		if err := notTheControllers(ctx, own, here); err != nil {
			return nil, elsewhere, err
		}
	}

	// EVERY KEY ON THIS CLUSTER PROVED GONE BEFORE ANY IS RECORDED.
	for _, h := range here {
		if err := reader.Gone(ctx, h.Place, h.Entity, compute); err != nil {
			return nil, elsewhere, fmt.Errorf("%w: %w", ErrHomeKeyNotSettled, err)
		}
	}

	for _, h := range here {
		was, err := a.SettleComputeHome(ctx, compute, h.Place, by)
		if err != nil {
			return settled, elsewhere, err
		}

		if was {
			settled = append(settled, h)
		}
	}

	return settled, elsewhere, nil
}

// owedAndClosed is compute's keys still owed, once the ledger says the compute is proved gone.
func owedAndClosed(ctx context.Context, a homeKeyLedger, compute string) ([]alloc.ComputeHome, error) {
	all, err := a.ComputeHomes(ctx, compute)
	if err != nil {
		return nil, err
	}

	owed := slices.DeleteFunc(slices.Clone(all), func(h alloc.ComputeHome) bool { return h.Revoked })

	switch {
	case len(all) == 0:
		return nil, fmt.Errorf("%w: the ledger holds no home key of compute %s", ErrHomeKeyNotSettled, compute)
	case len(owed) == 0:
		return nil, fmt.Errorf("%w: every home key of compute %s is recorded revoked already", ErrHomeKeyNotSettled,
			compute)
	}

	closed, err := a.OwedClosedComputeHomes(ctx)
	if err != nil {
		return nil, err
	}

	if !slices.ContainsFunc(closed, func(h alloc.ComputeHome) bool { return h.Compute == compute }) {
		return nil, fmt.Errorf("%w: compute %s is not proved gone, so its workspace may be running with the key",
			ErrHomeKeyNotSettled, compute)
	}

	return owed, nil
}

// notTheControllers is nil only where the control plane can revoke none of keys itself.
func notTheControllers(ctx context.Context, own controllerHomeKeys, keys []alloc.ComputeHome) error {
	where, err := own.Where(ctx)
	if err != nil {
		return fmt.Errorf("%w: where the control plane's own homes are could not be told, so whether it revokes this "+
			"key itself could not either: %w", ErrHomeKeyNotSettled, err)
	}

	for _, h := range keys {
		if h.Place == where && own.Entity(nodeapi.HomeOwner{Org: h.Org, User: h.User}, h.Compute) == h.Entity {
			return fmt.Errorf("%w: the control plane's homes are at %s, so it revokes client.%s itself; its log says "+
				"why it has not", ErrHomeKeyNotSettled, where, h.Entity)
		}
	}

	return nil
}

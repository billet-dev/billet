package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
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

// UnsettledHomeKey is a compute's key a settlement left owed: on another cluster than the one named, or, where
// Controllers, one the control plane revokes itself.
type UnsettledHomeKey struct {
	alloc.ComputeHome
	Controllers bool
}

// HomeKeySettlement is what became of one compute's owed keys: those recorded revoked, and those left owed.
type HomeKeySettlement struct {
	Settled []alloc.ComputeHome
	Left    []UnsettledHomeKey
}

// SettleHomeKey records compute's keys on cluster revoked by an operator's hand (#1280), and answers those it
// recorded and those it left owed.
//
// ONLY WHAT THE CONTROL PLANE CANNOT DO, AND ONLY ON PROOF. The compute is proved gone; the key is one the
// controller cannot revoke itself, given at a place its homes have left or under a name it no longer makes; and the
// cluster the key was given on, by its own fsid, answers that the key does not exist. A key still there is refused,
// and so is anything that could not be told.
func SettleHomeKey(ctx context.Context, cfg *config.Config, a *alloc.Allocator, ledger LedgerBinding, compute string,
	cluster HomeKeyCluster, by string,
) (HomeKeySettlement, error) {
	deployment, found, err := state.PeekServerDeploymentID(cfg.Server.IdentityDir, cfg.Server.DeploymentID)

	switch {
	case err != nil:
		return HomeKeySettlement{}, fmt.Errorf("%w: this host's deployment identity could not be read: %w", ErrHomeKeyNotSettled,
			err)
	case !found:
		return HomeKeySettlement{}, fmt.Errorf("%w: %s holds no deployment identity, so the ledger cannot be proved this "+
			"deployment's", ErrHomeKeyNotSettled, cfg.Server.IdentityDir)
	}

	bound, err := ledger.DeploymentBinding(ctx)

	switch {
	case err != nil:
		return HomeKeySettlement{}, fmt.Errorf("%w: which deployment the ledger is bound to could not be read: %w",
			ErrHomeKeyNotSettled, err)
	case bound != deployment:
		return HomeKeySettlement{}, fmt.Errorf("%w: the ledger is bound to deployment %q and this host's identity is %s",
			ErrHomeKeyNotSettled, bound, deployment)
	}

	var own controllerHomeKeys

	if cfg.HomesBackend() == config.HomesCephFS {
		homes, err := NewCephFSHomes(*cfg.Server.Workspaces.Homes.CephFS, deployment)
		if err != nil {
			return HomeKeySettlement{}, fmt.Errorf("%w: %w", ErrHomeKeyNotSettled, err)
		}
		defer homes.Close()

		own = homes
	}

	// ONE COPY OF THE CONF FOR EVERY QUESTION, as the control plane keeps of its own.
	conf, remove, err := PinnedHomesConf(cluster.Conf)
	if err != nil {
		return HomeKeySettlement{}, fmt.Errorf("%w: --conf: %w", ErrHomeKeyNotSettled, err)
	}
	defer remove()

	reader, err := ceph.NewHomeKeyReader(conf, cluster.ID, cluster.Keyring)
	if err != nil {
		return HomeKeySettlement{}, fmt.Errorf("%w: %w", ErrHomeKeyNotSettled, err)
	}

	return settleHomeKey(ctx, a, own, reader, compute, by)
}

func settleHomeKey(ctx context.Context, a homeKeyLedger, own controllerHomeKeys, reader homeKeyReader,
	compute, by string,
) (HomeKeySettlement, error) {
	owed, err := owedAndClosed(ctx, a, compute)
	if err != nil {
		return HomeKeySettlement{}, err
	}

	where := ""

	if own != nil {
		if where, err = own.Where(ctx); err != nil {
			return HomeKeySettlement{}, fmt.Errorf("%w: where the control plane's own homes are could not be told, so whether it "+
				"revokes this key itself could not either: %w", ErrHomeKeyNotSettled, err)
		}
	}

	ctx, fsid, err := reader.Pin(ctx)
	if err != nil {
		return HomeKeySettlement{}, fmt.Errorf("%w: which cluster was named could not be told: %w", ErrHomeKeyNotSettled, err)
	}

	var (
		out  HomeKeySettlement
		here []alloc.ComputeHome
	)

	for i := range owed {
		h := owed[i]

		at, err := ceph.HomesPlaceFSID(h.Place)
		if err != nil {
			return HomeKeySettlement{}, fmt.Errorf("%w: %w", ErrHomeKeyNotSettled, err)
		}

		controllers := own != nil && h.Place == where &&
			own.Entity(nodeapi.HomeOwner{Org: h.Org, User: h.User}, h.Compute) == h.Entity

		if controllers || at != fsid {
			out.Left = append(out.Left, UnsettledHomeKey{ComputeHome: h, Controllers: controllers})
		} else {
			here = append(here, h)
		}
	}

	if len(here) == 0 {
		// THE ONE AN OPERATOR CAN STILL SEE TO, where there is one, is what they named the wrong cluster for.
		for i := range out.Left {
			if h := &out.Left[i]; !h.Controllers {
				return out, fmt.Errorf("%w: the cluster named is %s, and compute %s's key was given at %s",
					ErrHomeKeyNotSettled, fsid, compute, h.Place)
			}
		}

		return out, fmt.Errorf("%w: the control plane's homes are at %s, so it revokes client.%s itself; its log "+
			"says why it has not", ErrHomeKeyNotSettled, where, out.Left[0].Entity)
	}

	// EVERY KEY ON THIS CLUSTER PROVED GONE BEFORE ANY IS RECORDED.
	for i := range here {
		if err := reader.Gone(ctx, here[i].Place, here[i].Entity, compute); err != nil {
			return out, fmt.Errorf("%w: %w", ErrHomeKeyNotSettled, err)
		}
	}

	for i := range here {
		was, err := a.SettleComputeHome(ctx, compute, here[i].Place, by)
		if err != nil {
			return out, err
		}

		if was {
			out.Settled = append(out.Settled, here[i])
		}
	}

	return out, nil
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

package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// HomeName is the name this deployment gives owner's home.
func (h *CephFSHomes) HomeName(owner nodeapi.HomeOwner) string {
	return h.homes.Name(agentauth.Owner{Org: owner.Org, User: owner.User})
}

// HomeNames is every home the cluster lists in the homes' group (#1279).
func (h *CephFSHomes) HomeNames(ctx context.Context) ([]string, error) {
	if err := h.conf.ensure(); err != nil {
		return nil, err
	}

	return h.homes.HomeNames(ctx)
}

// HomesClaimed says whether the homes' group holds this deployment's marker (#2436).
func (h *CephFSHomes) HomesClaimed(ctx context.Context) (bool, error) {
	if err := h.conf.ensure(); err != nil {
		return false, err
	}

	ours, err := h.homes.Claimed(ctx)

	return ours, anotherDeployment(err)
}

// anotherDeployment is err in workspacectl's words where it is ceph.ErrAnotherDeployment.
func anotherDeployment(err error) error {
	if errors.Is(err, ceph.ErrAnotherDeployment) {
		return fmt.Errorf("%w: %w", workspacectl.ErrAnotherDeployment, err)
	}

	return err
}

// ClaimHomes puts this deployment's marker in the homes' group where every home there is proved its own (#2436).
// UNFENCED: a controller replaced since names the same deployment, and its marker is its successor's.
func (h *CephFSHomes) ClaimHomes(ctx context.Context, proved func(home string) bool) error {
	if err := h.conf.ensure(); err != nil {
		return err
	}

	return anotherDeployment(h.homes.Claim(ctx, proved, func(context.Context) error { return nil }))
}

// HomeKeys is every key the cluster lists of the home named name (#1279).
func (h *CephFSHomes) HomeKeys(ctx context.Context, name string) (workspacectl.HomeKeys, error) {
	if err := h.conf.ensure(); err != nil {
		return workspacectl.HomeKeys{}, err
	}

	listed, err := h.homes.HomeKeys(ctx, name)

	switch {
	case errors.Is(err, ceph.ErrKeysUnlistable):
		return workspacectl.HomeKeys{}, fmt.Errorf("%w: %w", workspacectl.ErrHomeKeysUnlistable, err)
	case err != nil:
		return workspacectl.HomeKeys{}, err
	}

	out := workspacectl.HomeKeys{Place: listed.Where, Foreign: listed.Foreign}
	for _, k := range listed.Keys {
		out.Keys = append(out.Keys, alloc.HomeKey{Compute: k.Compute, Entity: k.Entity})
	}

	return out, nil
}

// HomeKeysReport is what the homes' cluster lists that the ledger does not account for (#1279).
type HomeKeysReport struct {
	// Unmarked says the store does not say its homes are this deployment's (#2436), nor another's.
	Unmarked bool
	// Unproved are the homes no owner the ledger holds has, by name with how many keys each has: another
	// deployment's, or an owner's the ledger has no record of.
	Unproved []UnprovedHome
	// Forgotten are the keys the controller's next sweep owes their revocation, Uncertain those with no
	// record whose compute the ledger charges, and Foreign those not named as billet names one.
	Forgotten, Uncertain, Foreign []string
	// Unread are the homes whose keys could not be listed or judged, each with why, and Unasked how many
	// were left when the time ran out.
	Unread  []string
	Unasked int
}

// UnprovedHome is a home not proved this deployment's.
type UnprovedHome struct {
	Name string
	Keys int
}

const (
	homeKeysReportBudget = time.Minute
	homeKeysReportBound  = 10 * time.Second
)

// ReportHomeKeys asks the homes' cluster for every home's keys and the ledger for each, changing
// nothing: `billet check`'s account of what the controller's sweep does and leaves. Its ledger must be
// this deployment's, as a removal's must, since the names it proves homes by are made from the
// deployment.
func ReportHomeKeys(ctx context.Context, cfg *config.Config, a *alloc.Allocator, ledger LedgerBinding) (HomeKeysReport,
	error,
) {
	deployment, err := homesDeployment(cfg.Server.IdentityDir, cfg.Server.DeploymentID)
	if err != nil {
		return HomeKeysReport{}, err
	}

	if err := ledgerOf(ctx, ledger, deployment); err != nil {
		return HomeKeysReport{}, err
	}

	homes, err := NewCephFSHomes(*cfg.Server.Workspaces.Homes.CephFS, deployment)
	if err != nil {
		return HomeKeysReport{}, err
	}
	defer homes.Close()

	return reportHomeKeys(ctx, homes, a)
}

func reportHomeKeys(ctx context.Context, homes workspacectl.HomeKeyLister, a *alloc.Allocator) (HomeKeysReport, error) {
	ctx, cancel := context.WithTimeout(ctx, homeKeysReportBudget)
	defer cancel()

	// ANOTHER DEPLOYMENT'S: nothing is swept there, so nothing of a sweep is reported.
	claimed, err := homes.HomesClaimed(ctx)
	if err != nil {
		return HomeKeysReport{}, err
	}

	names, err := homes.HomeNames(ctx)
	if err != nil {
		return HomeKeysReport{}, err
	}

	owners, err := a.HomeOwners(ctx)
	if err != nil {
		return HomeKeysReport{}, err
	}

	ours := workspacectl.HomesOf(homes, owners)

	out := HomeKeysReport{Unmarked: !claimed}

	for i, name := range names {
		if ctx.Err() != nil {
			out.Unasked = len(names) - i

			break
		}

		_, proved := ours[name]

		if err := reportHome(ctx, homes, a, name, proved, &out); err != nil {
			if errors.Is(err, workspacectl.ErrHomeKeysUnlistable) {
				return HomeKeysReport{}, err
			}

			out.Unread = append(out.Unread, fmt.Sprintf("%s: %v", name, err))
		}
	}

	return out, nil
}

func reportHome(ctx context.Context, homes workspacectl.HomeKeyLister, a *alloc.Allocator, name string, proved bool,
	out *HomeKeysReport,
) error {
	ctx, cancel := context.WithTimeout(ctx, homeKeysReportBound)
	defer cancel()

	listed, err := homes.HomeKeys(ctx, name)
	if err != nil {
		return err
	}

	out.Foreign = append(out.Foreign, listed.Foreign...)

	if !proved {
		if len(listed.Keys) > 0 {
			out.Unproved = append(out.Unproved, UnprovedHome{Name: name, Keys: len(listed.Keys)})
		}

		return nil
	}

	judged, err := a.JudgeHomeKeys(ctx, listed.Place, listed.Keys)
	if err != nil {
		return err
	}

	for _, k := range judged.Forgotten {
		out.Forgotten = append(out.Forgotten, k.Entity)
	}

	for _, k := range judged.Uncertain {
		out.Uncertain = append(out.Uncertain, k.Entity)
	}

	return nil
}

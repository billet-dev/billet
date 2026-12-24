package host

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// homesChecker is what checkCephHomes asks: the homes client, or a test's.
type homesChecker interface {
	Check(ctx context.Context) (ceph.HomesReport, error)
}

// checkCephHomes proves, on the control plane's host, what provisioning credential homes
// rests on (server.workspaces.homes.cephfs, #513, #1157): the ceph client, the
// provisioning identity's keyring, and the cluster's answers, failing the check on
// anything it could not prove.
//
// A PREFLIGHT'S CLIENT: it names no deployment (deploymentid.Preflight), because
// Check provisions nothing and names no home.
func checkCephHomes(ctx context.Context, env cli.Env, cfg config.CephFSHomesConfig) error {
	if errs := config.CheckCephFSHomes(cfg, ""); len(errs) > 0 {
		return fmt.Errorf("server.workspaces.homes.cephfs: %w", errors.Join(errs...))
	}

	// THE ceph.conf THE CONTROL PLANE READS AT ITS START, by its rule and as it copies it
	// (app.PinnedHomesConf): conf_path, or /etc/ceph/ceph.conf, never the client's own search
	// path, so what this check asks is the cluster the controller will, through one snapshot.
	pinned, remove, err := app.PinnedHomesConf(cfg.ConfPath)
	if err != nil {
		return fmt.Errorf("server.workspaces.homes.cephfs.conf_path: the homes cluster's ceph.conf cannot be read "+
			"by this account as the control plane reads it at its start: %w", err)
	}

	defer remove()

	cfg.ConfPath = pinned

	h, err := ceph.NewHomes(cfg, deploymentid.Preflight)
	if err != nil {
		return fmt.Errorf("server.workspaces.homes.cephfs: %w", err)
	}

	// THE KEYRING READABLE BY THIS ACCOUNT, said apart from the cluster's refusal: a
	// keyring the service account cannot read reads as an identity the cluster refused.
	if cfg.KeyringPath != "" {
		f, _, err := regularfile.Open(cfg.KeyringPath, regularfile.Options{})
		if err != nil {
			return fmt.Errorf("server.workspaces.homes.cephfs.keyring_path: the provisioning identity's keyring "+
				"cannot be read by this account: %w", err)
		}

		_ = f.Close()
	}

	return reportCephHomes(ctx, env, cfg, h)
}

// owedHomeKeys is what reportOwedHomeKeys asks: the allocator, or a test's.
type owedHomeKeys interface {
	OwedComputeHomes(ctx context.Context) (int64, error)
}

// reportOwedHomeKeys says how many cephfs home keys the ledger holds owed their revocation
// (#1214), whatever the backend now: a key is owed from before it is made until its
// compute is proved gone and the control plane proved it revoked, so a count that stays up
// while no workspace runs is a key held for a store this control plane no longer reaches.
// ADVISORY: it fails nothing, and a ledger it cannot read is said. Where the backend is cephfs none is said too: an
// operator moving a deployment to another volume waits for that line (#2436), and silence would prove nothing.
func reportOwedHomeKeys(ctx context.Context, env cli.Env, a owedHomeKeys, cephfs bool) {
	n, err := a.OwedComputeHomes(ctx)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "homes    could not read the home keys owed their revocation from the ledger: %v\n", err)
	case n > 0:
		fmt.Fprintf(env.Stdout, "homes    %d home keys owed their revocation: each is revoked once its compute is "+
			"proved gone, or at once where a restored ledger forgot it, and one held longer is said in the controller's log "+
			"(billet workspaces homes keys lists them)\n", n)
	case cephfs:
		fmt.Fprintln(env.Stdout, "homes    no home key is owed its revocation")
	}
}

// reportCephHomes prints what the check found, whether or not it passed: a pool's
// quota and the monitors a guest would reach are worth seeing either way.
func reportCephHomes(ctx context.Context, env cli.Env, cfg config.CephFSHomesConfig, h homesChecker) error {
	report, err := h.Check(ctx)

	fmt.Fprintf(env.Stdout, "homes    client.%s -> volume %s, group %s, %s each\n", cfg.User, report.FS,
		report.Group, cfg.Size)

	pools := slices.Sorted(func(yield func(string) bool) {
		for p := range report.PoolQuota {
			if !yield(p) {
				return
			}
		}
	})

	for _, p := range pools {
		quota := "NO QUOTA"
		if q := report.PoolQuota[p]; q > 0 {
			quota = "quota " + config.ByteSize(q).String()
		}

		fmt.Fprintf(env.Stdout, "         data pool %s: %s\n", p, quota)
	}

	// WHICH MONITORS A HOME NAMES: each workspace node holds them to its own
	// node.ceph.homes.public_network, and refuses a home whose guest could not reach them.
	if len(report.Monitors) > 0 {
		fmt.Fprintf(env.Stdout, "         a home names monitors %v, which each workspace node's "+
			"node.ceph.homes.public_network must hold\n", report.Monitors)
	}

	reportHomesHostLoss(env, report.HostLoss)

	// A HOME'S REMOVAL IS ADVISORY (#1465): an identity granted its caps before removal was, or
	// before homes were guarded (#2244), fails nothing, and `billet workspaces homes remove`
	// refuses with the same words. Its homes are made unguarded until its caps are added, which
	// the warning says how to do, the command's output sent nowhere since it is the keyring.
	switch {
	case report.Removal == nil:
	case errors.Is(report.Removal, ceph.ErrRemovalUnavailable):
		mon, mgr := ceph.ProvisioningCaps(report.FS, report.Group)
		fmt.Fprintf(env.Stdout, "homes    WARN home removal is unavailable, and homes are made without their guard: "+
			"client.%s's caps refuse what a removal needs (%v); the host role's ceph-homes tasks grant it, or, on a "+
			"host that administers the cluster: ceph auth caps client.%s mon '%s' mgr '%s' > /dev/null\n", cfg.User,
			report.Removal, cfg.User, mon, mgr)
	default:
		fmt.Fprintf(env.Stdout, "homes    WARN could not tell whether a home can be removed: %v\n", report.Removal)
	}

	if err != nil {
		return fmt.Errorf("server.workspaces.homes.cephfs: this control plane cannot prove a credential home would "+
			"be confined to its owner: %w", err)
	}

	return nil
}

// reportHomesHostLoss says how many copies the homes' pools keep and what losing one host would do to them
// (#1156). ADVISORY, as the image and cache pools' replication is (ADR-003): how many copies to keep is the
// operator's decision, and what it costs is what this says.
func reportHomesHostLoss(env cli.Env, loss ceph.HomesHostLoss) {
	if !loss.Judged {
		fmt.Fprintf(env.Stdout, "homes    WARN could not tell what losing a host would do to the homes: it was not judged\n")

		return
	}

	for _, p := range loss.Pools {
		apart := "on what could not be told"
		if p.Apart != "" {
			apart = "each on another " + p.Apart
		}

		fmt.Fprintf(env.Stdout, "         pool %s: size %d, min_size %d, copies %s\n", p.Name, p.Size, p.MinSize, apart)
	}

	for _, why := range loss.Lost {
		fmt.Fprintf(env.Stdout, "homes    WARN losing one host could lose homes for good: %s\n", why)
	}

	for _, why := range loss.Stopped {
		fmt.Fprintf(env.Stdout, "homes    WARN losing one host could stop homes until it is back: %s\n", why)
	}

	if loss.Unread != nil {
		fmt.Fprintf(env.Stdout, "homes    WARN could not tell all of what losing a host would do to the homes: %v\n",
			loss.Unread)
	}

	fmt.Fprintf(env.Stdout, "         billet keeps no copy of a home outside this cluster, so losing the cluster loses them\n")
}

// reportHomesVolume says a homes' volume no deployment has marked, which fails nothing: every volume from before
// there were markers is one until the controller marks it (#2436).
func reportHomesVolume(env cli.Env, cfg *config.CephFSHomesConfig, marked bool) {
	if marked {
		return
	}

	fmt.Fprintf(env.Stdout, "homes    volume %s, group %s is not marked as this deployment's yet, so another "+
		"configured with it would not be refused: the controller marks it on a first home or an hourly sweep, and "+
		"only while every home there is an owner's its ledger knows (docs/operating/credential-homes.md, One "+
		"volume for each deployment)\n", cfg.FS, cfg.Group)
}

// maxHomeKeysNamed bounds how many of one kind of line reportHomeKeys prints.
const maxHomeKeysNamed = 50

// reportHomeKeys says which keys the homes' cluster lists that the ledger does not account for, and
// what becomes of each kind (#1279). ADVISORY: it fails nothing, since every one reaches only the home it
// is a key of.
func reportHomeKeys(env cli.Env, cfg *config.CephFSHomesConfig, r app.HomeKeysReport, err error) {
	const page = "docs/operating/credential-homes.md, After a ledger restore"

	switch {
	case errors.Is(err, workspacectl.ErrHomeKeysUnlistable):
		mon, mgr := ceph.ProvisioningCaps(cfg.FS, cfg.Group)
		fmt.Fprintf(env.Stdout, "homes    WARN a key a restored ledger forgot would not be found: client.%s's caps "+
			"do not list a home's keys; on a host that administers the cluster: ceph auth caps client.%s mon '%s' mgr '%s' > /dev/null\n", cfg.User, cfg.User, mon, mgr)

		return
	case err != nil:
		fmt.Fprintf(env.Stdout, "homes    WARN could not tell whether the ledger accounts for every home key: %v\n", err)

		return
	}

	named := func(lines []string) {
		for _, l := range lines[:min(len(lines), maxHomeKeysNamed)] {
			fmt.Fprintf(env.Stdout, "         %s\n", l)
		}

		if more := len(lines) - maxHomeKeysNamed; more > 0 {
			fmt.Fprintf(env.Stdout, "         and %d more\n", more)
		}
	}

	if n := len(r.Forgotten); n > 0 {
		fmt.Fprintf(env.Stdout, "homes    %d home keys a restored ledger forgot: the controller's next hourly sweep "+
			"records each owed its revocation, and revokes it\n", n)
		named(r.Forgotten)
	}

	if n := len(r.Unproved); n > 0 {
		lines := make([]string, 0, n)
		for _, h := range r.Unproved {
			lines = append(lines, fmt.Sprintf("%s: %d keys", h.Name, h.Keys))
		}

		fmt.Fprintf(env.Stdout, "homes    WARN %d homes with keys are not proved this deployment's: each is another "+
			"deployment's, or an owner's the ledger has no record of, so billet revokes none of their keys. To "+
			"revoke one by hand, first prove whose it is and its workspace gone (%s)\n", n, page)
		named(lines)
	}

	if n := len(r.Uncertain); n > 0 {
		fmt.Fprintf(env.Stdout, "homes    WARN %d home keys the ledger does not account for are of computes it "+
			"still charges, or that its records contradict, so whether each is in use could not be told and none is "+
			"revoked (%s)\n", n, page)
		named(r.Uncertain)
	}

	if n := len(r.Foreign); n > 0 {
		fmt.Fprintf(env.Stdout, "homes    WARN %d keys of homes were made outside billet, which never revokes them\n", n)
		named(r.Foreign)
	}

	if n := len(r.Unread); n > 0 {
		fmt.Fprintf(env.Stdout, "homes    WARN the keys of %d homes could not be told\n", n)
		named(r.Unread)
	}

	if r.Unasked > 0 {
		fmt.Fprintf(env.Stdout, "homes    WARN %d homes' keys were not asked for in the time this check allows\n",
			r.Unasked)
	}
}

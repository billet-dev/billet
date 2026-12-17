package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeending"
	"github.com/billet-dev/billet/internal/state"
)

// NodeForgetRoot is `billet node forget-root LEASE` (#1383): forget the root disk a lease's lifecycle
// record keeps for a store that is not this node's, once it is removed in that store by hand or the
// store is gone for good. Under the node's state directory's lock, the node proved stopped and drained
// by its own ending record, it marks the root released and nothing else, discards nothing anywhere,
// and says the store it was kept for; the node's next start finishes the lease's cleanup.
func NodeForgetRoot(ctx context.Context, env cli.Env, args []string) error {
	return nodeForgetRoot(ctx, env, args, app.ForgetRoot)
}

// nodeForgetRoot is NodeForgetRoot over forget, which a test steers.
func nodeForgetRoot(ctx context.Context, env cli.Env, args []string,
	forget func(context.Context, *config.Config, string) (string, error),
) error {
	flags := cli.NewFlagSet("billet node forget-root", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)

	lease, err := cli.ParseWithName(flags, args)
	if err != nil {
		return err
	}

	if lease == "" {
		return errors.New("billet node forget-root: name the one lease whose root disk to forget, as the " +
			"node's log or a refused Destroy names it")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if cfg.Node == nil {
		return errors.New("billet node forget-root: a root disk is a node's, and this config has no node section")
	}

	lock, err := state.LockNodeStateDir(cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet node forget-root: %w", err)
	}

	defer func() {
		if err := lock.Release(); err != nil {
			fmt.Fprintf(env.Stderr, "billet: release the node state directory's lock: %v\n", err)
		}
	}()

	// STOPPED AND DRAINED, as its own ending record says: nothing of the lease runs, and no cleanup of
	// it is under way.
	if j := nodeEndings().JudgeStop(ctx, cfg, "", true); j.Verdict != nodeending.Proved {
		return fmt.Errorf("billet node forget-root: the node is not proved stopped and drained (%s): %s; "+
			"drain it and stop it first (`billet drain`, then `systemctl stop %s`)", j.Answer, j.Why, nodeUnit)
	}

	store, err := forget(ctx, cfg, lease)
	if err != nil {
		return fmt.Errorf("billet node forget-root: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "Forgot the root disk of %s, kept for %s. Nothing was discarded, and billet "+
		"will never discard it now: if the disk %s is still in that store, remove it there by hand. The node's "+
		"next start finishes the lease's cleanup.\n", lease, store, lease)

	return err
}

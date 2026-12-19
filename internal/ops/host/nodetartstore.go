package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/provider/tart"
	"github.com/billet-dev/billet/internal/state"
)

// NodeTartStore is `billet node tart-store accept` (#1460): record the tart store the configuration names as the
// node's, once nothing of billet's is proved to run from the store it last used, and say which proof that was.
// A node refuses to start on any store but the one it recorded, so this is how a node moves to another drive or
// is given a store where its old drive was. --if-stopped answers a running node as nothing to accept, since a node
// runs only on the store it recorded; the role asks it before every start.
func NodeTartStore(ctx context.Context, env cli.Env, args []string) error {
	return nodeTartStore(ctx, env, args, tart.AcceptStore, tart.AccountHome)
}

// nodeTartStore is NodeTartStore over accept and the account's home, which a test steers.
func nodeTartStore(ctx context.Context, env cli.Env, args []string,
	accept func(context.Context, string, config.TartConfig, string, ...tart.Option) (tart.AcceptedStore, error),
	accountHome func() (string, error),
) error {
	if len(args) == 0 || args[0] != "accept" {
		return errors.New("billet node tart-store: the one subcommand is accept")
	}

	flags := cli.NewFlagSet("billet node tart-store accept", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)
	ifStopped := flags.Bool("if-stopped", false,
		"answer a running node as nothing to accept, since a node runs only on the store it recorded")

	if err := cli.Parse(flags, args[1:]); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if cfg.Node == nil || cfg.Node.Provider != config.ProviderTart {
		return errors.New("billet node tart-store accept: a tart store is a tart node's, and this config names none")
	}

	// THE STATE DIRECTORY DURABLE, its entries named in their parents, before a record in it is acknowledged, as the
	// node's own start makes it.
	if err := (durablefile.Installer{}).MkdirAll(cfg.Node.StateDir, 0o750); err != nil {
		return fmt.Errorf("billet node tart-store accept: the node's state directory: %w", err)
	}

	// NO NODE PROCESS RUNS ON THIS STATE DIRECTORY while this holds its lock: the node holds it for its life, so
	// nothing reads the record while it changes and no guest is launched meanwhile.
	lock, err := state.LockNodeStateDir(cfg.Node.StateDir)
	if errors.Is(err, state.ErrNodeStateLocked) && *ifStopped {
		_, err = fmt.Fprintln(env.Stdout, "The node is running, so on the tart store it recorded; nothing to accept.")

		return err
	}

	if errors.Is(err, state.ErrNodeStateLocked) {
		return errors.New("billet node tart-store accept: the node is running; stop it first (`billet local down`)")
	}

	if err != nil {
		return fmt.Errorf("billet node tart-store accept: %w", err)
	}

	defer func() {
		if err := lock.Release(); err != nil {
			fmt.Fprintf(env.Stderr, "billet: release the node state directory's lock: %v\n", err)
		}
	}()

	// A STORE NOT YET RECORDED IS THE NODE'S OWN START'S TO RECORD, under its stronger proof, when this is asked
	// before every start: only an operator's accept records one in its place.
	if *ifStopped {
		recorded, err := tart.HasStoreRecord(cfg.Node.StateDir)
		if err != nil {
			return fmt.Errorf("billet node tart-store accept: %w", err)
		}

		if !recorded {
			_, err = fmt.Fprintln(env.Stdout, "The node has no record of its tart store yet; its start records "+
				"its first, so there is nothing to accept.")

			return err
		}
	}

	var tartCfg config.TartConfig
	if cfg.Node.Tart != nil {
		tartCfg = *cfg.Node.Tart
	}

	home, err := accountHome()
	if err != nil {
		return fmt.Errorf("billet node tart-store accept: %w", err)
	}

	got, err := accept(ctx, deploymentid.Preflight, tartCfg, cfg.Node.StateDir,
		tart.WithAccountLock(tart.AccountStoreLock(home)), tart.WithDefaultStore(tart.AccountDefaultStore(home)))
	if err != nil {
		return fmt.Errorf("billet node tart-store accept: %w", err)
	}

	if got.Nothing {
		_, err = fmt.Fprintf(env.Stdout, "%s is this node's tart store already; nothing to accept.\n",
			got.Record.Store)

		return err
	}

	_, err = fmt.Fprintf(env.Stdout, "Accepted %s as this node's tart store, in place of %s, %s (recorded as %q). "+
		"Run `billet images pull` and `billet images verify <image>` for each @verified image before the node "+
		"takes work: nothing of the old store was carried over.\n",
		got.Record.Store, got.Old, proofWords(got.Record.Proof), got.Record.Proof)

	return err
}

// proofWords says a store's proof in the operator's words.
func proofWords(proof string) string {
	switch proof {
	case tart.StoreProofOldStoreID:
		return "proved by reading that store by its recorded id and finding no guest of billet's in it"
	case tart.StoreProofNoGuest:
		return "proved by the host's whole process table showing no guest of billet's running, since that store " +
			"could not be read as itself"
	default:
		return "on its first start"
	}
}

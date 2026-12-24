package workspaces

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// homeKeys is `billet workspaces homes keys`: the CephFS home keys still owed their revocation, or, with --settled,
// those an operator revoked by hand and had recorded (#1280).
func homeKeys(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces homes keys", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	settled := fs.Bool("settled", false, "the keys settled by hand, newest first, instead of those still owed")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	if *settled {
		keys, err := a.SettledComputeHomes(ctx, listLimit)
		if err != nil {
			return err
		}

		if len(keys) == 0 {
			fmt.Fprintln(env.Stdout, "No home key was settled by hand.")
		}

		for i := range keys {
			k := &keys[i]
			fmt.Fprintf(env.Stdout, "%s  owner %d/%d  %s\n  client.%s\n  revoked %s by %s\n", k.Compute, k.Org, k.User,
				k.Place, k.Entity, k.RevokedAt, k.RevokedBy)
		}

		if len(keys) == listLimit {
			fmt.Fprintf(env.Stdout, "These are the newest %d.\n", listLimit)
		}

		return nil
	}

	keys, err := a.AllOwedComputeHomes(ctx)
	if err != nil {
		return err
	}

	if len(keys) == 0 {
		fmt.Fprintln(env.Stdout, "No home key is owed its revocation.")

		return nil
	}

	for i := range keys {
		k := &keys[i]

		compute := "compute " + string(k.Phase)

		switch {
		case k.Phase == "":
			compute = "compute not in the ledger"
		case k.Phase.Charged():
			compute += ": in use, or not proved gone"
		}

		fmt.Fprintf(env.Stdout, "%s  owner %d/%d  %s\n  client.%s\n  recorded %s, %s\n", k.Compute, k.Org, k.User,
			k.Place, k.Entity, k.RecordedAt, compute)
	}

	fmt.Fprintln(env.Stdout, "The control plane revokes each itself once its compute is proved gone, where its homes "+
		"are still at the key's place. Revoke one given anywhere else by hand on its own cluster, then record it with "+
		"`billet workspaces homes settle-key <compute> --conf PATH --by NAME`.")

	return nil
}

// settleHomeKey is `billet workspaces homes settle-key`: a compute's key an operator revoked by hand on a cluster
// the control plane no longer reaches, recorded revoked once that cluster says it is gone (#1280).
func settleHomeKey(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces homes settle-key", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	conf := fs.String("conf", "", "the ceph.conf of the cluster the key was given on (required)")
	id := fs.String("id", "admin", "the cephx identity to ask as, without `client.`: it needs only to read the key")
	keyring := fs.String("keyring", "", "that identity's keyring (default: where the ceph client looks for it)")
	by := fs.String("by", "", "the operator who revoked the key, recorded with it (required)")

	compute, err := oneID(fs, args, "billet workspaces homes settle-key <compute> --conf PATH --by NAME")
	if err != nil {
		return err
	}

	switch {
	case strings.TrimSpace(*conf) == "":
		return errors.New("name the cluster the key was given on: pass --conf PATH, its ceph.conf")
	case strings.TrimSpace(*id) == "":
		return errors.New("--id names no identity")
	case strings.TrimSpace(*by) == "":
		return errors.New("a key settled by hand names who revoked it: pass --by NAME")
	}

	if err := requireOperator(*by); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	a, db, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	settled, elsewhere, err := app.SettleHomeKey(ctx, cfg, a, db, compute,
		app.HomeKeyCluster{Conf: *conf, ID: *id, Keyring: *keyring}, operatorName(*by))

	for i := range settled {
		fmt.Fprintf(env.Stdout, "Recorded client.%s revoked: its cluster says it does not exist.\n", settled[i].Entity)
	}

	if err != nil {
		return err
	}

	if len(settled) == 0 {
		fmt.Fprintf(env.Stdout, "Compute %s's key was recorded revoked while this ran; nothing was changed.\n", compute)
	}

	for i := range elsewhere {
		fmt.Fprintf(env.Stdout, "Still owed: client.%s, given at %s; settle it with that cluster's --conf.\n",
			elsewhere[i].Entity, elsewhere[i].Place)
	}

	return nil
}

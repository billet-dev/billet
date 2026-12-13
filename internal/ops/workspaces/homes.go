package workspaces

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// homes is `billet workspaces homes`: a person's credential home, removed when they leave
// (#1465).
func homes(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("billet workspaces homes: try remove or removals")
	}

	switch args[0] {
	case "remove":
		return removeHome(ctx, env, args[1:])
	case "removals":
		return homeRemovals(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown workspaces homes command %q; try remove or removals", args[0])
}

// ownerFlags are an owner named by GitHub's numeric ids, never a login: a person who left
// may have no login GitHub still resolves, and another may have taken theirs.
func ownerFlags(fs *flag.FlagSet) (*int64, *int64) {
	return fs.Int64("org", 0, "the owner's GitHub organisation, by its numeric id (required)"),
		fs.Int64("user", 0, "the owner's GitHub user, by their numeric id (required)")
}

func requireOwner(org, user int64) error {
	if org <= 0 || user <= 0 {
		return errors.New("name the owner by GitHub's numeric ids: --org ID --user ID (a workspace's show names them)")
	}

	return nil
}

// removeHome is `billet workspaces homes remove`.
func removeHome(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces homes remove", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	org, user := ownerFlags(fs)
	by := fs.String("by", "", "the operator removing it, recorded with the removal (required)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if err := requireOwner(*org, *user); err != nil {
		return err
	}

	if strings.TrimSpace(*by) == "" {
		return errors.New("a home's removal names who removed it: pass --by NAME")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	removal, err := app.RemoveHome(ctx, cfg, a, *org, *user, operatorName(*by))

	switch {
	case err != nil && removal.ID != "":
		return fmt.Errorf("removal %s of owner %d/%d's home is open, and nothing is reported removed; run this "+
			"again once the cluster answers: %w", removal.ID, *org, *user, err)
	case err != nil:
		return err
	}

	fmt.Fprintf(env.Stdout, "Removed owner %d/%d's home (removal %s): %s.\n", *org, *user, removal.ID,
		removal.Detail)

	return nil
}

// homeRemovals is `billet workspaces homes removals`: an owner's removals, newest first.
func homeRemovals(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces homes removals", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	org, user := ownerFlags(fs)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if err := requireOwner(*org, *user); err != nil {
		return err
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	removals, err := a.HomeRemovals(ctx, *org, *user, listLimit)
	if err != nil {
		return err
	}

	if len(removals) == 0 {
		fmt.Fprintf(env.Stdout, "No removal of owner %d/%d's home is recorded.\n", *org, *user)

		return nil
	}

	for _, r := range removals {
		state := "removed " + r.FinishedAt
		if r.Open {
			state = "OPEN (not proved done)"
		}

		fmt.Fprintf(env.Stdout, "%s  %s  asked %s by %s  %s\n  %s\n", r.ID, r.Backend, r.RequestedAt, r.RequestedBy,
			state, dash(r.Detail))
	}

	return nil
}

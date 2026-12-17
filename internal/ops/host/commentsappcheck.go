package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// checkCommentsApp proves a target's comments App (#519) as checkWorkspacesApp proves its workspaces App,
// and answers a verdict `billet check` fails on, or nil: a verdict is fatal, could-not-tell is said, and an
// absent key is said and fails nothing, since nothing but a comment reads it and no runner may stop for it.
func checkCommentsApp(ctx context.Context, keys *keyReadBudget, env cli.Env, cfg *config.Config, target config.GitHubTarget,
	skipNetwork bool,
) error {
	c, ok := cfg.CommentsAppOf(target.Name)
	if !ok {
		return nil
	}

	// A BROKER HOLDS ITS KEY (ADR-025's amendment, #2149): the broker proves the installation and mints.
	if cfg.Server != nil && cfg.Server.TokenBroker != nil {
		return checkSecondAppThroughBroker(ctx, env, cfg, target, "comments", c.AppID, c.InstallationID, skipNetwork)
	}

	where := app.CommentsKeyLocation(cfg, target.Name)

	fmt.Fprintf(env.Stdout, "comments app %d, installation %d, key %s\n", c.AppID, c.InstallationID, where)

	// A STORE'S KEY IS A NETWORK READ, which maintenance asks of nothing.
	if skipNetwork && cfg.Server != nil && cfg.Server.IdentityBackendKind() == config.IdentitySSM {
		fmt.Fprintf(env.Stdout, "comments    (its key in the store and verification skipped during maintenance)\n")

		return nil
	}

	// BOUNDED by what is left of the budget every optional key's read in this check shares.
	readCtx, cancelRead := keys.start(ctx)
	key, err := app.ResolveCommentsAppKey(readCtx, cfg, target.Name)
	cancelRead()

	switch {
	case errors.Is(err, app.ErrAppKeyMissing):
		fmt.Fprintf(env.Stdout, "comments    key missing at %s: no pull request is commented on until it is "+
			"replaced (%s)\n", where, missingKeyRemedy(cfg, "--comments", target.Name))

		return nil
	case errors.Is(err, app.ErrAppKeyUnread):
		// COULD-NOT-TELL, never a failure: the key is optional to everything but this App, and a store
		// that did not answer says nothing of it.
		fmt.Fprintf(env.Stdout, "comments    UNVERIFIED: %v\n", err)

		return nil
	case err != nil:
		fmt.Fprintf(env.Stdout, "comments    FAILED: %v\n", err)

		return fmt.Errorf("target %s's comments App key: %w", target.Name, err)
	case skipNetwork:
		fmt.Fprintf(env.Stdout, "comments    (verification skipped during maintenance)\n")

		return nil
	}

	inst, err := github.VerifyCommentsAppAt(ctx, nil, app.GitHubAPIBase, c.AppID, key, app.GitHubTargetOf(target),
		c.InstallationID)

	switch {
	case errors.Is(err, github.ErrAppUnverifiable):
		fmt.Fprintf(env.Stdout, "comments    UNVERIFIED: %v\n", err)

		return nil
	case err != nil:
		fmt.Fprintf(env.Stdout, "comments    FAILED: %v\n", err)

		return fmt.Errorf("target %s's comments App: %w", target.Name, err)
	}

	fmt.Fprintf(env.Stdout, "comments    verified: installation %d on %s, exactly pull requests write with "+
		"metadata read; it may comment on the repositories it is installed on\n", inst.ID, target.Path())

	return nil
}

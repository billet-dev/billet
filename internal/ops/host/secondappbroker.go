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

// checkSecondAppThroughBroker asks the deployment's token broker for a target's second App's read
// token (ADR-025's amendment, #2149), which the broker mints only once it has proved the installation
// holds exactly that App's permissions: a refusal is a verdict `billet check` fails on, a broker or
// GitHub that did not answer is could-not-tell, said and not failed, as a key's verification is.
func checkSecondAppThroughBroker(ctx context.Context, env cli.Env, cfg *config.Config, target config.GitHubTarget,
	label string, appID, installationID int64, skipNetwork bool,
) error {
	fmt.Fprintf(env.Stdout, "%s app %d, installation %d, its key held by the token broker\n", label, appID,
		installationID)

	if skipNetwork {
		fmt.Fprintf(env.Stdout, "%s  (verification skipped during maintenance)\n", label)

		return nil
	}

	cred, err := app.TargetCredentialOf(ctx, cfg, target)
	if err != nil {
		fmt.Fprintf(env.Stdout, "%s  FAILED: the token broker's client: %v\n", label, err)

		return fmt.Errorf("target %s's %s App: the token broker's client: %w", target.Name, label, err)
	}

	tok, err := cred.Broker.Tokens(app.GitHubTargetOf(target), appID, installationID).InstallationToken(ctx)
	if err == nil {
		err = github.CheckSecondAppReadToken(tok)
	}

	switch {
	case errors.Is(err, github.ErrTokenUnavailable), github.Undecided(err):
		fmt.Fprintf(env.Stdout, "%s  UNVERIFIED: %v\n", label, err)

		return nil
	case err != nil:
		fmt.Fprintf(env.Stdout, "%s  FAILED: %v\n", label, err)

		return fmt.Errorf("target %s's %s App through the token broker: %w", target.Name, label, err)
	}

	fmt.Fprintf(env.Stdout, "%s  verified through the token broker: it minted installation %d's read token "+
		"under the App's registration there, whose kind the broker checks at every repository token\n", label,
		installationID)

	return nil
}

package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// checkWorkspacesApp proves a target's workspaces App the way its runner App is
// proved (#512), and answers a verdict `billet check` fails on, or nil.
//
// A VERDICT IS FATAL: an App holding more than a workspace needs falsifies the
// credential-isolation claim whether or not a workspace ever runs, and one holding
// less refuses every workspace token. COULD-NOT-TELL IS ADVISORY, as the runner
// App's is. AND AN ABSENT KEY IS SAID, NOT FAILED: nothing reads it until a
// workspace is created, so its absence (a restored host, whose archive does not
// carry it, #991) refuses workspaces and nothing else, and the runners must not
// stop for it.
func checkWorkspacesApp(ctx context.Context, keys *keyReadBudget, env cli.Env, cfg *config.Config, target config.GitHubTarget,
	skipNetwork bool,
) error {
	w := target.WorkspacesApp
	if w == nil {
		return nil
	}

	// A BROKER HOLDS ITS KEY (ADR-025's amendment, #2149): the broker proves the installation and mints.
	if cfg.Server != nil && cfg.Server.TokenBroker != nil {
		return checkSecondAppThroughBroker(ctx, env, cfg, target, "workspaces", w.AppID, w.InstallationID,
			skipNetwork)
	}

	where := app.WorkspacesKeyLocation(cfg, target)

	fmt.Fprintf(env.Stdout, "workspaces app %d, installation %d, key %s\n", w.AppID, w.InstallationID, where)

	// A STORE'S KEY IS A NETWORK READ, which maintenance asks of nothing.
	if skipNetwork && cfg.Server != nil && cfg.Server.IdentityBackendKind() == config.IdentitySSM {
		fmt.Fprintf(env.Stdout, "workspaces  (its key in the store and verification skipped during maintenance)\n")

		return nil
	}

	// BOUNDED by what is left of the budget every optional key's read in this check shares.
	readCtx, cancelRead := keys.start(ctx)
	key, err := app.ResolveWorkspacesAppKey(readCtx, cfg, target)
	cancelRead()

	switch {
	case errors.Is(err, app.ErrAppKeyMissing):
		fmt.Fprintf(env.Stdout, "workspaces  key missing at %s: workspaces are refused until it is replaced "+
			"(%s)\n", where, missingKeyRemedy(cfg, "--workspaces", target.Name))

		return nil
	case errors.Is(err, app.ErrAppKeyUnread):
		// COULD-NOT-TELL, never a failure: the key is optional to everything but this App, and a store
		// that did not answer says nothing of it.
		fmt.Fprintf(env.Stdout, "workspaces  UNVERIFIED: %v\n", err)

		return nil
	case err != nil:
		fmt.Fprintf(env.Stdout, "workspaces  FAILED: %v\n", err)

		return fmt.Errorf("target %s's workspaces App key: %w", target.Name, err)
	case skipNetwork:
		fmt.Fprintf(env.Stdout, "workspaces  (verification skipped during maintenance)\n")

		return nil
	}

	inst, err := github.VerifyWorkspacesAppAt(ctx, nil, app.GitHubAPIBase, w.AppID, key, app.GitHubTargetOf(target),
		w.InstallationID)

	switch {
	case errors.Is(err, github.ErrAppUnverifiable):
		fmt.Fprintf(env.Stdout, "workspaces  UNVERIFIED: %v\n", err)

		return nil
	case err != nil:
		fmt.Fprintf(env.Stdout, "workspaces  FAILED: %v\n", err)

		return fmt.Errorf("target %s's workspaces App: %w", target.Name, err)
	}

	members := ""
	if inst.Permissions["members"] == "read" {
		members = ", and members read, which it may hold"
	}

	fmt.Fprintf(env.Stdout, "workspaces  verified: installation %d on %s, exactly contents and pull requests "+
		"write with metadata read%s\n", inst.ID, target.Path(), members)

	return nil
}

// missingKeyRemedy says how a second App's missing key is put back: under an identity store, a
// copy saved beside the config published with store-key, or a new key generated on the App's
// page; under the file backend, its copy in a backup that carried it (#991), or a new key
// written to its path.
func missingKeyRemedy(cfg *config.Config, flag, target string) string {
	if cfg.Server != nil && cfg.Server.IdentityBackendKind() == config.IdentitySSM {
		return fmt.Sprintf("publish a saved copy with `billet github-app store-key %s --config <billet.yaml> "+
			"--target %s --from <file>`, or generate a new key on the App's settings page and publish that", flag,
			target)
	}

	return "copy it from a backup that carried it (its github-second-apps/ entry, " +
		"owned by the service account, mode 0600), or generate a new key on the App's settings page and " +
		"write it there"
}

// secondKeyRead bounds a second App's key's read from the identity store in a check.
const secondKeyRead = 20 * time.Second

// keyReadBudget is the time every optional key's read from the store in one check may take
// together, spent only while a read runs.
type keyReadBudget struct{ left time.Duration }

// start is a context for one read, bounded by what is left; its cancel charges the read's time.
func (b *keyReadBudget) start(ctx context.Context) (context.Context, context.CancelFunc) {
	if b == nil {
		return context.WithCancel(ctx)
	}

	begun := time.Now()
	read, cancel := context.WithTimeout(ctx, max(b.left, 0))

	return read, func() {
		cancel()
		b.left -= time.Since(begun)
	}
}

package setup

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/app"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsssm"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// publishAppKey puts a GitHub App private key into this deployment's identity
// store, and refuses to replace one.
//
// NO-OVERWRITE IS THE WHOLE CONTRACT, and it is the same one reserveKeyFile
// enforces on a filesystem. GitHub issues an App private key exactly once and
// there is no re-issue, so a publication that could replace something is a
// publication that can destroy the only copy of a credential. Parameter Store has
// conditional create natively, which is why this is three lines rather than the
// four review rounds the file path took.
func publishAppKey(ctx context.Context, cfg *config.Config, target config.GitHubTarget, pem []byte) error {
	ssm := cfg.Server.IdentitySSM()
	if ssm == nil {
		return errors.New(
			"this deployment does not keep its App key in an identity store")
	}

	name := app.KeyPath(ssm, target)

	_, err := awsssm.New(ssm.Region, awscreds.Default()).Put(ctx, name, string(pem), awsssm.PutOptions{
		Overwrite: false,
		KMSKeyID:  ssm.KMSKeyID,
		Description: "billet GitHub App private key; GitHub issues this once and cannot " +
			"re-issue it, so do not delete it while the deployment exists",
	})

	switch {
	case errors.Is(err, awsssm.ErrAlreadyExists):
		return fmt.Errorf(
			"%s already holds a value, and billet will not replace it: a GitHub App private "+
				"key is issued once and cannot be re-issued, so overwriting one destroys the "+
				"only copy. If that value is a key this deployment no longer uses, remove it "+
				"deliberately and run this again", name)
	case err != nil:
		return fmt.Errorf("publish the App key to %s: %w", name, err)
	}

	return nil
}

// githubAppStoreKey publishes an App key that is already on disk.
//
// IT EXISTS FOR ONE RECOVERY, and that recovery is the reason the onboarding
// writes a local copy first. `billet github-app create` on a store-backed
// deployment saves the key to a file and THEN publishes it; if the publish fails
// — expired credentials, an IAM policy without ssm:PutParameter, a KMS key the
// role cannot use — the App is registered and its unrepeatable key is on disk
// with nowhere to go. Without this, the only way forward would be creating a
// SECOND App.
//
// It reads through the same validating reader the file backend uses, so a value
// that is not a key is refused here rather than at the first token mint.
func githubAppStoreKey(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet github-app store-key", env.Stdout)
	from := fs.String("from", "", "the file holding the App private key")
	configPath := fs.String("config", "", "path to billet.yaml")
	targetName := fs.String("target", "", "the target this key belongs to (default: the only one)")
	workspaces := fs.Bool("workspaces", false, "the key is the target's workspaces App's")
	comments := fs.Bool("comments", false, "the key is the target's comments App's")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *from == "" {
		return errors.New("billet github-app store-key --from <path to the App private key>")
	}

	if *workspaces && *comments {
		return errors.New("--workspaces and --comments name two Apps; publish one key at a time")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	if cfg.Server.TokenBroker != nil {
		return fmt.Errorf("this deployment holds no App key: server.token_broker says the broker at %s does, "+
			"so that is where this one belongs", cfg.Server.TokenBroker.URL)
	}

	if cfg.Server.IdentityBackendKind() != config.IdentitySSM {
		return fmt.Errorf(
			"this deployment keeps its App key as a file (server.identity.backend is %s), so "+
				"there is nothing to publish it to. github.private_key_path is where it goes",
			cfg.Server.IdentityBackendKind())
	}

	target, err := app.TargetByName(cfg, *targetName)
	if err != nil {
		return err
	}

	// A SECOND APP IS THE TARGET'S OWN, never shared through `app`: the target must declare it.
	if *workspaces || *comments {
		k := workspacesApp
		if *comments {
			k = commentsApp
		}

		if _, has := k.of(cfg, target.Name); !has {
			return fmt.Errorf("target %s declares no %s; create one with `billet github-app create %s`", target.Name,
				k.noun, k.flag)
		}

		pem, err := github.ReadPrivateKeyFile(*from)
		if err != nil {
			return err
		}

		if err := publishSecondKey(ctx, cfg, k, target.Name, pem); err != nil {
			return err
		}

		fmt.Fprintf(env.Stdout, "Published the %s private key to AWS Parameter Store %s\n", k.noun,
			k.keyParam(cfg.Server.IdentitySSM(), target.Name))
		fmt.Fprintf(env.Stdout, "\nThe copy at %s is now a second copy of an unrepeatable credential.\n"+
			"Remove it once `billet check` reports this deployment healthy.\n", *from)

		return nil
	}

	// A TARGET SHARING ANOTHER'S APP HAS NO KEY OF ITS OWN to publish: its key is
	// its holder's, and publishing under the sharer's name would be publishing the
	// holder's parameter on the strength of a name that does not own it.
	if !target.HoldsOwnApp() {
		return fmt.Errorf("target %s is served by target %s's App and holds no key of its own; publish "+
			"that App's key with --target %s", target.Name, target.AppHolder, target.AppHolder)
	}

	pem, err := github.ReadPrivateKeyFile(*from)
	if err != nil {
		return err
	}

	if err := publishAppKey(ctx, cfg, target, pem); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Published the App private key to %s\n", app.KeyLocation(cfg, target))
	fmt.Fprintf(env.Stdout, "\nThe copy at %s is now a second copy of an unrepeatable credential.\n"+
		"Remove it once `billet check` reports this deployment healthy.\n", *from)

	return nil
}

// storeAppKeyDuringOnboarding publishes a freshly issued key, having already
// written it to disk.
//
// THE LOCAL FILE IS THE STAGING AREA, which is the reserveKeyFile model extended
// rather than replaced. A publication straight from memory would have exactly one
// failure mode with no way back: the App registered, the key gone. Writing it
// down first means every failure below leaves a file an operator can publish with
// `billet github-app store-key`, which is what the message says.
func storeAppKeyDuringOnboarding(ctx context.Context, env cli.Env, cfgPath, targetName, keyPath string, pem []byte) {
	var target config.GitHubTarget

	cfg, err := config.Load(cfgPath)
	if err == nil {
		target, err = app.TargetByName(cfg, targetName)
	}

	if err == nil {
		err = publishAppKey(ctx, cfg, target, pem)
	}

	if err != nil {
		fmt.Fprintf(env.Stderr,
			"\nThe App was created and its key saved to %s, but publishing it to this "+
				"deployment's identity store failed:\n  %v\n\n"+
				"The key is NOT lost. Fix the problem above and run:\n"+
				"  billet github-app store-key --from %s --target %s\n",
			keyPath, err, keyPath, targetName)

		return
	}

	fmt.Fprintf(env.Stdout, "Published the private key to %s\n", app.KeyLocation(cfg, target))
	fmt.Fprintf(env.Stdout, "The copy at %s is a second copy of an unrepeatable credential; "+
		"remove it once `billet check` reports this deployment healthy.\n", keyPath)
}

// putSecondKey puts one value into the identity store ssm names, a seam so a test can see what
// a second App's publication asks without an account.
var putSecondKey = func(ctx context.Context, ssm *config.IdentitySSMConfig, name, value string,
	opts awsssm.PutOptions,
) error {
	_, err := awsssm.New(ssm.Region, awscreds.Default()).Put(ctx, name, value, opts)

	return err
}

// publishSecondKey puts target's key for k, a workspaces or comments App, into this
// deployment's identity store (#991), and refuses to replace a value there, as
// publishAppKey does a runner App's.
func publishSecondKey(ctx context.Context, cfg *config.Config, k secondApp, target string, pem []byte) error {
	ssm := cfg.Server.IdentitySSM()
	if ssm == nil {
		return errors.New("this deployment does not keep its keys in an identity store")
	}

	name := k.keyParam(ssm, target)

	err := putSecondKey(ctx, ssm, name, string(pem), awsssm.PutOptions{
		Overwrite: false,
		KMSKeyID:  ssm.KMSKeyID,
		Description: "billet GitHub " + k.noun + " private key; GitHub issues this once and cannot " +
			"re-issue it, so do not delete it while the deployment exists",
	})

	switch {
	case errors.Is(err, awsssm.ErrAlreadyExists):
		return fmt.Errorf("%s already holds a value, and billet will not replace it: a GitHub App private key is "+
			"issued once and cannot be re-issued, so overwriting one destroys the only copy. If that value is a "+
			"key this deployment no longer uses, remove it deliberately and run this again", name)
	case err != nil:
		return fmt.Errorf("publish the %s key to %s: %w", k.noun, name, err)
	}

	return nil
}

// storeSecondKeyDuringOnboarding publishes a freshly issued workspaces or comments App key,
// already written to keyPath, as storeAppKeyDuringOnboarding does a runner App's: a failure
// leaves the file and says the command that publishes it.
func storeSecondKeyDuringOnboarding(ctx context.Context, env cli.Env, cfg *config.Config, k secondApp,
	target, keyPath string, pem []byte,
) {
	if err := publishSecondKey(ctx, cfg, k, target, pem); err != nil {
		fmt.Fprintf(env.Stderr,
			"\nThe %s was created and its key saved to %s, but publishing it to this deployment's identity "+
				"store failed:\n  %v\n\nThe key is NOT lost. Fix the problem above and run:\n"+
				"  billet github-app store-key %s --from %s --target %s\n", k.noun, keyPath, err, k.flag, keyPath,
			target)

		return
	}

	fmt.Fprintf(env.Stdout, "Published the private key to AWS Parameter Store %s\n",
		k.keyParam(cfg.Server.IdentitySSM(), target))
	fmt.Fprintf(env.Stdout, "The copy at %s is a second copy of an unrepeatable credential; remove it once "+
		"`billet check` reports this deployment healthy.\n", keyPath)
}

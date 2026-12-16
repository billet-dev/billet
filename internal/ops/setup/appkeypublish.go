package setup

import (
	"bytes"
	"context"
	pemblock "encoding/pem"
	"errors"
	"flag"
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
<<<<<<< HEAD
	appID := fs.Int64("app-id", 0, "with --workspaces or --comments, for a target that declares no such App yet: "+
		"the App's id, so its block is written once its key is published")
	installationID := fs.Int64("installation-id", 0, "with --app-id: the App's installation's id")
	expectParameter := fs.String("expect-parameter", "", "with --app-id: the parameter the key was to be "+
		"published at, as github-app create printed it; refused where the config now names another")
	expectTarget := fs.String("expect-target", "", "with --app-id: the target's organisation or repository "+
		"as github-app create printed it; refused where the config now names another")
	expectRegion := fs.String("expect-region", "", "with --app-id: the identity store's region as github-app "+
		"create printed it; refused where the config now names another")
	expectConfig := fs.String("expect-config", "", "with --app-id: the file --config resolved to when github-app "+
		"create printed it; refused where --config now resolves to another")
=======
>>>>>>> origin/main

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *from == "" {
		return errors.New("billet github-app store-key --from <path to the App private key>")
	}

	if *workspaces && *comments {
		return errors.New("--workspaces and --comments name two Apps; publish one key at a time")
	}

<<<<<<< HEAD
	// ANY INSTALLING FLAG GIVEN, whatever its value: an explicit zero is a recovery asked for, never
	// one that falls through to publishing some other App's key.
	installing := false

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "app-id", "installation-id", "expect-parameter", "expect-target", "expect-region", "expect-config":
			installing = true
		}
	})

	switch {
	case installing && !*workspaces && !*comments:
		return errors.New("--app-id, --installation-id and the --expect- flags go with --workspaces or --comments")
	case installing && (*appID <= 0 || *installationID <= 0 || *expectParameter == "" || *expectTarget == "" ||
		*expectRegion == "" || *expectConfig == ""):
		return errors.New("--app-id and --installation-id (both positive), --expect-config, --expect-parameter, " +
			"--expect-target and --expect-region are all required to write the App's block; github-app create " +
			"prints them together")
	}

=======
>>>>>>> origin/main
	// A KEY PASTED WHERE ITS PATH GOES is refused naming the flag alone, never echoed into an error.
	if config.KeyPathHoldsAKey(*from) {
		return errors.New("--from holds what looks like a key rather than the path to its file; pass the path")
	}

<<<<<<< HEAD
	// A RECOVERY ACTS ON ONE FILE: --config resolved once, here, before anything is read, through every
	// link, held to the file the command was made for, and only that resolved file read, planned,
	// staged beside and replaced. A link switched at any moment after this names nothing it acts on.
	if installing {
		resolved, err := resolvedPath(*configPath)
		if err != nil || resolved != *expectConfig {
			return fmt.Errorf("--config %s now resolves to %s (%v), and the command was made for %s; nothing was "+
				"published or written", *configPath, resolved, err, *expectConfig)
		}

		*configPath = resolved
	}

=======
>>>>>>> origin/main
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	if cfg.Server == nil {
		return errors.New("this config has no server section, and only a control plane's keys are published")
	}

	if cfg.Server.TokenBroker != nil {
		return fmt.Errorf("this deployment holds no App key: server.token_broker says the broker at %s does, "+
			"so that is where this one belongs", cfg.Server.TokenBroker.URL)
	}

	if cfg.Server.IdentityBackendKind() != config.IdentitySSM {
		// THE FIELD OF THE APP THE KEY IS FOR, never the runner App's for a second App's key.
		field := "github.private_key_path"

		switch {
		case *workspaces:
			field = "the target's workspaces_app.private_key_path"
		case *comments:
			field = "the target's comments_app.private_key_path"
		}

		return fmt.Errorf(
			"this deployment keeps its App keys as files (server.identity.backend is %s), so "+
				"there is nothing to publish it to. %s is where it goes",
			cfg.Server.IdentityBackendKind(), field)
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

<<<<<<< HEAD
		_, has := k.of(cfg, target.Name)

		switch {
		case installing && has:
			return fmt.Errorf("target %s already declares a %s; publish its key without --app-id", target.Name,
				k.noun)
		case !installing && !has:
			return fmt.Errorf("target %s declares no %s; create one with `billet github-app create %s`, or name "+
				"the one created with --app-id and --installation-id", target.Name, k.noun, k.flag)
=======
		if _, has := k.of(cfg, target.Name); !has {
			return fmt.Errorf("target %s declares no %s; create one with `billet github-app create %s`", target.Name,
				k.noun, k.flag)
>>>>>>> origin/main
		}

		pem, err := github.ReadPrivateKeyFile(*from)
		if err != nil {
			return err
		}

<<<<<<< HEAD
		if installing {
			return installSecondKey(ctx, env, *configPath, k, target, pem, SecondAppBlock{Target: target.Name,
				AppID: *appID, InstallationID: *installationID}, expectation{parameter: *expectParameter,
				target: *expectTarget, region: *expectRegion, config: *expectConfig})
		}

=======
>>>>>>> origin/main
		// THIS APP'S KEY, PROVED BY GITHUB, before anything is published: another App's key in this
		// parameter would hold it against the right one for good. Could-not-tell publishes nothing.
		if err := proveSecondKey(ctx, cfg, k, target, pem); err != nil {
			return fmt.Errorf("%s is not proved target %s's %s key, so nothing was published: %w", *from,
				target.Name, k.noun, err)
		}

		if err := publishSecondKey(ctx, cfg, k, target.Name, pem); err != nil {
			return err
		}

		fmt.Fprintf(env.Stdout, "Published the %s private key to AWS Parameter Store %s\n", k.noun,
			k.keyParam(cfg.Server.IdentitySSM(), target.Name))
		fmt.Fprintf(env.Stdout, "\nKeep the copy at %s until `billet check` reports this App verified with its "+
			"key read from the store: until then it may be the only copy.\n", *from)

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

// putSecondKey and getSecondKey put and read one value of the identity store ssm names, seams so
// a test can see what a second App's publication asks without an account.
var (
	putSecondKey = func(ctx context.Context, ssm *config.IdentitySSMConfig, name, value string,
		opts awsssm.PutOptions,
	) (int64, error) {
		return awsssm.New(ssm.Region, awscreds.Default()).Put(ctx, name, value, opts)
	}
	getSecondKey = func(ctx context.Context, ssm *config.IdentitySSMConfig, name string) (awsssm.Parameter, error) {
		return awsssm.New(ssm.Region, awscreds.Default()).Get(ctx, name)
	}
)

// errKeyNameTaken is a second App's parameter already holding a value that is not this key, or
// not as a SecureString: someone's, which billet never replaces.
var errKeyNameTaken = errors.New("its parameter holds another value")

// errKeyUnconfirmed is a publication whose outcome the store did not say whole: a parameter
// already there whose value could not be read, or an answer missing what a whole one carries.
// Neither published nor another's: could-not-tell.
var errKeyUnconfirmed = errors.New("whether its parameter holds this key could not be told")

<<<<<<< HEAD
// errKeyReadsAsThis is a value already at the parameter that reads as this very key, as a
// SecureString: unconfirmed, since a read may be stale, and taken by an installing store-key only
// beside GitHub's proof that the key is the App's (#2162 holds the rest).
var errKeyReadsAsThis = fmt.Errorf("%w: it reads as this key", errKeyUnconfirmed)

=======
>>>>>>> origin/main
// knownTypes are Parameter Store's types; an answer naming none of them is not a whole one.
var knownTypes = map[string]bool{"SecureString": true, "String": true, "StringList": true}

// proveSecondKey asks GitHub whether pem signs for the App k declares for target and reaches its
// installation, a seam so a test needs no GitHub: a key that GitHub accepts as that App's, whose
// installation is the one the config names, is that App's key.
var proveSecondKey = func(ctx context.Context, cfg *config.Config, k secondApp, target config.GitHubTarget,
	pem []byte,
) error {
	block, ok := k.of(cfg, target.Name)
	if !ok {
		return fmt.Errorf("target %s declares no %s", target.Name, k.noun)
	}

	// THE CHECK THE LIVE BLOCK WILL BE JUDGED BY: the key signs for the App, its installation is the one
	// named and not suspended, and holds exactly the App's permissions.
	verify := github.VerifyWorkspacesAppAt
	if k.role == github.RoleComments {
		verify = github.VerifyCommentsAppAt
	}

	_, err := verify(ctx, nil, app.GitHubAPIBase, block.AppID, pem, app.GitHubTargetOf(target), block.InstallationID)

	return err
}

// publishSecondKey puts target's key for k, a workspaces or comments App, into the identity
// store cfg names (#991), and refuses to replace a value there, as publishAppKey does a runner
// App's. A value already there that is this very key is a publication asked again, and done.
func publishSecondKey(ctx context.Context, cfg *config.Config, k secondApp, target string, pem []byte) error {
	var ssm *config.IdentitySSMConfig
	if cfg.Server != nil {
		ssm = cfg.Server.IdentitySSM()
	}

	if ssm == nil {
		return errors.New("this deployment does not keep its keys in an identity store")
	}

	// THE REGION NAMES THE ENDPOINT THE KEY IS SENT TO: one that is not an AWS region's shape is
	// refused before anything is sent.
	if !config.AWSRegionLooksRight(ssm.Region) {
		return fmt.Errorf("server.identity.aws_ssm.region %q is not an AWS region, so no key is sent to it",
			ssm.Region)
	}

	// ONE KEY AND NOTHING ELSE: GitHub proves the first PEM block alone, and a file carrying a second
	// would publish a key nobody proved.
	if err := onlyOneKey(pem); err != nil {
		return err
	}

	name := k.keyParam(ssm, target)

	version, err := putSecondKey(ctx, ssm, name, string(pem), awsssm.PutOptions{
		Overwrite: false,
		KMSKeyID:  ssm.KMSKeyID,
		Description: "billet GitHub " + k.noun + " private key; GitHub issues this once and cannot " +
			"re-issue it, so do not delete it while the deployment exists",
	})

	switch {
	case errors.Is(err, awsssm.ErrAlreadyExists):
		// A VALUE ALREADY THERE IS NEVER TAKEN FOR THIS KEY: the store's reads are eventually consistent,
		// so one showing this key may be a version since replaced, and says nothing of the key that
		// protects it. A read showing another value, or none whole, is said as such.
		held, getErr := getSecondKey(ctx, ssm, name)

		switch {
		case getErr != nil:
			return fmt.Errorf("%w: %s already holds a value that could not be read (%s); nothing was replaced",
				errKeyUnconfirmed, name, getErr.Error())
		case held.Name != name || !knownTypes[held.Type] || held.Version <= 0:
			return fmt.Errorf("%w: %s already holds a value, and the store's answer about it was not whole; "+
				"nothing was replaced", errKeyUnconfirmed, name)
		case held.Type == "SecureString" && held.Value == string(pem):
<<<<<<< HEAD
			return fmt.Errorf("%w: %s already holds a value that reads as this key, which a read cannot prove "+
				"current", errKeyReadsAsThis, name)
=======
			return fmt.Errorf("%w: %s already holds a value that reads as this key, which a read cannot "+
				"prove current; run `billet check` against the config holding this App's block, which reads the "+
				"key from the store and proves it to GitHub as this App's, before the live config names it",
				errKeyUnconfirmed, name)
>>>>>>> origin/main
		}

		return fmt.Errorf("%w: %s already holds a value that is not this key as a SecureString, and billet will "+
			"not replace it: a GitHub App private key is issued once and cannot be re-issued, so overwriting one "+
			"destroys the only copy. If that value is a key this deployment no longer uses, remove it deliberately",
			errKeyNameTaken, name)
	case err != nil:
		// A PUT REFUSED OR UNANSWERED CONFIRMS NOTHING, whatever a read says after it: a read may be stale
		// either way, showing a key deleted a moment ago or missing one put a moment ago. A put whose
		// answer was lost and that landed is confirmed by the next publication asked, which finds this
		// very key and reads it back.
		return fmt.Errorf("%w: publishing to %s failed (%s), so whether it holds this key is not known",
			errKeyUnconfirmed, name, err.Error())
	case version <= 0:
		return fmt.Errorf("%w: the store answered %s's publication with no version", errKeyUnconfirmed, name)
	}

	// AND READ BACK: a put answered is not a value read, and only this very key read back as a
	// SecureString confirms what the parameter holds.
	held, getErr := getSecondKey(ctx, ssm, name)
	if getErr != nil || held.Name != name || held.Type != "SecureString" || held.Version <= 0 ||
		held.Value != string(pem) {
		return fmt.Errorf("%w: %s was published, and reading it back did not show this key", errKeyUnconfirmed, name)
	}

	return nil
}

// onlyOneKey refuses bytes that are not exactly one PEM block with nothing but white space around it.
func onlyOneKey(raw []byte) error {
	// EXACTLY ONE PAIR OF BOUNDARIES AROUND THE WHOLE: pem.Decode skips a malformed block, so a damaged
	// first key ahead of a good second would decode as one key and publish both.
	trimmed := bytes.TrimSpace(raw)
	if bytes.Count(trimmed, []byte("-----BEGIN")) != 1 || bytes.Count(trimmed, []byte("-----END")) != 1 ||
		!bytes.HasPrefix(trimmed, []byte("-----BEGIN")) {
		return errors.New("the key file holds more than one key, or something around it; publish one key at a time")
	}

	block, rest := pemblock.Decode(trimmed)
	if block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return errors.New("the key file holds more than one key, or something around it; publish one key at a time")
	}

	return nil
}
<<<<<<< HEAD

// installSecondKey publishes target's key for k and then writes its block, in one run against one
// snapshot of the config at cfgPath (#991): the block is rendered into the snapshot and loaded back,
// the key proved by GitHub as that App's with the role verifier billet check judges the live block
// by, published and read back, and only then the snapshot replaced, which refuses a file that
// changed since it was read. Nothing is written where anything is not proved, so the live config
// never names the App over a parameter that does not hold its key.
//
// A VALUE ALREADY THERE READING AS THIS KEY is taken here, beside GitHub's proof, since an earlier
// attempt that published it is what this recovers; the store's reads are eventually consistent,
// which #2162 is to hold.
func installSecondKey(ctx context.Context, env cli.Env, cfgPath string, k secondApp, target config.GitHubTarget,
	pem []byte, block SecondAppBlock, want expectation,
) error {
	plan, err := planConfigEdit(cfgPath, GitHubBlock{Target: target.Name, Org: target.Org,
		Repository: target.Repository})
	if err != nil {
		return err
	}

	if plan.path == "" {
		return errors.New("--app-id writes the App's block into --config, which names no file")
	}

	// THE FILE ALREADY RESOLVED AND HELD TO THE COMMAND, which planning must not have moved off.
	if plan.path != want.config {
		return fmt.Errorf("--config %s is planned as %s, and the command was made for %s; nothing was published "+
			"or written", cfgPath, plan.path, want.config)
	}

	planned, err := config.Parse(plan.path, plan.body)
	if err != nil {
		return fmt.Errorf("%s changed while it was read, and no longer loads: %w", plan.path, err)
	}

	again, ok := planned.GitHubTarget(target.Name)

	switch {
	case !ok || again.Org != target.Org || again.Repository != target.Repository || again.AppID != target.AppID:
		return fmt.Errorf("%s changed while it was read: its target %s is not the one this run decided on; "+
			"run it again", plan.path, target.Name)
	case planned.Server == nil || planned.Server.IdentityBackendKind() != config.IdentitySSM:
		return fmt.Errorf("%s changed while it was read: it no longer keeps its keys in Parameter Store", plan.path)
	}

	if _, has := k.of(planned, target.Name); has {
		return fmt.Errorf("%s changed while it was read: its target %s now declares a %s; nothing was published",
			plan.path, target.Name, k.noun)
	}

	rendered, err := renderSecondApp(k, plan.body, block)
	if err != nil {
		return fmt.Errorf("%s cannot take the %s: %w", plan.path, k.noun, err)
	}

	candidate, err := config.Parse(plan.path, rendered)
	if err != nil {
		return fmt.Errorf("%s would not load with the %s in it: %w", plan.path, k.noun, err)
	}

	if err := proveSecondKey(ctx, candidate, k, target, pem); err != nil {
		return fmt.Errorf("the key is not proved target %s's %s %d at installation %d, so nothing was published "+
			"or written: %w", target.Name, k.noun, block.AppID, block.InstallationID, err)
	}

	param := k.keyParam(candidate.Server.IdentitySSM(), target.Name)

	// WHERE THE CREATE MEANT IT, OR NOWHERE: a config changed since the command was printed may name
	// another deployment's store or another repository for the target, which GitHub would still prove.
	switch region := candidate.Server.IdentitySSM().Region; {
	case region != want.region:
		return fmt.Errorf("%s now keeps its keys in %s, and the command was made for %s; nothing was published "+
			"or written", plan.path, region, want.region)
	case param != want.parameter:
		return fmt.Errorf("%s now publishes target %s's %s key at %s, and the command was made for %s; nothing "+
			"was published or written", plan.path, target.Name, k.noun, param, want.parameter)
	case target.Path() != want.target:
		return fmt.Errorf("%s now names %s for target %s, and the command was made for %s; nothing was "+
			"published or written", plan.path, target.Path(), target.Name, want.target)
	}

	err = publishSecondKey(ctx, candidate, k, target.Name, pem)

	switch {
	case err == nil:
		fmt.Fprintf(env.Stdout, "Published the %s private key to AWS Parameter Store %s\n", k.noun, param)
	case errors.Is(err, errKeyReadsAsThis):
		fmt.Fprintf(env.Stdout, "%s already holds this key, which GitHub proves is %s %d's\n", param, k.noun,
			block.AppID)
	default:
		return fmt.Errorf("%w; %s is not changed", err, plan.path)
	}

	// STILL THE FILE THE COMMAND WAS MADE FOR, through every directory, just before it is replaced: a
	// directory swapped for a link to another release meanwhile is refused here. Closing the last window,
	// between this and the rename, is #2166's lock.
	if now, err := resolvedPath(plan.path); err != nil || now != want.config {
		return fmt.Errorf("the key is in %s, and %s now resolves to %s (%v), not %s; its block was not written",
			param, plan.path, now, err, want.config)
	}

	if err := ReplaceConfig(env, plan.path, plan.body, rendered); err != nil {
		return fmt.Errorf("the key is in %s, and %s could not take its block: %w; run this again", param,
			plan.path, err)
	}

	fmt.Fprintf(env.Stdout, "Wrote the %s block for target %s into %s\n", k.block, target.Name, plan.path)

	return nil
}

// expectation is what a printed recovery was made for: the identity store's region, the parameter
// the key was to be published at, and the target's organisation or repository.
type expectation struct{ parameter, target, region, config string }
=======
>>>>>>> origin/main

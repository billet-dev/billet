package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// loadWorkspacesConfig is the first read of the config, a seam so a test can change
// the file between it and the plan's read, which the plan's own parse must catch.
var loadWorkspacesConfig = config.Load

// secondApp is what differs between the Apps a target holds beside its runner App,
// each of its own exact set: a workspaces App (#512) and a comments App (#519). One
// create serves both, so each refuses what the other does, in the same order.
type secondApp struct {
	role github.AppRole
	// flag is the create's flag, and noun what the App is called in what it says.
	flag, noun string
	// block is the key the App's block is written under, in the target's block.
	block string
	// keyFile is the App key's default name beside the config, for a target.
	keyFile func(target string) string
	// of is the App the config holds for the target, as a block, and whether it holds one.
	of func(cfg *config.Config, target string) (SecondAppBlock, bool)
	// say discloses the App's set before anything is created; an error is a disclosure not made.
	say func(w io.Writer, target config.GitHubTarget) error
	// keyParam is where the App's key lives in an identity store, for a target (#991).
	keyParam func(ssm *config.IdentitySSMConfig, target string) string
	// checkWord is the word `billet check` begins this App's line with.
	checkWord string
}

var workspacesApp = secondApp{
	role: github.RoleWorkspaces, flag: "--workspaces", noun: "workspaces App", block: "workspaces_app",
	keyFile: workspacesKeyFile, say: sayWorkspacesPermissions, keyParam: app.WorkspacesKeyPath, checkWord: "workspaces",
	of: func(cfg *config.Config, target string) (SecondAppBlock, bool) {
		t, ok := cfg.GitHubTarget(target)
		if !ok || t.WorkspacesApp == nil {
			return SecondAppBlock{}, false
		}

		w := t.WorkspacesApp

		return SecondAppBlock{Target: target, AppID: w.AppID, ClientID: w.ClientID, InstallationID: w.InstallationID,
			PrivateKeyPath: w.PrivateKeyPath}, true
	},
}

var commentsApp = secondApp{
	role: github.RoleComments, flag: "--comments", noun: "comments App", block: "comments_app",
	keyFile: commentsKeyFile, say: sayCommentsPermissions, keyParam: app.CommentsKeyPath, checkWord: "comments",
	of: func(cfg *config.Config, target string) (SecondAppBlock, bool) {
		c, ok := cfg.CommentsAppOf(target)
		if !ok {
			return SecondAppBlock{}, false
		}

		return SecondAppBlock{Target: target, AppID: c.AppID, ClientID: c.ClientID, InstallationID: c.InstallationID,
			PrivateKeyPath: c.PrivateKeyPath}, true
	},
}

// workspacesCreate is `billet github-app create --workspaces` or `--comments`, as its flags said.
type workspacesCreate struct {
	cfgPath   string
	target    string
	name      string
	keyPath   string
	noBrowser bool
	port      int
}

// SecondAppBlock is a target's workspaces or comments App identity, as its block takes it.
type SecondAppBlock struct {
	Target         string
	AppID          int64
	ClientID       string
	InstallationID int64
	PrivateKeyPath string
}

// githubAppCreateSecond creates a target's workspaces App by the manifest flow
// and records it under the target's block (ADR-017, #512).
//
// A SECOND APP FOR A TARGET THE CONFIG ALREADY DECLARES. Its scope is the target's,
// read from the config rather than from flags, so the App cannot be created for
// another owner than the runners it sits beside. Everything this can refuse is
// refused before github.Onboard, as the runner App's create does, because the App's
// private key is issued once.
//
// A comments App (#519) is created the same way, as k says.
func githubAppCreateSecond(ctx context.Context, env cli.Env, o workspacesCreate, k secondApp) error {
	if o.cfgPath == "" {
		return fmt.Errorf("%s needs --config: a %s belongs to a target the config declares", k.flag, k.noun)
	}

	cfg, err := loadWorkspacesConfig(o.cfgPath)
	if err != nil {
		return fmt.Errorf("%s needs a config that loads, with the target's runner App in it: %w", k.flag, err)
	}

	target, ok := cfg.GitHubTarget(o.target)
	if !ok {
		return fmt.Errorf("%s declares no target %q to give a %s", o.cfgPath, o.target, k.noun)
	}

	existing, has := k.of(cfg, target.Name)

	switch {
	case cfg.Server != nil && cfg.Server.TokenBroker != nil:
		return fmt.Errorf("%s has server.token_broker, and a broker mints no %s token yet, so a brokered "+
			"deployment holds no %s (%s)", o.cfgPath, k.noun, k.noun, config.BrokerSecondAppsFollowUp)
	case has:
		return fmt.Errorf("%s already has a %s (%d); remove its %s block first to "+
			"replace it", target.Where(), k.noun, existing.AppID, k.block)
	}

	// THE SAME PREFLIGHT AS THE RUNNER APP'S: a symlink resolved, the directory
	// writable, the owner preserved. Its probe of the target's own identity changes
	// nothing that is kept.
	plan, err := planConfigEdit(o.cfgPath, GitHubBlock{Target: target.Name, Org: target.Org,
		Repository: target.Repository})
	if err != nil {
		return err
	}

	// ONE SNAPSHOT: the bytes the write will compare against are the ones the target
	// is decided from, so a block another run installed, or an owner changed, between
	// the load above and the plan's read is a refusal rather than an overwrite.
	planned, err := config.Parse(plan.path, plan.body)
	if err != nil {
		return fmt.Errorf("%s changed while it was read, and no longer loads: %w", plan.path, err)
	}

	if _, has := k.of(planned, target.Name); has {
		return fmt.Errorf("%s changed while it was read: its target %s already has a %s; run it again",
			plan.path, target.Name, k.noun)
	}

	if again, ok := planned.GitHubTarget(target.Name); !ok ||
		again.Org != target.Org || again.Repository != target.Repository || again.AppID != target.AppID {
		return fmt.Errorf("%s changed while it was read: its target %s is not the one this run decided on; "+
			"run it again", plan.path, target.Name)
	}

	// UNDER AN IDENTITY STORE THE KEY IS ITS PARAMETER (#991), FROM THE SNAPSHOT THE BLOCK IS WRITTEN
	// INTO: a store, a region or a prefix changed since the first read is the one the deployment will
	// read from, so it is the one published to. The key is written to the file first, as the runner
	// App's is, so a publication that fails leaves it for `store-key`, and the block names no path.
	if planned.Server != nil && planned.Server.TokenBroker != nil {
		return fmt.Errorf("%s changed while it was read: it has server.token_broker, and a broker mints no %s "+
			"token yet (%s)", plan.path, k.noun, config.BrokerSecondAppsFollowUp)
	}

	stored := planned.Server != nil && planned.Server.IdentityBackendKind() == config.IdentitySSM

	// A PROBE'S APP IS NO OTHER'S: one past every App the file names, since config
	// refuses a second App that is any target's runner, workspaces or comments App.
	var probeApp int64

	for _, t := range planned.GitHubTargets() {
		probeApp = max(probeApp, t.AppID)
		for _, other := range []secondApp{workspacesApp, commentsApp} {
			if b, ok := other.of(planned, t.Name); ok {
				probeApp = max(probeApp, b.AppID)
			}
		}
	}

	probeApp++

	if o.keyPath == "" {
		o.keyPath = filepath.Join(filepath.Dir(plan.path), k.keyFile(target.Name))
	}

	// ABSOLUTE, because the service reads it from its own working directory, which
	// is not the operator's.
	if abs, err := filepath.Abs(o.keyPath); err == nil {
		o.keyPath = abs
	} else {
		return fmt.Errorf("--key-path %s: %w", o.keyPath, err)
	}

	blockPath := o.keyPath
	if stored {
		blockPath = ""
	}

	// AND THE BLOCK ITSELF, rendered into this file and loaded back as billet loads
	// it, in both shapes the real write can take, before the App exists.
	for _, probe := range []SecondAppBlock{
		{Target: target.Name, AppID: probeApp, ClientID: "probe", InstallationID: 1, PrivateKeyPath: blockPath},
		{Target: target.Name, AppID: probeApp, InstallationID: 1, PrivateKeyPath: blockPath},
	} {
		if _, err := renderSecondApp(k, plan.body, probe); err != nil {
			return fmt.Errorf("%s cannot take the %s: %w\n\nRefused now rather than after the App "+
				"exists: GitHub issues its private key exactly once", plan.path, k.noun, err)
		}
	}

	// SAID WHOLE BEFORE ANYTHING IS SPENT: a disclosure that could not be written opens no browser.
	if err := k.say(env.Stdout, target); err != nil {
		return fmt.Errorf("could not say what the %s will hold, so it was not created: %w", k.noun, err)
	}

	// NO OTHER APP'S KEY FILE ON THIS HOST, through a link or a missing file's directory (#2015): the
	// rendered config compares spellings alone.
	declared, err := config.PeekKeyPaths(plan.body, "")
	if err != nil {
		return fmt.Errorf("%s: %w", plan.path, err)
	}
	if err := keyPathDistinctOnHost(o.keyPath, declared); err != nil {
		return err
	}

	// THE CONFIG BY ITS ABSOLUTE PATH in every command printed, from before the App exists: one run
	// from another directory would otherwise publish to another deployment's store.
	absConfig, err := filepath.Abs(plan.path)
	if err != nil {
		return fmt.Errorf("%s: %w", plan.path, err)
	}

	keyFile, err := ReserveKeyFile(o.keyPath)
	if err != nil {
		return err
	}

	defer keyFile.Close()

	open := openBrowser
	if o.noBrowser {
		open = nil
	}

	keyWritten := false

	var (
		created *github.App
		// issued is the key as written, for the store's publication: Onboard forgets the App's
		// credentials before it answers.
		issued []byte
	)

	result, err := Onboard(ctx, github.OnboardOptions{
		Role:        k.role,
		Target:      app.GitHubTargetOf(target),
		Name:        o.name,
		Port:        o.port,
		OpenBrowser: open,
		Log:         func(format string, a ...any) { fmt.Fprintf(env.Stdout, format+"\n", a...) },
		OnAppCreated: func(app *github.App) error {
			created = app

			return WriteKeyAtomically(env, keyFile, o.keyPath, []byte(app.PEM), func() {
				keyWritten = true
				issued = []byte(app.PEM)

				fmt.Fprintf(env.Stdout, "Saved the private key to %s\n", o.keyPath)
			})
		},
	})
	if err != nil {
		// THE APP EXISTS ONCE ITS CREDENTIALS DID, and what is known of it is said, so
		// the record survives what failed after: as the runner App's create does.
		if created != nil {
			fmt.Fprintf(env.Stderr, "\nThe %s %d was created", k.noun, created.ID)

			if keyWritten {
				fmt.Fprintf(env.Stderr, " and its key saved to %s", o.keyPath)
			}

			// UNDER A STORE THE KEY IS PUBLISHED BEFORE THE LIVE CONFIG NAMES THE APP: through a copy alone,
			// whether or not the key reached its path; one kept elsewhere is where the error above says.
			if stored {
				from := o.keyPath
				if !keyWritten {
					from = "<the file the error above says holds the key>"
				}

				fmt.Fprintf(env.Stderr, ".\nFix the problem above and install it on %s; its %s block, with the "+
					"installation's id, goes under %s.\n%s", target.Path(), k.block, target.Where(),
					storedRecovery(k, absConfig, target.Name, from, created.ID))
			} else {
				fmt.Fprintf(env.Stderr, ".\nFix the problem above, install it on %s, and add its %s "+
					"block under %s with the installation's id; then run `billet check`.\n", target.Path(), k.block,
					target.Where())
			}
		}

		return err
	}

	block := SecondAppBlock{Target: target.Name, AppID: result.App.ID, ClientID: result.App.ClientID,
		InstallationID: result.Installation.ID, PrivateKeyPath: blockPath}

	// PUBLISHED ONCE THE FILE HOLDS IT, never over another value, BEFORE THE BLOCK. A name another
	// value holds writes no block: that value is someone's key, which an operator decides about. Any
	// other failure writes the block all the same, as the runner App's create does, so `store-key`,
	// which publishes only for an App the config declares, can finish it; until then the key is
	// absent from the store and refuses this App's requests and nothing else. The App exists, so
	// this answers no error, which would read as "run it again" and mint a second App.
	published := false

	// THE LIVE CONFIG NAMES THE APP ONLY ONCE ITS KEY IS PROVED IN THE STORE. Whatever else a publication
	// answers (another's value, a refusal, a lost answer, a stale "not found", a key refused here) says
	// nothing certain of what the parameter holds, and a block written over another App's key would
	// sign as nobody and fail every check. So no block is written: the operator publishes through a
	// copy of the config holding it, and adds it to the live one once store-key has published.
	if stored {
		param := k.keyParam(planned.Server.IdentitySSM(), target.Name)

		if err := publishSecondKey(ctx, planned, k, target.Name, issued); err != nil {
			reportSecondBlock(k, block, fmt.Sprintf("\nThe %s %d was created and its key saved to %s, but its "+
				"publication to %s is not confirmed:\n  %v\n\n%s is not changed. Do not run this command again.\n%s",
				k.noun, result.App.ID, o.keyPath, param, err, plan.path,
				storedRecovery(k, absConfig, target.Name, o.keyPath, result.App.ID)), env.Stderr, env.Stdout)

			return nil
		}

		published = true

		fmt.Fprintf(env.Stdout, "Published the private key to AWS Parameter Store %s\n", param)
	}

	fmt.Fprintf(env.Stdout, "\nDone.\n\n  private key      %s\n", o.keyPath)

	// NOT FATAL, AND THE BLOCK IS PRINTED, when the write fails: the App exists and a
	// non-zero exit reads as "run it again", which would mint a second one. AGAINST
	// THE FILE AS IT WAS PLANNED: one another run or an operator changed meanwhile is
	// left as it is, never overwritten with an edit of what it used to say.
	if err := writeSecondApp(env, k, plan.path, plan.body, block); err != nil {
		// A KEY PUBLISHED IS WHERE THE PLANNED FILE READS IT, and a file changed meanwhile may name another
		// store: so under a store the block reaches the live file only through a copy store-key confirms.
		// ITS KEY IS PUBLISHED AND READ BACK, so nothing is left to publish: the block reaches the live file
		// only where it still names the store, the target and the vacant slot the key was published for.
		if published {
			reportSecondBlock(k, block, fmt.Sprintf("\ncould not update %s: %v\nThe App exists, so do not run this "+
				"command again. Its key is published, and was read back, at %s, where %s read it before it "+
				"changed.\nAdd the block below to %s only if it still names %s, the same organisation or repository "+
				"for target %s, and no %s for it; if anything of that changed, publish the key through a copy of it "+
				"as `billet github-app create` prints when a publication is not confirmed.\n", plan.path, err,
				k.keyParam(planned.Server.IdentitySSM(), target.Name), plan.path, plan.path,
				identityStoreWords(planned), target.Name, k.block), env.Stderr, env.Stdout)

			return nil
		}

		reportSecondBlock(k, block, fmt.Sprintf("\ncould not update %s: %v\nThe App exists, so do not run this "+
			"command again, whatever the line above advises: add the block below to the file by hand.\n",
			plan.path, err), env.Stderr, env.Stdout)

		return nil
	}

	if published {
		fmt.Fprintf(env.Stdout, "Keep the copy at %s until `billet check` reports this App verified with its "+
			"key read from the store: until then it may be the only copy.\n", o.keyPath)
	}

	fmt.Fprintf(env.Stdout, "  config           %s (updated)\n", plan.path)

	fmt.Fprintf(env.Stdout, "\nThen run: billet check --config %s\n", plan.path)

	return nil
}

// workspacesKeyFile is a target's workspaces App key's default name beside the
// config, never one an App key defaults to.
//
// A NAME OF ITS OWN, NOT app-private-key-*: a runner target named `workspaces`
// defaults to app-private-key-workspaces.pem, and the two keys would be one file.
func workspacesKeyFile(target string) string {
	if target == "" || target == config.DefaultTargetName {
		return "workspaces-app-private-key.pem"
	}

	return "workspaces-app-private-key-" + target + ".pem"
}

// commentsKeyFile is a target's comments App key's default name beside the config, a name of its own as
// workspacesKeyFile's is.
func commentsKeyFile(target string) string {
	if target == "" || target == config.DefaultTargetName {
		return "comments-app-private-key.pem"
	}

	return "comments-app-private-key-" + target + ".pem"
}

// sayCommentsPermissions discloses the comments set, and what holding it reads, before anything is
// created.
func sayCommentsPermissions(w io.Writer, target config.GitHubTarget) error {
	if err := sayPermissions(w, target, "comments", github.CommentsPermissions()); err != nil {
		return err
	}

	_, err := fmt.Fprintf(w, "\nPull requests write lets billet write one comment on a pull request saying how its own\n"+
		"jobs ran. GitHub's grant is wider than that: it also reads every pull request on the\n"+
		"repositories the App is installed on, each changed file's patch included, though billet\n"+
		"reads none of it. The runner App keeps no write to pull requests.\n"+
		"THE INSTALLATION IS THE OPT-IN: billet comments only on the repositories you install it on,\n"+
		"so choose them one by one; \"All repositories\" opts in every repository, today's and\n"+
		"tomorrow's. Nothing is written until server.pull_request_comments.enabled is true.\n"+
		"GitHub allows one hour to finish; if it lapses, just run this again.\n\n")

	return err
}

// sayPermissions lists an App's set, for the target, in a stable order.
func sayPermissions(w io.Writer, target config.GitHubTarget, kind string, perms map[string]string) error {
	names := make([]string, 0, len(perms))
	for name := range perms {
		names = append(names, name)
	}

	sort.Strings(names)

	text := fmt.Sprintf("billet requests exactly these permissions for %s's %s App:\n", target.Path(), kind)
	for _, name := range names {
		text += fmt.Sprintf("  %-32s %s\n", name, perms[name])
	}

	_, err := io.WriteString(w, text)

	return err
}

// sayWorkspacesPermissions discloses the workspaces set before anything is created.
func sayWorkspacesPermissions(w io.Writer, target config.GitHubTarget) error {
	if err := sayPermissions(w, target, "workspaces", github.WorkspacesPermissions()); err != nil {
		return err
	}

	_, err := fmt.Fprintf(w, "\nContents write lets a workspace push a branch, and it is the App's alone: the runner App\n"+
		"keeps no Contents permission. billet mints each workspace a token for its one repository,\n"+
		"for an hour, and only after GitHub says the workspace's owner may write to that repository.\n"+
		"Install it on the repositories workspaces may be made for, and no others.\n"+
		"GitHub allows one hour to finish; if it lapses, just run this again.\n\n")

	return err
}

// writeSecondApp records the block in the config at path, in place, rendered
// from planned, the bytes the preflight read: ReplaceConfig refuses a file that no
// longer says them.
func writeSecondApp(env cli.Env, k secondApp, path string, planned []byte, b SecondAppBlock) error {
	rendered, err := renderSecondApp(k, planned, b)
	if err != nil {
		return err
	}

	return ReplaceConfig(env, path, planned, rendered)
}

// renderSecondApp sets a target's block for k in a config's bytes, leaving
// everything else as it was, and proves the result loads with exactly that block.
func renderSecondApp(k secondApp, raw []byte, b SecondAppBlock) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}

	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("the config is not a mapping")
	}

	root := doc.Content[0]

	var (
		gh  *yaml.Node
		err error
	)

	if b.Target == "" || b.Target == config.DefaultTargetName {
		gh, err = mappingFor(root, "github")
	} else {
		gh, err = targetEntryFor(root, b.Target)
	}

	if err != nil {
		return nil, err
	}

	ws, err := mappingFor(gh, k.block)
	if err != nil {
		return nil, err
	}

	SetScalar(ws, "app_id", strconv.FormatInt(b.AppID, 10))
	SetScalar(ws, "installation_id", strconv.FormatInt(b.InstallationID, 10))

	// NO PATH UNDER AN IDENTITY STORE, where the key is the store's parameter (#991).
	if b.PrivateKeyPath != "" {
		SetScalar(ws, "private_key_path", b.PrivateKeyPath)
	} else {
		RemoveScalar(ws, "private_key_path")
	}

	if b.ClientID != "" {
		SetScalar(ws, "client_id", b.ClientID)
	} else {
		RemoveScalar(ws, "client_id")
	}

	var out bytes.Buffer

	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)

	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}

	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}

	// READ BACK AS BILLET READS IT, so a block that renders and does not load, or
	// loads as something else, is found here rather than at the next start.
	cfg, err := config.Parse("rendered config", out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("the config would not load with the %s in it: %w", k.noun, err)
	}

	name := b.Target
	if name == "" {
		name = config.DefaultTargetName
	}

	want := b
	want.Target = name

	if got, ok := k.of(cfg, name); !ok || got != want {
		return nil, fmt.Errorf("the %s does not survive being written into this file", k.noun)
	}

	return out.Bytes(), nil
}

// reportSecondBlock writes why and the block to the first stream that takes them
// whole: the only record of an App that exists, so a stream that fails is not the end.
func reportSecondBlock(k secondApp, b SecondAppBlock, why string, streams ...io.Writer) {
	for _, w := range streams {
		if _, err := io.WriteString(w, why); err != nil {
			continue
		}

		if printSecondBlock(k, w, b) == nil {
			return
		}
	}
}

// printSecondBlock writes the block as YAML for an operator to paste, indented
// for where it goes: under `github:`, or inside the target's `targets:` entry.
func printSecondBlock(k secondApp, w io.Writer, b SecondAppBlock) error {
	where, indent := "Add this under github:", "  "
	if b.Target != "" && b.Target != config.DefaultTargetName {
		where, indent = "Add this inside the targets entry named "+b.Target+":", "    "
	}

	text := where + "\n\n" + indent + k.block + ":\n" + indent + "  app_id: " + strconv.FormatInt(b.AppID, 10) + "\n"

	if b.ClientID != "" {
		text += indent + "  client_id: " + strconv.Quote(b.ClientID) + "\n"
	}

	text += indent + "  installation_id: " + strconv.FormatInt(b.InstallationID, 10) + "\n"

	if b.PrivateKeyPath != "" {
		text += indent + "  private_key_path: " + strconv.Quote(b.PrivateKeyPath) + "\n"
	}

	_, err := io.WriteString(w, text)

	return err
}

// storeKeyCommand is the store-key command that publishes target's key for k from keyPath, for the
// config at cfgPath, quoted for pasting into a shell.
func storeKeyCommand(k secondApp, cfgPath, target, keyPath string) string {
	return cli.ShellArgs([]string{"billet", "github-app", "store-key", k.flag, "--config", cfgPath, "--target", target,
		"--from", keyPath})
}

// storedRecovery says how a second App's key is published, and its block added, when the create
// could not confirm its publication: the block into a copy of the config, store-key against the
// copy, and the block into the live config only once store-key has published, so the live config
// never names the App over a value that is not its key.
//
// THE COPY'S NAME IS ITS OWN, by the App's id, never the key's: a copy made over the key file would
// destroy the only saved key before it is published.
func storedRecovery(k secondApp, cfgPath, target, keyPath string, appID int64) string {
	copied := fmt.Sprintf("%s.publish-%d", cfgPath, appID)
	if copied == keyPath {
		copied += ".yaml"
	}

	return fmt.Sprintf("To finish, once the problem above is fixed (and the App is installed):\n"+
		"  1. copy %s to %s, a file that does not exist yet (never the key's own file), and add the %s block "+
		"below (or with its installation id) to the copy;\n"+
		"  2. publish the key against the copy:\n       %s\n"+
		"     If it says the parameter already holds a value that reads as this key (an earlier attempt "+
		"published it), it is this App's only once BOTH hold: `%s` prints this target's %s line as verified, "+
		"and the parameter's KMS key is the one server.identity.aws_ssm.kms_key_id names (`aws ssm "+
		"describe-parameters`; billet does not check it yet, #2162);\n"+
		"  3. only once one of those holds, and only if %s still names the same identity store "+
		"(server.identity), the same organisation or repository for the target, and no %s for it, as the copy "+
		"did, add the same block to it, then remove the copy; if anything of that changed, start again at 1 "+
		"from it.\n",
		cfgPath, copied, k.block, storeKeyCommand(k, copied, target, keyPath),
		cli.ShellArgs([]string{"billet", "check", "--config", copied}), k.checkWord, cfgPath, k.block)
}

// identityStoreWords names the identity store cfg reads keys from, for an operator to compare.
func identityStoreWords(cfg *config.Config) string {
	if cfg.Server == nil || cfg.Server.IdentitySSM() == nil {
		return "the same identity store"
	}

	ssm := cfg.Server.IdentitySSM()

	return fmt.Sprintf("the identity store in %s under %s", ssm.Region, ssm.Prefix)
}

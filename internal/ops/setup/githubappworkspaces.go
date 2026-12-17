package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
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
}

var workspacesApp = secondApp{
	role: github.RoleWorkspaces, flag: "--workspaces", noun: "workspaces App", block: "workspaces_app",
	keyFile: workspacesKeyFile, say: sayWorkspacesPermissions, keyParam: app.WorkspacesKeyPath,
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
	keyFile: commentsKeyFile, say: sayCommentsPermissions, keyParam: app.CommentsKeyPath,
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

	// THE CONFIG AS THE OPERATOR NAMED IT, absolute and uncleaned, which a printed recovery names and
	// resolves again; and AS THE FILESYSTEM RESOLVES IT, once, here, before anything is read: every read,
	// the plan, the key's default place, the write and the recovery's --expect-config are that one file,
	// so a link moved during the flow names nothing this run acts on.
	givenConfig, err := absoluteAsGiven(o.cfgPath)
	if err != nil {
		return fmt.Errorf("%s: %w", o.cfgPath, err)
	}

	absConfig, err := resolvedPath(o.cfgPath)
	if err != nil {
		return fmt.Errorf("%s: %w", o.cfgPath, err)
	}

	o.cfgPath = absConfig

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
		// A KEY NEVER TRAVELS BETWEEN HOSTS (ADR-025's amendment): the App is created where the broker's
		// keys live, registered there, and named here by its ids alone.
		return fmt.Errorf("%s has server.token_broker, and a brokered deployment holds no key: create the %s where "+
			"the broker's keys live, register it in the broker's file (kind: %s), and name it here by its app_id "+
			"and installation_id alone (%s)", o.cfgPath, k.noun, strings.TrimSuffix(k.block, "_app"),
			config.BrokerSecondAppsFollowUp)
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
		return fmt.Errorf("%s changed while it was read: it has server.token_broker, and a brokered deployment "+
			"holds no %s key; create the App where the broker's keys live (%s)", plan.path, k.noun,
			config.BrokerSecondAppsFollowUp)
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

	// THE PLAN READ THE FILE RESOLVED ABOVE, or this run stops before anything is spent.
	// BY PATH AND BY FILE: a parent redirected while the plan read it keeps the path's spelling and names
	// another file.
	if plan.path != absConfig || sameFile(plan.path, absConfig) != nil {
		return fmt.Errorf("%s is planned as %s, not the file it resolved to, %s; run it again", givenConfig,
			plan.path, absConfig)
	}

	if o.keyPath == "" {
		o.keyPath = filepath.Join(filepath.Dir(absConfig), k.keyFile(target.Name))
	}

	// ABSOLUTE, because the service reads it from its own working directory, which
	// is not the operator's.
	// AND RESOLVED AS THE FILESYSTEM WOULD PLACE IT: its parent through every link and `..` in order, never
	// a lexical clean that may be another directory or filesystem.
	if placed, err := resolvedNewFile(o.keyPath); err == nil {
		o.keyPath = placed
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

			// UNDER A STORE ONE COMMAND PUBLISHES THE KEY AND WRITES THE BLOCK, whether or not the key reached
			// its path; one kept elsewhere is where the error above says.
			if stored {
				from := o.keyPath
				if !keyWritten {
					from = "<the file the error above says holds the key>"
				}

				fmt.Fprintf(env.Stderr, ".\nFix the problem above and install it on %s; then publish its key and "+
					"write its block in one step:\n  %s\n", target.Path(),
					installCommand(k, givenConfig, absConfig, target, planned.Server.IdentitySSM().Region, k.keyParam(planned.Server.IdentitySSM(), target.Name), from,
						SecondAppBlock{AppID: created.ID}))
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
			say := fmt.Sprintf("\nThe %s %d was created and its key saved to %s, but its publication to %s is not "+
				"confirmed:\n  %v\n\n%s is not changed. Do not run this command again. Once the problem above is "+
				"fixed, publish its key and write its block in one step:\n  %s\n", k.noun, result.App.ID, o.keyPath,
				param, err, plan.path, installCommand(k, givenConfig, absConfig, target, planned.Server.IdentitySSM().Region, param, o.keyPath, block))
			if _, werr := io.WriteString(env.Stderr, say); werr != nil {
				fmt.Fprint(env.Stdout, say)
			}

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
		// UNDER A STORE THE SAME ONE STEP WRITES THE BLOCK, against the file as it now is: it proves the key
		// again, publishes it only where the command was made for, or finds it there, and writes the block
		// only where the file still takes it.
		if published {
			say := fmt.Sprintf("\ncould not update %s: %v\nThe App exists, so do not run this command again. Its key "+
				"is published at %s; write its block, against %s as it now is, with:\n  %s\n", plan.path, err,
				k.keyParam(planned.Server.IdentitySSM(), target.Name), plan.path,
				installCommand(k, givenConfig, absConfig, target, planned.Server.IdentitySSM().Region, k.keyParam(planned.Server.IdentitySSM(), target.Name), o.keyPath,
					block))
			if _, werr := io.WriteString(env.Stderr, say); werr != nil {
				fmt.Fprint(env.Stdout, say)
			}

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

// installCommand is the one store-key that publishes target's key for k from keyPath and writes its
// block into the config at cfgPath, quoted for pasting into a shell. An installation not known yet
// is a placeholder the operator fills in.
//
// IT CARRIES WHAT IT WAS MADE FOR, the parameter and the target's organisation or repository, which the
// command holds the config it then reads to: one changed meanwhile publishes nothing.
func installCommand(k secondApp, given, resolved string, target config.GitHubTarget, region, param, keyPath string,
	b SecondAppBlock,
) string {
	installation := "<its installation id>"
	if b.InstallationID > 0 {
		installation = strconv.FormatInt(b.InstallationID, 10)
	}

	return cli.ShellArgs([]string{"billet", "github-app", "store-key", k.flag, "--config", given, "--target",
		target.Name, "--from", keyPath, "--app-id", strconv.FormatInt(b.AppID, 10), "--installation-id", installation,
		"--expect-config", resolved, "--expect-parameter", param, "--expect-target", target.Path(),
		"--expect-region", region})
}

// absoluteAsGiven is path made absolute below the working directory as the kernel holds it, never
// cleaned and never resolved: as the operator named it, for a later run to resolve again.
//
// THE KERNEL'S WORKING DIRECTORY, never $PWD's spelling: os.Getwd answers $PWD where it names the same
// directory, which through a bind mount can be another parent than the one `..` takes.
func absoluteAsGiven(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}

	wd, err := unix.Getwd()
	if err != nil {
		return "", err
	}

	return wd + string(filepath.Separator) + path, nil
}

// resolvedPath is path as the filesystem resolves it, absolute: a relative one is spelled below the
// working directory as the process holds it, never cleaned, and every link and `..` along it is
// resolved in order, as an open of it would.
//
// AND THE SAME FILE AS THE PATH OPENS, by device and inode: a working directory reached through a bind
// mount can spell a parent the open does not take, and a name resolved off another parent is refused.
func resolvedPath(path string) (string, error) {
	abs, err := absoluteAsGiven(path)
	if err != nil {
		return "", err
	}

	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}

	if err := sameFile(path, resolved); err != nil {
		return "", err
	}

	return resolved, nil
}

// sameFile refuses two names that are not one file, by device and inode, each stat'd as the process
// opens it.
func sameFile(given, resolved string) error {
	a, err := os.Stat(given)
	if err != nil {
		return err
	}

	b, err := os.Stat(resolved)
	if err != nil {
		return err
	}

	if !os.SameFile(a, b) {
		return fmt.Errorf("%s opens another file than %s, which it resolves to", given, resolved)
	}

	return nil
}

// resolvedNewFile is a file not yet made, named by path, as the filesystem would place it: the deepest
// part of its path that exists resolved through every link and `..` in order, never cleaned lexically
// first, and the rest, which does not exist and so holds no link, appended as it was spelled.
func resolvedNewFile(path string) (string, error) {
	abs, err := absoluteAsGiven(path)
	if err != nil {
		return "", err
	}

	if name := abs[strings.LastIndexByte(abs, filepath.Separator)+1:]; name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("%s names no file", path)
	}

	// THE DEEPEST PREFIX THAT EXISTS, walked up a component at a time. The part that does not exist is
	// appended as spelled, so it may hold no `..` (which would cancel a component the kernel could not
	// have walked), and a component that is a link whose target is missing is refused, never walked past.
	head, rest := abs, ""

	for {
		resolved, err := filepath.EvalSymlinks(head)
		if err == nil {
			return filepath.Join(resolved, rest), nil
		}

		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}

		if info, lerr := os.Lstat(head); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%s passes through %s, a link to something that does not exist", path, head)
		}

		i := strings.LastIndexByte(head, filepath.Separator)

		component := head[i+1:]
		if component == ".." {
			return "", fmt.Errorf("%s holds .. in a part of its path that does not exist yet", path)
		}

		if i <= 0 {
			return filepath.Join(string(filepath.Separator), component, rest), nil
		}

		rest = filepath.Join(component, rest)
		head = head[:i]
	}
}

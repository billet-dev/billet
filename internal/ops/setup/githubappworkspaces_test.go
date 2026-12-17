package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awsssm"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// workspacesOnboard is the manifest flow for a workspaces App as a test scripts it.
type workspacesOnboard struct {
	calls int
	// seen is what the command had printed when the flow was entered.
	seen string
	// during runs inside the flow, after the App's credentials exist.
	during func()
	// fail ends the flow with an error after the key was saved.
	fail error
	// onCreate is told the App's key as it is issued, before the flow returns.
	onCreate func(pem string)
}

// stubWorkspacesOnboard is the manifest flow: it holds the role and the target it
// was asked for, saves the key, and answers app 4242.
func stubWorkspacesOnboard(t *testing.T, wantOwner string, out *bytes.Buffer) *workspacesOnboard {
	t.Helper()

	return stubSecondOnboard(t, github.RoleWorkspaces, wantOwner, out)
}

// stubSecondOnboard is the manifest flow for a second App of role, as stubWorkspacesOnboard is for a
// workspaces App.
func stubSecondOnboard(t *testing.T, role github.AppRole, wantOwner string, out *bytes.Buffer) *workspacesOnboard {
	t.Helper()

	s := &workspacesOnboard{}
	key := testKey(t)

	prev := Onboard
	t.Cleanup(func() { Onboard = prev })

	Onboard = func(_ context.Context, opts github.OnboardOptions) (*github.Onboarding, error) {
		s.calls++
		s.seen = out.String()

		if opts.Role != role || opts.Actions != github.ActionsNone || opts.PullRequests {
			t.Errorf("the flow was asked for role %d with actions %d and pull requests %v, want role %d and "+
				"neither", opts.Role, opts.Actions, opts.PullRequests, role)
		}

		if opts.Target.Owner != wantOwner {
			t.Errorf("the flow was asked for %s, want the target's owner %s", opts.Target, wantOwner)
		}

		app := &github.App{ID: 4242, ClientID: "Iv1.ws", PEM: string(key)}
		if s.onCreate != nil {
			s.onCreate(app.PEM)
		}

		if err := opts.OnAppCreated(app); err != nil {
			return nil, err
		}

		if s.during != nil {
			s.during()
		}

		if s.fail != nil {
			return nil, s.fail
		}

		// AS github.Onboard DOES: nothing downstream may read the key from what it answers.
		app.Forget()

		return &github.Onboarding{App: app, Installation: &github.Installation{ID: 8484}}, nil
	}

	return s
}

// workspacesFixture is a config that loads, with the runner App for acme and a
// targets entry for beta, and a comment that must survive the edit.
func workspacesFixture(t *testing.T, extra string) string {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "billet.yaml")

	body := "# operators' note: keep me\nserver:\n  listen: 127.0.0.1:7717\n  state_dir: " +
		filepath.Join(dir, "state") + "\n  max_vcpu: 8\n  max_memory: 32GiB\n" + extra +
		"github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n  private_key_path: " +
		filepath.Join(dir, "app.pem") + "\ntargets:\n  - name: beta\n    org: beta\n    app_id: 3\n" +
		"    installation_id: 4\n    private_key_path: " + filepath.Join(dir, "beta.pem") + "\n"

	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}

	return path
}

func runCreate(t *testing.T, out *bytes.Buffer, args ...string) error {
	t.Helper()

	return GitHubAppCreate(t.Context(), cli.Env{Stdout: out, Stderr: out, Getenv: func(string) string { return "" }},
		append([]string{"--no-browser"}, args...))
}

func TestAWorkspacesAppIsRecordedUnderItsTarget(t *testing.T) {
	for _, tc := range []struct{ target, owner, keyFile string }{
		{config.DefaultTargetName, "acme", "workspaces-app-private-key.pem"},
		{"beta", "beta", "workspaces-app-private-key-beta.pem"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			path := workspacesFixture(t, "")

			var out bytes.Buffer

			flow := stubWorkspacesOnboard(t, tc.owner, &out)

			if err := runCreate(t, &out, "--workspaces", "--config", path, "--target", tc.target); err != nil {
				t.Fatalf("create: %v\n%s", err, out.String())
			}

			if flow.calls != 1 {
				t.Errorf("the flow ran %d times", flow.calls)
			}

			// DISCLOSED BEFORE THE FLOW, not after it.
			if !strings.Contains(flow.seen, "contents") || !strings.Contains(flow.seen, "pull_requests") {
				t.Errorf("the permissions were not disclosed before the flow:\n%s", flow.seen)
			}

			cfg, err := config.Load(path)
			if err != nil {
				t.Fatalf("the edited config does not load: %v", err)
			}

			target, _ := cfg.GitHubTarget(tc.target)
			// BESIDE THE CONFIG AS THE FILESYSTEM RESOLVES IT, where the create reads it.
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}

			keyPath := filepath.Join(dir, tc.keyFile)

			if w := target.WorkspacesApp; w == nil || *w != (config.WorkspacesAppConfig{AppID: 4242, ClientID: "Iv1.ws",
				InstallationID: 8484, PrivateKeyPath: keyPath}) {
				t.Errorf("target %s's workspaces App is %+v", tc.target, target.WorkspacesApp)
			}

			if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("the key at %s: %v, %v", keyPath, info, err)
			}

			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(string(body), "# operators' note: keep me") {
				t.Errorf("the edit lost the operator's comment:\n%s", body)
			}
		})
	}
}

// A CONFIG CHANGED WHILE THE BROWSER WAS OPEN IS LEFT AS IT IS: the App exists, so
// the run exits 0 and prints the block where it goes, never an edit of what the
// file used to say.
func TestAConfigChangedDuringTheFlowIsNotOverwritten(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "beta", &out)
	flow.during = func() {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := f.WriteString("# another run's edit\n"); err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if err := runCreate(t, &out, "--workspaces", "--config", path, "--target", "beta"); err != nil {
		t.Fatalf("a run whose config write failed exited with %v, which reads as \"run it again\"", err)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "workspaces_app") || !strings.Contains(string(body), "# another run's edit") {
		t.Errorf("the changed config was overwritten:\n%s", body)
	}

	want := "Add this inside the targets entry named beta:\n\n    workspaces_app:\n      app_id: 4242\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("the block was not printed where it goes; want %q in:\n%s", want, out.String())
	}
}

// A BLOCK INSTALLED BETWEEN THE FIRST READ AND THE PLAN'S IS SEEN BEFORE THE APP
// EXISTS: the plan's own bytes decide, so no second App is made for a target another
// run has just given one.
func TestABlockInstalledBeforeThePlanIsSeenBeforeTheFlow(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "beta", &out)

	prev := loadWorkspacesConfig
	t.Cleanup(func() { loadWorkspacesConfig = prev })

	loadWorkspacesConfig = func(p string) (*config.Config, error) {
		cfg, err := prev(p)

		body := strings.Replace(string(mustRead(t, p)), "    installation_id: 4\n",
			"    installation_id: 4\n    workspaces_app:\n      app_id: 77\n      installation_id: 78\n"+
				"      private_key_path: "+filepath.Join(filepath.Dir(p), "other.pem")+"\n", 1)
		if werr := os.WriteFile(p, []byte(body), 0o640); werr != nil {
			t.Fatal(werr)
		}

		return cfg, err
	}

	err := runCreate(t, &out, "--workspaces", "--config", path, "--target", "beta")
	if err == nil || !strings.Contains(err.Error(), "changed while it was read") {
		t.Errorf("a block installed between the reads: %v", err)
	}

	if flow.calls != 0 {
		t.Errorf("the App was created (%d flows) over a block another run installed", flow.calls)
	}
}

// THE RECOVERY BLOCK SURVIVES A STREAM THAT FAILS: written whole to stdout when
// stderr takes nothing, with every field of the App, indented for its targets entry.
func TestTheRecoveryBlockFallsBackToStdout(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "beta", &out)
	flow.during = func() {
		if err := os.WriteFile(path, append(mustRead(t, path), "# changed\n"...), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	env := cli.Env{Stdout: &out, Stderr: failingWriter{}, Getenv: func(string) string { return "" }}
	if err := GitHubAppCreate(t.Context(), env, []string{"--no-browser", "--workspaces", "--config", path,
		"--target", "beta"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}

	keyPath := filepath.Join(dir, "workspaces-app-private-key-beta.pem")
	want := "    workspaces_app:\n      app_id: 4242\n      client_id: \"Iv1.ws\"\n      installation_id: 8484\n" +
		"      private_key_path: \"" + keyPath + "\"\n"

	if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "do not run this command again") {
		t.Errorf("stdout does not carry the whole block; want %q in:\n%s", want, out.String())
	}
}

// ADJACENT RUNNER APPS DO NOT BLOCK THE PREFLIGHT: its probe is no runner's App.
func TestAdjacentRunnerAppsDoNotBlockTheProbe(t *testing.T) {
	path := workspacesFixture(t, "")
	if err := os.WriteFile(path, []byte(strings.Replace(string(mustRead(t, path)), "    app_id: 3\n",
		"    app_id: 2\n", 1)), 0o640); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	stubWorkspacesOnboard(t, "acme", &out)

	if err := runCreate(t, &out, "--workspaces", "--config", path); err != nil {
		t.Errorf("a target whose App id is one below another's: %v\n%s", err, out.String())
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// failingWriter takes nothing.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("this stream takes nothing") }

// A FAILURE AFTER THE APP EXISTS NAMES IT, so the record of it survives.
func TestAFailureAfterTheAppExistsNamesIt(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "acme", &out)
	flow.fail = errors.New("the installation never arrived")

	err := runCreate(t, &out, "--workspaces", "--config", path)
	if err == nil {
		t.Fatal("the installation's failure was not returned")
	}

	if !strings.Contains(out.String(), "The workspaces App 4242 was created and its key saved to") {
		t.Errorf("the failure does not name the App that exists:\n%s", out.String())
	}
}

// A RELATIVE --config STILL RECORDS AN ABSOLUTE KEY PATH: the service reads it from
// its own working directory.
func TestTheKeyPathRecordedIsAbsolute(t *testing.T) {
	path := workspacesFixture(t, "")
	t.Chdir(filepath.Dir(path))

	var out bytes.Buffer

	stubWorkspacesOnboard(t, "acme", &out)

	if err := runCreate(t, &out, "--workspaces", "--config", "billet.yaml"); err != nil {
		t.Fatalf("create: %v\n%s", err, out.String())
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if w := cfg.GitHub.WorkspacesApp; w == nil || !filepath.IsAbs(w.PrivateKeyPath) {
		t.Errorf("the recorded key path is not absolute: %+v", w)
	}
}

// plainFixture is workspacesFixture with nothing added.
func plainFixture(t *testing.T) string {
	t.Helper()

	return workspacesFixture(t, "")
}

// storeFixture is workspacesFixture under the aws-ssm identity backend, its key paths gone, as the
// store refuses them.
func storeFixture(t *testing.T) string {
	t.Helper()

	path := workspacesFixture(t, "  identity_dir: "+t.TempDir()+"\n  identity:\n    backend: aws-ssm\n"+
		"    aws_ssm:\n      region: us-west-2\n      prefix: /billet/prod\n")

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(string(body), "\n")
	kept := lines[:0]

	for _, l := range lines {
		if !strings.Contains(l, "private_key_path") && !strings.Contains(l, "state_dir") {
			kept = append(kept, l)
		}
	}

	if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")), 0o640); err != nil {
		t.Fatal(err)
	}

	return path
}

// keyStore is the identity store a second App's publication is stubbed into: what it held before,
// and each name it was asked to put, with the file the key was published from, read at the put.
type keyStore struct {
	held map[string]string
	// plain names a held value kept as a String rather than a SecureString.
	plain map[string]bool
	err   error
	// file is the key's file, whose bytes must be the value put, read when the put is asked.
	file string
	put  []string
	// noVersion answers a put that landed with no version; getErr fails every read of a held value.
	noVersion bool
	getErr    error
	// unproved refuses every key store-key asks GitHub to prove.
	unproved error
	// deny refuses every put before the parameter is looked at, as AccessDenied does.
	deny error
	// proved is each App a key was proved against, by its block in the config it was proved with.
	proved []SecondAppBlock
}

// provedWith reports whether a key was proved against the App and installation named.
func (ks *keyStore) provedWith(appID, installationID int64) bool {
	for _, b := range ks.proved {
		if b.AppID == appID && b.InstallationID == installationID {
			return true
		}
	}

	return false
}

// stubSecondKeyStore stubs the publication seams over a keyStore answering err to each put that
// finds nothing held.
func stubSecondKeyStore(t *testing.T, err error) *keyStore {
	t.Helper()

	ks := &keyStore{held: map[string]string{}, plain: map[string]bool{}, err: err}

	prevPut, prevGet, prevProve := putSecondKey, getSecondKey, proveSecondKey
	t.Cleanup(func() { putSecondKey, getSecondKey, proveSecondKey = prevPut, prevGet, prevProve })

	proveSecondKey = func(_ context.Context, cfg *config.Config, k secondApp, target config.GitHubTarget,
		_ []byte,
	) error {
		if b, ok := k.of(cfg, target.Name); ok {
			ks.proved = append(ks.proved, b)
		}

		return ks.unproved
	}

	putSecondKey = func(_ context.Context, _ *config.IdentitySSMConfig, name, value string,
		opts awsssm.PutOptions,
	) (int64, error) {
		if opts.Overwrite {
			t.Errorf("%s was published with overwrite", name)
		}

		// THE FILE FIRST: it holds exactly what is published, already, when the put is asked.
		if ks.file != "" {
			raw, err := os.ReadFile(ks.file)
			if err != nil || string(raw) != value {
				t.Errorf("%s was published before its file held it, or something else (%v)", name, err)
			}
		}

		ks.put = append(ks.put, name)

		if ks.deny != nil {
			return 0, ks.deny
		}

		if _, held := ks.held[name]; held {
			return 0, awsssm.ErrAlreadyExists
		}

		if ks.err != nil {
			return 0, ks.err
		}

		ks.held[name] = value

		if ks.noVersion {
			return 0, nil
		}

		return 1, nil
	}

	getSecondKey = func(_ context.Context, _ *config.IdentitySSMConfig, name string) (awsssm.Parameter, error) {
		if ks.getErr != nil {
			return awsssm.Parameter{}, ks.getErr
		}

		v, ok := ks.held[name]
		if !ok {
			return awsssm.Parameter{}, awsssm.ErrNotFound
		}

		typ := "SecureString"
		if ks.plain[name] {
			typ = "String"
		}

		return awsssm.Parameter{Name: name, Value: v, Type: typ, Version: 1}, nil
	}

	return ks
}

// UNDER AN IDENTITY STORE THE KEY IS PUBLISHED, NEVER NAMED BY A PATH (#991): the file is written
// first, the store's parameter put without overwrite, and only then the block, with no path, so it
// loads. A publication that fails, or finds another value there, leaves the file and the config as
// they were and says the command that publishes it, with the config it reads; one that finds this
// very key there is a publication done.
func TestASecondAppUnderTheStoreIsPublished(t *testing.T) {
	for _, tc := range []struct {
		name, flag, param, file string
		role                    github.AppRole
		// held is what the store held at the parameter beforehand: "" nothing, "same" this key.
		held    string
		err     error
		written bool
		say     string
	}{
		{"published", "--workspaces", "/billet/prod/github-workspaces-app-key", "workspaces-app-private-key.pem",
			github.RoleWorkspaces, "", nil, true, "Published the private key to AWS Parameter Store"},
		{"a comments App", "--comments", "/billet/prod/github-comments-app-key", "comments-app-private-key.pem",
			github.RoleComments, "", nil, true, "Published the private key to AWS Parameter Store"},
		{"this key already there", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "same", nil, false,
			"reads as this key, which a read cannot prove current"},
		{"another value there", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "another", nil, false,
			"already holds a value that is not this key as a SecureString"},
		{"this key there as a plain String", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "plain", nil, false, "not this key as a SecureString"},
		{"a refused put over another's value", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "denied", nil, false,
			"so whether it holds this key is not known"},
		{"a refused put over a stale read of this key", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "denysame", nil, false,
			"so whether it holds this key is not known"},
		{"a put that cannot be read back", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "noreadback", nil, false,
			"reading it back did not show this key"},
		{"an occupant that cannot be read", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "unreadable", nil, false,
			"already holds a value that could not be read"},
		{"a put answered with no version", "--workspaces", "/billet/prod/github-workspaces-app-key",
			"workspaces-app-private-key.pem", github.RoleWorkspaces, "noversion", nil, false,
			"answered /billet/prod/github-workspaces-app-key's publication with no version"},
		{"the store failing", "--comments", "/billet/prod/github-comments-app-key", "comments-app-private-key.pem",
			github.RoleComments, "", errors.New("AccessDenied"), false, "publish its key and write its block in one step:\n  billet github-app store-key --comments --config "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer

			flow := stubSecondOnboard(t, tc.role, "acme", &out)
			ks := stubSecondKeyStore(t, tc.err)
			path := storeFixture(t)
			ks.file = filepath.Join(filepath.Dir(path), tc.file)

			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			switch tc.held {
			case "another":
				ks.held[tc.param] = string(testKey(t))
			case "unreadable":
				ks.held[tc.param] = string(testKey(t))
				ks.getErr = errors.New("AccessDeniedException")
			case "noversion":
				ks.noVersion = true
			case "noreadback":
				ks.getErr = errors.New("AccessDeniedException")
			case "denied":
				ks.held[tc.param] = string(testKey(t))
				ks.deny = errors.New("AccessDeniedException")
			}

			if tc.held == "denysame" {
				// A READ STILL SHOWING THIS KEY, DELETED A MOMENT AGO, BESIDE A PUT THE STORE REFUSES.
				flow.onCreate = func(pem string) { ks.held[tc.param] = pem }
				ks.deny = errors.New("AccessDeniedException")
			}

			if tc.held == "same" || tc.held == "plain" {
				// THE FLOW'S OWN KEY, put there by a run before this one.
				flow.onCreate = func(pem string) { ks.held[tc.param] = pem }
				ks.plain[tc.param] = tc.held == "plain"
			}

			if err := runCreate(t, &out, tc.flag, "--config", path); err != nil {
				t.Fatalf("create under the store: %v\n%s", err, out.String())
			}

			if flow.calls != 1 || len(ks.put) != 1 || ks.put[0] != tc.param {
				t.Errorf("%d flows, published %v, want one, to %s", flow.calls, ks.put, tc.param)
			}

			if !strings.Contains(out.String(), tc.say) {
				t.Errorf("it did not say %q:\n%s", tc.say, out.String())
			}

			if _, err := os.Stat(ks.file); err != nil {
				t.Errorf("the key's file is not kept beside the config: %v", err)
			}

			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if !tc.written {
				if !bytes.Equal(before, after) {
					t.Errorf("a key that was not published got its block written:\n%s", after)
				}

				// THE ONE COMMAND IT PRINTED WORKS AS SAID where the parameter is free: run against the live
				// config, it publishes the key and writes the block.
				if tc.err != nil {
					ks.err = nil

					again, err := runPrintedStoreKey(t, out.String())
					if err != nil {
						t.Fatalf("the printed command, run: %v\n%s", err, again)
					}

					if !ks.provedWith(4242, 8484) {
						t.Errorf("the key was proved against %+v, not the block the command writes", ks.proved)
					}

					if _, held := ks.held[tc.param]; !held {
						t.Errorf("the printed command did not publish %s", tc.param)
					}

					cfg, err := config.Load(path)
					if err != nil {
						t.Fatal(err)
					}

					k := workspacesApp
					if tc.flag == "--comments" {
						k = commentsApp
					}

					if b, ok := k.of(cfg, config.DefaultTargetName); !ok || b.AppID != 4242 || b.InstallationID != 8484 ||
						b.PrivateKeyPath != "" {
						t.Errorf("the printed command wrote %+v (%v), want App 4242 at installation 8484", b, ok)
					}
				}

				return
			}

			cfg, err := config.Load(path)
			if err != nil {
				t.Fatalf("the config written does not load: %v", err)
			}

			block, ok := workspacesApp.of(cfg, config.DefaultTargetName)
			if tc.flag == "--comments" {
				block, ok = commentsApp.of(cfg, config.DefaultTargetName)
			}

			if !ok || block.AppID != 4242 || block.PrivateKeyPath != "" {
				t.Errorf("the block written is %+v (%v), want App 4242 and no path", block, ok)
			}
		})
	}
}

// EVERYTHING IT CAN REFUSE IS REFUSED BEFORE THE APP EXISTS.
func TestAWorkspacesCreateRefusesBeforeTheAppExists(t *testing.T) {
	broker := "  token_broker:\n    url: https://broker.internal:8443\n" +
		"    client_key_path: /etc/billet/broker-client.key\n"

	for _, tc := range []struct {
		name string
		cfg  func(t *testing.T) string
		args []string
		want string
	}{
		{"no config", func(*testing.T) string { return "" }, nil, "needs --config"},
		{"an unknown target", plainFixture,
			[]string{"--target", "gamma"}, "declares no target \"gamma\""},
		{"a scope flag", plainFixture,
			[]string{"--org", "other"}, "--org does not go with --workspaces"},
		{"an actions flag", plainFixture,
			[]string{"--actions-write"}, "--actions-write does not go with --workspaces"},
		{"pull requests read", plainFixture,
			[]string{"--pull-requests-read"}, "--pull-requests-read does not go with --workspaces"},
		{"a shared runner App", plainFixture,
			[]string{"--app", "default"}, "--app does not go with --workspaces"},
		{"a new runner App", plainFixture,
			[]string{"--new-app"}, "--new-app does not go with --workspaces"},
		{"one already there", func(t *testing.T) string {
			t.Helper()

			path := workspacesFixture(t, "")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(string(body), "  installation_id: 2\n", "  installation_id: 2\n  workspaces_app:\n"+
				"    app_id: 9\n    installation_id: 10\n    private_key_path: /etc/billet/ws.pem\n", 1)
			if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
				t.Fatal(err)
			}

			return path
		}, nil, "already has a workspaces App"},
		{"the runner App's own key path", plainFixture,
			// THE RENDER REFUSES ONE SPELLING, the host's file check another (a temp dir is a link on macOS).
			[]string{"--key-path", "APPKEY"}, "cannot take the workspaces App|are one file on this host"},
		{"a broker", func(t *testing.T) string {
			t.Helper()

			path := workspacesFixture(t, broker)
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// A BROKER REFUSES A KEY PATH, so the fixture's paths go.
			lines := strings.Split(string(body), "\n")
			kept := lines[:0]
			for _, l := range lines {
				if !strings.Contains(l, "private_key_path") {
					kept = append(kept, l)
				}
			}
			if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")), 0o640); err != nil {
				t.Fatal(err)
			}

			return path
		}, nil, "create the workspaces App where the broker's keys live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer

			flow := stubWorkspacesOnboard(t, "acme", &out)

			path := tc.cfg(t)
			args := []string{"--workspaces"}

			if path != "" {
				args = append(args, "--config", path)
			}

			for _, a := range tc.args {
				args = append(args, strings.ReplaceAll(a, "APPKEY", filepath.Join(filepath.Dir(path), "app.pem")))
			}

			err := runCreate(t, &out, args...)
			if err == nil || !slices.ContainsFunc(strings.Split(tc.want, "|"), func(w string) bool {
				return strings.Contains(err.Error(), w)
			}) {
				t.Fatalf("create = %v, want it to say %q\n%s", err, tc.want, out.String())
			}

			if flow.calls != 0 {
				t.Errorf("the App was created (%d flows) before the refusal", flow.calls)
			}
		})
	}
}

// STORE-KEY PUBLISHES A SECOND APP'S KEY UNDER ITS OWN LEAF (#991), only for a target that declares
// that App, one App at a time, never with overwrite.
func TestStoreKeyPublishesASecondAppsKey(t *testing.T) {
	put := stubSecondKeyStore(t, nil)
	path := storeFixture(t)

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	edited := strings.Replace(string(body), "  installation_id: 2\n", "  installation_id: 2\n  workspaces_app:\n"+
		"    app_id: 9\n    installation_id: 10\n", 1)
	if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
		t.Fatal(err)
	}

	from := filepath.Join(t.TempDir(), "ws.pem")
	if err := os.WriteFile(from, testKey(t), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--workspaces", "--target", "beta"}, "target beta declares no workspaces App"},
		{[]string{"--comments", "--target", "default"}, "target default declares no comments App"},
		{[]string{"--workspaces", "--comments"}, "--workspaces and --comments name two Apps"},
	} {
		err := githubAppStoreKey(t.Context(), env, append([]string{"--config", path, "--from", from}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("store-key %v = %v, want it to say %q", tc.args, err, tc.want)
		}
	}

	if len(put.put) != 0 {
		t.Fatalf("a refused store-key published %v", put.put)
	}

	if err := githubAppStoreKey(t.Context(), env, []string{"--config", path, "--from", from, "--workspaces",
		"--target", "default"}); err != nil {
		t.Fatalf("store-key --workspaces: %v\n%s", err, out.String())
	}

	if len(put.put) != 1 || put.put[0] != "/billet/prod/github-workspaces-app-key" {
		t.Errorf("store-key --workspaces published %v, want /billet/prod/github-workspaces-app-key", put.put)
	}

	// A KEY GITHUB DOES NOT PROVE THE APP'S IS NEVER PUBLISHED, and a key pasted for its path is refused
	// without being echoed.
	put.unproved = errors.New("the key signs for no such App")
	delete(put.held, "/billet/prod/github-workspaces-app-key")
	put.put = nil

	err = githubAppStoreKey(t.Context(), env, []string{"--config", path, "--from", from, "--workspaces", "--target",
		config.DefaultTargetName})
	if err == nil || !strings.Contains(err.Error(), "nothing was published") || len(put.put) != 0 {
		t.Errorf("store-key of an unproved key: %v, published %v", err, put.put)
	}

	// A FILE WHOSE FIRST KEY IS DAMAGED AHEAD OF A GOOD SECOND IS REFUSED: pem.Decode would skip the first.
	damaged := filepath.Join(t.TempDir(), "damaged.pem")
	first := bytes.Replace(testKey(t), []byte("-----END RSA PRIVATE KEY-----"), []byte("-----EN"), 1)
	if err := os.WriteFile(damaged, append(first, testKey(t)...), 0o600); err != nil {
		t.Fatal(err)
	}

	put.unproved = nil

	err = githubAppStoreKey(t.Context(), env, []string{"--config", path, "--from", damaged, "--workspaces",
		"--target", config.DefaultTargetName})
	if err == nil || len(put.put) != 0 {
		t.Errorf("store-key of a damaged key ahead of a good one: %v, published %v", err, put.put)
	}

	// A FILE OF TWO KEYS IS REFUSED: GitHub proves the first alone.
	two := filepath.Join(t.TempDir(), "two.pem")
	if err := os.WriteFile(two, append(testKey(t), testKey(t)...), 0o600); err != nil {
		t.Fatal(err)
	}

	put.unproved = nil

	err = githubAppStoreKey(t.Context(), env, []string{"--config", path, "--from", two, "--workspaces", "--target",
		config.DefaultTargetName})
	if err == nil || !strings.Contains(err.Error(), "more than one key") || len(put.put) != 0 {
		t.Errorf("store-key of a file of two keys: %v, published %v", err, put.put)
	}

	pasted := string(testKey(t))
	err = githubAppStoreKey(t.Context(), env, []string{"--config", path, "--from", pasted, "--workspaces"})
	if err == nil || strings.Contains(err.Error(), "PRIVATE KEY") || !strings.Contains(err.Error(), "--from holds") {
		t.Errorf("store-key --from a pasted key: %v", err)
	}

	// UNDER THE FILE BACKEND IT NAMES THE FIELD OF THE APP THE KEY IS FOR, never the runner App's.
	file := workspacesFixture(t, "")
	err = githubAppStoreKey(t.Context(), env, []string{"--config", file, "--from", from, "--workspaces"})
	if err == nil || !strings.Contains(err.Error(), "workspaces_app.private_key_path is where it goes") {
		t.Errorf("store-key --workspaces under the file backend: %v", err)
	}
}

// THE KEY IS PUBLISHED WHERE THE CONFIG IT IS WRITTEN INTO READS IT (#991): a prefix changed
// between the first read and the plan's is the plan's, since that is the file the deployment runs.
func TestASecondAppIsPublishedWhereThePlannedConfigReadsIt(t *testing.T) {
	var out bytes.Buffer

	stubWorkspacesOnboard(t, "acme", &out)
	ks := stubSecondKeyStore(t, nil)
	path := storeFixture(t)

	prev := loadWorkspacesConfig
	t.Cleanup(func() { loadWorkspacesConfig = prev })

	loadWorkspacesConfig = func(p string) (*config.Config, error) {
		cfg, err := config.Load(p)
		if err == nil {
			stale := *cfg.Server.Identity.AWSSSM
			stale.Prefix = "/billet/stale"
			cfg.Server.Identity.AWSSSM = &stale
		}

		return cfg, err
	}

	if err := runCreate(t, &out, "--workspaces", "--config", path); err != nil {
		t.Fatalf("create: %v\n%s", err, out.String())
	}

	if len(ks.put) != 1 || ks.put[0] != "/billet/prod/github-workspaces-app-key" {
		t.Errorf("published %v, want /billet/prod/github-workspaces-app-key, where the file written reads it", ks.put)
	}
}

// A VALUE ALREADY AT THE PARAMETER THAT COULD NOT BE READ IS COULD-NOT-TELL: neither published nor
// called another's, and nothing is replaced.
func TestAPublicationWhoseHeldValueCannotBeReadSaysSo(t *testing.T) {
	ks := stubSecondKeyStore(t, nil)
	ks.held["/billet/prod/github-workspaces-app-key"] = "something"

	prevGet := getSecondKey
	t.Cleanup(func() { getSecondKey = prevGet })

	getSecondKey = func(context.Context, *config.IdentitySSMConfig, string) (awsssm.Parameter, error) {
		return awsssm.Parameter{}, errors.New("AccessDeniedException")
	}

	cfg, err := config.Load(storeFixture(t))
	if err != nil {
		t.Fatal(err)
	}

	err = publishSecondKey(t.Context(), cfg, workspacesApp, config.DefaultTargetName, testKey(t))
	if err == nil || errors.Is(err, errKeyNameTaken) || !strings.Contains(err.Error(), "could not be told") {
		t.Errorf("a held value that could not be read answered %v, want could-not-tell", err)
	}
}

// A KEY PUBLISHED AND READ BACK, WHOSE CONFIG CHANGED DURING THE FLOW, IS FINISHED BY THE ONE COMMAND: run
// against the file as it now is, it finds its own key there, which GitHub proves the App's, and writes
// the block.
func TestAPublishedKeyWhoseConfigChangedNeedsNoPublicationAgain(t *testing.T) {
	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "acme", &out)
	ks := stubSecondKeyStore(t, nil)
	path := storeFixture(t)

	flow.during = func() {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := f.WriteString("# another run's edit\n"); err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if err := runCreate(t, &out, "--workspaces", "--config", path); err != nil {
		t.Fatalf("create: %v\n%s", err, out.String())
	}

	if len(ks.put) != 1 || !strings.Contains(out.String(), "billet github-app store-key --workspaces --config ") ||
		!strings.Contains(out.String(), "--app-id 4242 --installation-id 8484") {
		t.Fatalf("published %v; the recovery said:\n%s", ks.put, out.String())
	}

	// THE FILE AS IT NOW IS STILL NAMES WHAT THE COMMAND WAS MADE FOR: it finds its own key and writes.
	again, err := runPrintedStoreKey(t, out.String())
	if err != nil {
		t.Fatalf("the printed command, run: %v\n%s", err, again)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if w := cfg.GitHub.WorkspacesApp; w == nil || w.AppID != 4242 || !strings.Contains(again, "already holds this key") {
		t.Errorf("the block written is %+v; the command said:\n%s", w, again)
	}
}

// A PRINTED COMMAND RUN AFTER ITS CONFIG CHANGED STORE PUBLISHES NOTHING: it carries the region and the
// parameter it was made for, which GitHub's proof alone would not catch.
func TestAPrintedStoreKeyRefusesAConfigThatNowNamesAnotherStore(t *testing.T) {
	for name, tc := range map[string]struct{ from, to, says string }{
		"another prefix": {"prefix: /billet/prod", "prefix: /billet/staging",
			"the command was made for /billet/prod/github-workspaces-app-key"},
		"another region": {"region: us-west-2", "region: us-east-1", "the command was made for us-west-2"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer

			stubWorkspacesOnboard(t, "acme", &out)
			ks := stubSecondKeyStore(t, errors.New("AccessDenied"))
			path := storeFixture(t)

			if err := runCreate(t, &out, "--workspaces", "--config", path); err != nil {
				t.Fatalf("create: %v\n%s", err, out.String())
			}

			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			moved := strings.Replace(string(body), tc.from, tc.to, 1)
			if moved == string(body) {
				t.Fatalf("the fixture holds no %q", tc.from)
			}

			if err := os.WriteFile(path, []byte(moved), 0o640); err != nil {
				t.Fatal(err)
			}

			ks.err = nil
			ks.put = nil

			again, err := runPrintedStoreKey(t, out.String())
			if err == nil || !strings.Contains(err.Error(), tc.says) || len(ks.put) != 0 {
				t.Errorf("the printed command against a moved store: %v, published %v\n%s", err, ks.put, again)
			}
		})
	}
}

// A CONFIG NAMED RELATIVE TO A SYMLINKED WORKING DIRECTORY IS THE FILE AN OPEN OF IT READS: `..` is
// taken after the link, never cleaned away before it.
func TestAConfigPathIsResolvedAsAnOpenResolvesIt(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "deploy", "prod", "run")

	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "deploy", "prod", "billet.yaml"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "billet.yaml"), []byte("decoy"), 0o640); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "current")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	t.Chdir(link)

	got, err := resolvedPath("../billet.yaml")
	if err != nil {
		t.Fatal(err)
	}

	want, err := filepath.EvalSymlinks(filepath.Join(dir, "deploy", "prod", "billet.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if got != want {
		t.Errorf("resolvedPath(../billet.yaml) below a link to %s = %s, want %s", realDir, got, want)
	}
}

// AN EXPLICIT ZERO IS STILL A RECOVERY ASKED FOR, never a fall through to another App's parameter.
func TestAnInstallingFlagOfZeroIsRefused(t *testing.T) {
	ks := stubSecondKeyStore(t, nil)
	path := storeFixture(t)

	from := filepath.Join(t.TempDir(), "ws.pem")
	if err := os.WriteFile(from, testKey(t), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

	for _, args := range [][]string{
		{"--config", path, "--target", config.DefaultTargetName, "--from", from, "--app-id", "0", "--installation-id", "0"},
		{"--workspaces", "--config", path, "--target", config.DefaultTargetName, "--from", from, "--app-id", "0",
			"--installation-id", "0", "--expect-parameter", "x", "--expect-target", "acme"},
	} {
		if err := githubAppStoreKey(t.Context(), env, args); err == nil {
			t.Errorf("store-key %v succeeded", args)
		}
	}

	if len(ks.put) != 0 {
		t.Errorf("a refused store-key published %v", ks.put)
	}
}

// runPrintedStoreKey runs the billet github-app store-key command printed in out, word for word as a
// POSIX shell would split it, and answers what it said.
func runPrintedStoreKey(t *testing.T, out string) (string, error) {
	t.Helper()

	var line string

	for _, l := range strings.Split(out, "\n") {
		if i := strings.Index(l, "billet github-app store-key "); i >= 0 {
			line = l[i:]
		}
	}

	if line == "" {
		t.Fatalf("no store-key command was printed:\n%s", out)
	}

	words := shellWords(t, line)

	var said bytes.Buffer

	env := cli.Env{Stdout: &said, Stderr: &said, Getenv: func(string) string { return "" }}
	err := githubAppStoreKey(t.Context(), env, words[3:])

	return said.String(), err
}

// THE ONE COMMAND WRITES NOTHING IT CANNOT PROVE: a key GitHub does not prove the App's, another's
// value at the parameter, or a config that already declares the App leaves the store and the file as
// they were.
func TestTheInstallingStoreKeyWritesNothingUnproved(t *testing.T) {
	path := storeFixture(t)

	from := filepath.Join(t.TempDir(), "ws.pem")
	if err := os.WriteFile(from, testKey(t), 0o600); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}

	args := []string{"--workspaces", "--config", path, "--target", config.DefaultTargetName, "--from", from,
		"--app-id", "4242", "--installation-id", "8484", "--expect-config", resolved, "--expect-parameter",
		"/billet/prod/github-workspaces-app-key", "--expect-target", "acme", "--expect-region", "us-west-2"}

	for name, stage := range map[string]func(*keyStore){
		"unproved":      func(ks *keyStore) { ks.unproved = errors.New("the key signs for no such App") },
		"another value": func(ks *keyStore) { ks.held["/billet/prod/github-workspaces-app-key"] = string(testKey(t)) },
	} {
		t.Run(name, func(t *testing.T) {
			ks := stubSecondKeyStore(t, nil)
			stage(ks)

			var out bytes.Buffer

			env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
			if err := githubAppStoreKey(t.Context(), env, args); err == nil {
				t.Fatalf("the command succeeded:\n%s", out.String())
			}

			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if !bytes.Equal(before, after) {
				t.Errorf("the config was written:\n%s", after)
			}

			if name == "unproved" && len(ks.put) != 0 {
				t.Errorf("an unproved key was published: %v", ks.put)
			}
		})
	}

	// HALF THE FLAGS, OR THE FLAGS FOR AN APP ALREADY DECLARED, ARE REFUSED.
	stubSecondKeyStore(t, nil)

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
	if err := githubAppStoreKey(t.Context(), env, []string{"--workspaces", "--config", path, "--from", from,
		"--app-id", "4242"}); err == nil || !strings.Contains(err.Error(), "are all required") {
		t.Errorf("--app-id alone: %v", err)
	}
}

// A PRINTED COMMAND WHOSE CONFIG LINK NOW NAMES ANOTHER FILE ACTS ON NEITHER: the file it was made for may
// be a retired release's, and the live one is not the one it checked.
func TestAPrintedStoreKeyRefusesAConfigLinkSwitchedSince(t *testing.T) {
	var out bytes.Buffer

	stubWorkspacesOnboard(t, "acme", &out)
	ks := stubSecondKeyStore(t, errors.New("AccessDenied"))
	realConfig := storeFixture(t)

	link := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.Symlink(realConfig, link); err != nil {
		t.Fatal(err)
	}

	if err := runCreate(t, &out, "--workspaces", "--config", link); err != nil {
		t.Fatalf("create: %v\n%s", err, out.String())
	}

	// THE LINK NOW NAMES ANOTHER RELEASE'S CONFIG, the same in every other way.
	other := filepath.Join(t.TempDir(), "billet.yaml")

	body, err := os.ReadFile(realConfig)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(other, body, 0o640); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}

	ks.err = nil
	ks.put = nil

	again, err := runPrintedStoreKey(t, out.String())
	if err == nil || !strings.Contains(err.Error(), "the command was made for") || len(ks.put) != 0 {
		t.Errorf("the printed command against a switched link: %v, published %v\n%s", err, ks.put, again)
	}

	after, err := os.ReadFile(realConfig)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(after, body) {
		t.Errorf("the config the command was made for was written:\n%s", after)
	}
}

// A KEY PATH IS PLACED ONLY WHERE THE KERNEL WOULD PLACE IT: through a link whose target is missing, or with
// a `..` in the part that does not exist yet, it is refused rather than cancelled lexically onto another
// directory; an absent parent is placed below the deepest one that exists.
func TestAKeyPathIsPlacedOnlyWhereTheKernelWould(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "vault")); err != nil {
		t.Fatal(err)
	}

	for _, refused := range []string{
		filepath.Join(dir, "vault") + "/../app.pem",
		filepath.Join(dir, "absent") + "/../app.pem",
	} {
		if got, err := resolvedNewFile(refused); err == nil {
			t.Errorf("resolvedNewFile(%s) = %s, want it refused", refused, got)
		}
	}

	got, err := resolvedNewFile(filepath.Join(dir, "absent", "keys", "app.pem"))
	if err != nil || got != filepath.Join(dir, "absent", "keys", "app.pem") {
		t.Errorf("an absent parent: %s, %v", got, err)
	}
}

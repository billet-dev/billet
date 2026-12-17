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

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// A COMMENTS APP IS RECORDED UNDER ITS TARGET (#519), its key beside the config under a name of its own,
// and what its grant reads said before the browser opens.
func TestACommentsAppIsRecordedUnderItsTarget(t *testing.T) {
	for _, tc := range []struct{ target, owner, keyFile string }{
		{config.DefaultTargetName, "acme", "comments-app-private-key.pem"},
		{"beta", "beta", "comments-app-private-key-beta.pem"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			path := workspacesFixture(t, "")

			var out bytes.Buffer

			flow := stubSecondOnboard(t, github.RoleComments, tc.owner, &out)

			if err := runCreate(t, &out, "--comments", "--config", path, "--target", tc.target); err != nil {
				t.Fatalf("create: %v\n%s", err, out.String())
			}
			if flow.calls != 1 {
				t.Errorf("the flow ran %d times", flow.calls)
			}

			// DISCLOSED BEFORE THE FLOW: the set, the patches its grant reads, and that the installation is
			// the opt-in.
			for _, said := range []string{"pull_requests", "each changed file's patch included",
				"THE INSTALLATION IS THE OPT-IN", "\"All repositories\" opts in every repository",
				"server.pull_request_comments.enabled"} {
				if !strings.Contains(flow.seen, said) {
					t.Errorf("%q was not said before the flow:\n%s", said, flow.seen)
				}
			}
			if strings.Contains(flow.seen, "contents") {
				t.Errorf("a comments App's disclosure names contents:\n%s", flow.seen)
			}

			cfg, err := config.Load(path)
			if err != nil {
				t.Fatalf("the edited config does not load: %v", err)
			}

			// BESIDE THE CONFIG AS THE FILESYSTEM RESOLVES IT, where the create reads it.
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}

			keyPath := filepath.Join(dir, tc.keyFile)
			if c, ok := cfg.CommentsAppOf(tc.target); !ok || *c != (config.CommentsAppConfig{AppID: 4242,
				ClientID: "Iv1.ws", InstallationID: 8484, PrivateKeyPath: keyPath}) {
				t.Errorf("target %s's comments App is %+v", tc.target, c)
			}
			if target, _ := cfg.GitHubTarget(tc.target); target.WorkspacesApp != nil {
				t.Errorf("a comments create wrote a workspaces App: %+v", target.WorkspacesApp)
			}
			if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("the key at %s: %v, %v", keyPath, info, err)
			}
		})
	}
}

// A TARGET'S WORKSPACES APP AND COMMENTS APP ARE TWO APPS, created one after the other.
func TestACommentsAppSitsBesideAWorkspacesApp(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	stubSecondOnboard(t, github.RoleWorkspaces, "acme", &out)
	if err := runCreate(t, &out, "--workspaces", "--config", path); err != nil {
		t.Fatalf("workspaces: %v\n%s", err, out.String())
	}

	// THE PROBE'S APP IS PAST THE WORKSPACES APP'S TOO, and the flow answers another id.
	flow := stubSecondOnboard(t, github.RoleComments, "acme", &out)
	prev := Onboard
	Onboard = func(ctx context.Context, opts github.OnboardOptions) (*github.Onboarding, error) {
		got, err := prev(ctx, opts)
		if got != nil {
			got.App.ID = 4343
		}

		return got, err
	}
	t.Cleanup(func() { Onboard = prev })

	if err := runCreate(t, &out, "--comments", "--config", path); err != nil {
		t.Fatalf("comments: %v\n%s", err, out.String())
	}
	if flow.calls != 1 {
		t.Errorf("the comments flow ran %d times", flow.calls)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("the edited config does not load: %v", err)
	}
	c, ok := cfg.CommentsAppOf(config.DefaultTargetName)
	target, _ := cfg.GitHubTarget(config.DefaultTargetName)
	if !ok || c.AppID != 4343 || target.WorkspacesApp == nil || target.WorkspacesApp.AppID != 4242 {
		t.Errorf("the target holds comments %+v and workspaces %+v", c, target.WorkspacesApp)
	}
}

// EVERYTHING A COMMENTS CREATE CAN REFUSE IS REFUSED BEFORE THE APP EXISTS.
func TestACommentsCreateRefusesBeforeTheAppExists(t *testing.T) {
	withBlock := func(block string) func(t *testing.T) string {
		return func(t *testing.T) string {
			t.Helper()

			path := workspacesFixture(t, "")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(string(body), "  installation_id: 2\n", "  installation_id: 2\n"+block, 1)
			if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
				t.Fatal(err)
			}

			return path
		}
	}

	for _, tc := range []struct {
		name string
		cfg  func(t *testing.T) string
		args []string
		want string
	}{
		{"no config", func(*testing.T) string { return "" }, nil, "--comments needs --config"},
		{"both second Apps", plainFixture, []string{"--workspaces"}, "pass one"},
		{"a scope flag", plainFixture, []string{"--repository", "acme/x"}, "--repository does not go with --comments"},
		{"pull requests read", plainFixture, []string{"--pull-requests-read"},
			"--pull-requests-read does not go with --comments"},
		{"one already there", withBlock("  comments_app:\n    app_id: 9\n    installation_id: 10\n" +
			"    private_key_path: /etc/billet/c.pem\n"), nil, "already has a comments App"},
		{"the workspaces App's key path", withBlock("  workspaces_app:\n    app_id: 9\n    installation_id: 10\n" +
			"    private_key_path: /etc/billet/ws.pem\n"), []string{"--key-path", "/etc/billet/ws.pem"},
			// THE RENDER REFUSES ONE SPELLING, the host's file check another (/etc is a link on macOS).
			"cannot take the comments App|are one file on this host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer

			flow := stubSecondOnboard(t, github.RoleComments, "acme", &out)

			args := []string{"--comments"}
			if path := tc.cfg(t); path != "" {
				args = append(args, "--config", path)
			}
			args = append(args, tc.args...)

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

// disclosureWriter takes everything but a write carrying refuse, which it fails.
type disclosureWriter struct {
	bytes.Buffer
	refuse string
}

func (w *disclosureWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.refuse) {
		return 0, errors.New("the terminal went away")
	}

	return w.Buffer.Write(p)
}

// A DISCLOSURE THAT COULD NOT BE WRITTEN OPENS NO BROWSER: the patch read and the opt-in are said whole
// before anything is spent, or nothing is.
func TestACommentsDisclosureNotSaidCreatesNoApp(t *testing.T) {
	path := workspacesFixture(t, "")

	out := &disclosureWriter{refuse: "THE INSTALLATION IS THE OPT-IN"}
	var sink bytes.Buffer
	flow := stubSecondOnboard(t, github.RoleComments, "acme", &sink)

	err := GitHubAppCreate(t.Context(), cli.Env{Stdout: out, Stderr: &sink, Getenv: func(string) string { return "" }},
		[]string{"--no-browser", "--comments", "--config", path})
	if err == nil || !strings.Contains(err.Error(), "could not say what the comments App will hold") {
		t.Fatalf("create = %v, want it refused for its disclosure", err)
	}
	if flow.calls != 0 {
		t.Errorf("the App was created (%d flows) without its disclosure", flow.calls)
	}
	// NEITHER THE KEY NOR ITS RESERVATION: a reservation left behind would refuse the next run.
	key := filepath.Join(filepath.Dir(path), "comments-app-private-key.pem")
	for _, p := range []string{key, StagingPath(key)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists without the disclosure: %v", p, err)
		}
	}
}

// THE PROBE'S APP IS PAST EVERY APP THE FILE NAMES, a second App's too: with the runner Apps at 1 and 3,
// one past the runner Apps alone is 4, which here is the other second App, and the create would refuse.
func TestTheProbeIsPastEverySecondApp(t *testing.T) {
	for _, tc := range []struct{ held, create string }{
		{"workspaces_app", "--comments"},
		{"comments_app", "--workspaces"},
	} {
		t.Run(tc.create, func(t *testing.T) {
			path := workspacesFixture(t, "")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(string(body), "  installation_id: 2\n", "  installation_id: 2\n  "+tc.held+
				":\n    app_id: 4\n    installation_id: 10\n    private_key_path: /etc/billet/held.pem\n", 1)
			if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
				t.Fatal(err)
			}

			role := github.RoleComments
			if tc.create == "--workspaces" {
				role = github.RoleWorkspaces
			}

			var out bytes.Buffer

			flow := stubSecondOnboard(t, role, "acme", &out)
			if err := runCreate(t, &out, tc.create, "--config", path); err != nil {
				t.Fatalf("create beside a held %s at 4: %v\n%s", tc.held, err, out.String())
			}
			if flow.calls != 1 {
				t.Errorf("the flow ran %d times", flow.calls)
			}
		})
	}
}

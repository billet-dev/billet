package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

const goodCommentsApp = "  comments_app:\n    app_id: 999\n    client_id: Iv1.cmt\n" +
	"    installation_id: 1000\n    private_key_path: /etc/billet/comments-app-private-key.pem\n"

// A COMMENTS APP LOADS ONTO ITS TARGET (#519), a copy a reader cannot reach back through.
func TestACommentsAppLoadsOntoItsTarget(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withWorkspacesApp(t, goodCommentsApp)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	c, ok := cfg.CommentsAppOf(DefaultTargetName)
	if !ok {
		t.Fatal("the default target carries no comments App")
	}

	if c.AppID != 999 || c.InstallationID != 1000 || c.ClientID != "Iv1.cmt" ||
		c.PrivateKeyPath != "/etc/billet/comments-app-private-key.pem" {
		t.Errorf("the comments App was not read as written: %+v", c)
	}

	c.AppID = 1
	if cfg.GitHub.CommentsApp.AppID != 999 {
		t.Error("the target view shares the config's comments block")
	}

	if c, ok := mustLoad(t, validConfig).CommentsAppOf(DefaultTargetName); ok {
		t.Errorf("a target that wrote no comments_app has one: %+v", c)
	}
	if _, ok := cfg.CommentsAppOf("nowhere"); ok {
		t.Error("a target that does not exist has a comments App")
	}
}

func mustLoad(t *testing.T, body string) *Config {
	t.Helper()

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	return cfg
}

// A COMMENTS APP BILLET CANNOT USE IS REFUSED, by name: no id, no installation, no key, an App in
// another role of the same target, or a key another App holds.
func TestACommentsAppBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, block, want string }{
		{"no app id", "  comments_app:\n    installation_id: 1000\n    private_key_path: /etc/billet/c.pem\n",
			"github.comments_app.app_id is required"},
		{"no installation", "  comments_app:\n    app_id: 999\n    private_key_path: /etc/billet/c.pem\n",
			"github.comments_app.installation_id is required"},
		{"no key path", "  comments_app:\n    app_id: 999\n    installation_id: 1000\n",
			"github.comments_app.private_key_path is required"},
		{"the runner App itself", "  comments_app:\n    app_id: 12345\n    installation_id: 1000\n" +
			"    private_key_path: /etc/billet/c.pem\n", "is the target's own App"},
		{"the workspaces App", goodWorkspacesApp + "  comments_app:\n    app_id: 777\n    installation_id: 1000\n" +
			"    private_key_path: /etc/billet/c.pem\n", "is the target's workspaces App"},
		{"the runner App's key file", "  comments_app:\n    app_id: 999\n    installation_id: 1000\n" +
			"    private_key_path: /etc/billet/./app.pem\n", "which github already names"},
		{"the workspaces App's key file", goodWorkspacesApp + "  comments_app:\n    app_id: 999\n" +
			"    installation_id: 1000\n    private_key_path: /etc/billet/app-private-key-workspaces.pem\n",
			"which github.workspaces_app already names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withWorkspacesApp(t, tc.block)))
			if err == nil {
				t.Fatal("Load accepted it")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not say %q: %v", tc.want, err)
			}
		})
	}

	if _, err := Load(writeConfig(t, withWorkspacesApp(t, goodWorkspacesApp+goodCommentsApp))); err != nil {
		t.Errorf("a workspaces App and a comments App of their own: %v", err)
	}
}

// NO TARGET'S RUNNER OR WORKSPACES APP IS ANOTHER TARGET'S COMMENTS APP.
func TestAnotherTargetsAppIsNoCommentsApp(t *testing.T) {
	t.Parallel()

	targets := "targets:\n  - name: beta\n    org: beta\n    app_id: 22\n    installation_id: 23\n" +
		"    private_key_path: /etc/billet/beta.pem\n    comments_app:\n      app_id: %d\n" +
		"      installation_id: 25\n      private_key_path: /etc/billet/beta-c.pem\n"
	retarget := func(body string) string {
		return strings.ReplaceAll(body, "    provider: firecracker\n    vcpu:", "    provider: firecracker\n    target: default\n    vcpu:")
	}

	_, err := Load(writeConfig(t, retarget(validConfig+fmt.Sprintf(targets, 12345))))
	if err == nil || !strings.Contains(err.Error(), "targets[beta].comments_app.app_id 12345 is github's runner App") {
		t.Errorf("the default target's runner App as beta's comments App: %v", err)
	}

	_, err = Load(writeConfig(t, retarget(withWorkspacesApp(t, goodWorkspacesApp)+fmt.Sprintf(targets, 777))))
	if err == nil || !strings.Contains(err.Error(), "targets[beta].comments_app.app_id 777 is github's workspaces App") {
		t.Errorf("the default target's workspaces App as beta's comments App: %v", err)
	}

	if _, err := Load(writeConfig(t, retarget(validConfig+fmt.Sprintf(targets, 26)))); err != nil {
		t.Errorf("an App of its own was refused: %v", err)
	}
}

// A TARGET SHARING ANOTHER'S RUNNER APP is refused that App as its comments App: the App it shares is
// its holder's runner App.
func TestASharingTargetsCommentsAppIsNotTheAppItShares(t *testing.T) {
	t.Parallel()

	with := func(block string) string { return gadgetsSharing + "    comments_app:\n" + block }

	cfg, err := Load(writeConfig(t, sharedAppConfig(t, with(
		"      app_id: 999\n      installation_id: 1000\n      private_key_path: /etc/billet/gadgets-c.pem\n"))))
	if err != nil {
		t.Fatalf("a sharing target's own comments App: %v", err)
	}
	if c, ok := cfg.CommentsAppOf("gadgets"); !ok || c.AppID != 999 {
		t.Errorf("the sharing target's comments App was lost in resolution: %+v", c)
	}

	if _, err := Load(writeConfig(t, sharedAppConfig(t, with("      app_id: 12345\n      installation_id: 1000\n"+
		"      private_key_path: /etc/billet/gadgets-c.pem\n")))); err == nil ||
		!strings.Contains(err.Error(), "runner App; comments need an App of their own") {
		t.Errorf("the shared runner App as the sharing target's comments App: %v", err)
	}
}

// THE KEY LIVES IN A FILE OR THE STORE'S PARAMETER, never both, as a workspaces App's does.
func TestACommentsAppIsRefusedWhereItsKeyHasNowhereToLive(t *testing.T) {
	t.Parallel()

	c := "  comments_app:\n    app_id: 999\n    installation_id: 1000\n"

	ssm := strings.Replace(keylessServerWith("  identity_dir: "+t.TempDir()+"\n  identity:\n    backend: aws-ssm\n"+
		"    aws_ssm:\n      region: us-west-2\n      prefix: /billet/prod\n"), "server:\n", c+"server:\n", 1)
	if _, err := loadServer(t, ssm); err != nil {
		t.Errorf("a comments App under the identity store, its key the store's, does not load: %v", err)
	}

	withPath := strings.Replace(ssm, c, c+"    private_key_path: /etc/billet/c.pem\n", 1)
	if _, err := loadServer(t, withPath); err == nil || !strings.Contains(err.Error(),
		"comments_app.private_key_path is written and server.identity.backend is aws-ssm, which are two spellings") {
		t.Errorf("a comments App's key path under the identity store was not refused by name: %v", err)
	}

	broker := strings.Replace(keylessServerWith("  state_dir: "+t.TempDir()+"\n  token_broker:\n"+
		"    url: https://broker.internal:8443\n    client_key_path: /etc/billet/broker-client.key\n"),
		"server:\n", c+"    private_key_path: /etc/billet/c.pem\nserver:\n", 1)
	if _, err := loadServer(t, broker); err == nil || !strings.Contains(err.Error(),
		"comments_app.private_key_path is written and server.token_broker is set: the broker holds this App's key") {
		t.Errorf("a comments App's key path beside a broker was not refused by name: %v", err)
	}

	if _, err := loadServer(t, strings.Replace(broker, "    private_key_path: /etc/billet/c.pem\n", "", 1)); err != nil {
		t.Errorf("a comments App beside a broker, its key the broker's, does not load: %v", err)
	}
}

// ONE FILE BY TWO SPELLINGS IS STILL ONE KEY: a runner key written relative and a comments key written
// absolute.
func TestACommentsKeyMayNotBeTheRunnerKeyByAnotherPath(t *testing.T) {
	t.Parallel()

	abs, err := filepath.Abs("app-relative.pem")
	if err != nil {
		t.Fatal(err)
	}

	body := strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
		"  private_key_path: app-relative.pem\n  comments_app:\n    app_id: 999\n    installation_id: 1000\n"+
			"    private_key_path: "+abs+"\n", 1)

	if _, err := Load(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), "another path to the same file") ||
		!strings.Contains(err.Error(), "comments_app") {
		t.Errorf("a comments key naming the runner key by another path: %v", err)
	}
}

// COMMENTS ARE THE DEPLOYMENT'S TO TURN ON, and only with an App to write them with.
func TestPullRequestCommentsNeedACommentsApp(t *testing.T) {
	t.Parallel()

	on := "  pull_request_comments:\n    enabled: true\n"

	_, err := loadServer(t, serverWith("  state_dir: "+t.TempDir()+"\n"+on))
	if err == nil || !strings.Contains(err.Error(), "no target names a comments_app") {
		t.Errorf("comments on with no comments App: %v", err)
	}

	cfg, err := loadServer(t, strings.Replace(serverWith("  state_dir: "+t.TempDir()+"\n"+on), "server:\n",
		"  comments_app:\n    app_id: 999\n    installation_id: 1000\n    private_key_path: /etc/billet/c.pem\nserver:\n", 1))
	if err != nil || !cfg.CommentsEnabled() {
		t.Errorf("comments on with a comments App: %v, enabled %v", err, cfg != nil && cfg.CommentsEnabled())
	}

	off, err := loadServer(t, serverWith("  state_dir: "+t.TempDir()+"\n  pull_request_comments:\n    enabled: false\n"))
	if err != nil || off.CommentsEnabled() {
		t.Errorf("comments off: %v, enabled %v", err, off != nil && off.CommentsEnabled())
	}
}

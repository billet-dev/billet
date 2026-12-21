package setup

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// TestInitIAMScopesToTheDeploymentTheConfigNames: a config naming its deployment
// (server.deployment_id, #2367) scopes the policy to that identity before billet has
// minted one, agrees with --deployment only when the two are the same, refuses beside a
// state directory holding another, and still yields to --account-wide.
func TestInitIAMScopesToTheDeploymentTheConfigNames(t *testing.T) {
	const named = "0123456789abcdef0123456789abcdef"
	const other = "fedcba9876543210fedcba9876543210"

	cfgFor := func(dir string) *config.Config {
		return &config.Config{Server: &config.ServerConfig{IdentityDir: dir, StateDir: dir, DeploymentID: named}}
	}

	empty := cfgFor(t.TempDir())

	for _, tc := range []struct {
		name, flag  string
		accountWide bool
		want, says  string
	}{
		{name: "the config's alone", want: named},
		{name: "the flag agreeing", flag: named, want: named},
		{name: "the flag naming another", flag: other, says: "name two deployments"},
		{name: "account-wide", accountWide: true, want: ""},
	} {
		got, err := resolveDeploymentOwner(empty, tc.flag, tc.accountWide)

		switch {
		case tc.says != "":
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("%s: answered %q, %v; want a refusal saying %q", tc.name, got, err, tc.says)
			}
		case err != nil || got != tc.want:
			t.Errorf("%s: answered %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}

	held := t.TempDir()
	if _, err := state.AdoptDeploymentID(held, other); err != nil {
		t.Fatalf("stage another deployment's identity: %v", err)
	}

	for _, flag := range []string{"", named} {
		got, err := resolveDeploymentOwner(cfgFor(held), flag, false)
		if err == nil || !strings.Contains(err.Error(), other) || !strings.Contains(err.Error(), named) {
			t.Fatalf("a config naming %s beside a directory holding %s, --deployment %q, answered %q, %v; "+
				"want a refusal naming both", named, other, flag, got, err)
		}
	}
}

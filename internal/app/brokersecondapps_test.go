package app

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/awsssm"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/tokenbroker"
)

// countingParameters is an identity store that counts what it is asked and has nothing.
type countingParameters struct{ asked atomic.Int32 }

func (c *countingParameters) Get(context.Context, string) (awsssm.Parameter, error) {
	c.asked.Add(1)

	return awsssm.Parameter{}, awsssm.ErrNotFound
}

// brokeredSecondApps is a control plane on a token broker whose target names a workspaces App and a
// comments App by their ids alone, its client key at keyPath.
func brokeredSecondApps(t *testing.T, keyPath string) *config.Config {
	t.Helper()

	body := "github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n" +
		"  workspaces_app:\n    app_id: 997\n    installation_id: 998\n" +
		"  comments_app:\n    app_id: 999\n    installation_id: 1000\n" +
		"server:\n  state_dir: " + t.TempDir() + "\n  token_broker:\n    url: https://broker.internal:8443\n" +
		"    client_key_path: " + keyPath + "\n" +
		"  max_vcpu: 4\n  max_memory: 8GiB\n  pull_request_comments:\n    enabled: true\n"

	cfg, err := config.Parse("billet.yaml", []byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	return cfg
}

// A DEPLOYMENT ON A BROKER TAKES ITS SECOND APPS' TOKENS FROM IT (ADR-025's amendment, #2149): its
// comments App comments with no key read anywhere, and its workspaces App is built once a target on
// the broker's client, which a client key that is not there refuses as the client's failure.
func TestADeploymentOnABrokerTakesItsSecondAppsFromIt(t *testing.T) {
	t.Parallel()

	keyPath := filepath.Join(t.TempDir(), "broker-client.key")
	if _, err := tokenbroker.CreateClientKey(keyPath); err != nil {
		t.Fatalf("CreateClientKey: %v", err)
	}

	cfg := brokeredSecondApps(t, keyPath)
	store := &countingParameters{}

	out := buildPullRequestComments(t.Context(), cfg, slog.New(slog.DiscardHandler),
		func(*config.IdentitySSMConfig) keyParameters { return store })
	if out == nil || len(out.ByTarget) != 1 || out.ByTarget[config.DefaultTargetName].Commenter == nil {
		t.Fatalf("a brokered comments App is not commenting: %+v", out)
	}

	if store.asked.Load() != 0 {
		t.Errorf("a brokered comments App's key was asked of a store %d times", store.asked.Load())
	}

	access := NewWorkspaceAccess(cfg)

	first, err := access.tokensFor(t.Context(), "acme/app")
	if err != nil {
		t.Fatalf("a brokered workspaces App: %v", err)
	}

	again, err := access.tokensFor(t.Context(), "acme/app")
	if err != nil || again != first {
		t.Errorf("a brokered workspaces App was built again (%v)", err)
	}

	missing := NewWorkspaceAccess(brokeredSecondApps(t, filepath.Join(t.TempDir(), "absent.key")))
	if _, err := missing.tokensFor(t.Context(), "acme/app"); err == nil ||
		!strings.Contains(err.Error(), "the token broker's client") {
		t.Errorf("a client key that is not there answered %v", err)
	}
}

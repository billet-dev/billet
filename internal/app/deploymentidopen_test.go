package app

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// TestAControlPlaneOpensOnlyAsTheDeploymentItsConfigNames: a control plane whose config
// names its deployment (server.deployment_id, #2367) opens as that deployment, and an
// identity directory holding another refuses its open, before the ledger is opened and
// before any role (a controller or a standby) is decided, with nothing relabelled.
func TestAControlPlaneOpensOnlyAsTheDeploymentItsConfigNames(t *testing.T) {
	t.Parallel()

	identity := ledgertest.Dir(t)

	held, err := state.AdoptDeploymentID(identity, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("stage the identity directory's deployment: %v", err)
	}

	other := strings.Repeat("e", len(held))
	if other == held {
		t.Fatalf("the seeded identity %s is the stand-in for another", held)
	}

	open := func(named string) (*ControlPlane, error) {
		cfg := &config.Config{Server: &config.ServerConfig{
			Listen: "127.0.0.1:0", IdentityDir: identity, DeploymentID: named, MaxVCPU: 8, MaxMemory: 16 * config.GiB,
		}}
		host := Host{
			ServerAccess: noIdentityAccess, AuthorityLock: noIdentityAccess,
			Ready: func() error { return nil }, Status: func(string) error { return nil }, Out: io.Discard,
		}

		return OpenControlPlane(t.Context(), cfg, host, nil, ControlPlaneOptions{})
	}

	if cp, err := open(other); !errors.Is(err, state.ErrDeploymentIDMismatch) {
		if cp != nil {
			_ = cp.Close()
		}

		t.Fatalf("a control plane naming %s beside %s opened with %v; want ErrDeploymentIDMismatch", other, held, err)
	}

	if again, _, err := state.PeekDeploymentID(identity); err != nil || again != held {
		t.Fatalf("the identity directory holds %q (%v) after the refusal; want %s untouched", again, err, held)
	}

	cp, err := open(held)
	if err != nil {
		t.Fatalf("a control plane naming its own %s: %v", held, err)
	}

	defer func() { _ = cp.Close() }()

	if cp.deployment != held {
		t.Fatalf("the control plane opened as %s; want %s", cp.deployment, held)
	}
}

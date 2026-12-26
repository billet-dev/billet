package app

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// devTestHost is a host whose exclusions hold nothing and whose notifications go nowhere.
func devTestHost() Host {
	none := func(context.Context, string) (func() error, error) { return func() error { return nil }, nil }

	return Host{ServerAccess: none, AuthorityLock: none, Ready: func() error { return nil },
		Status: func(string) error { return nil }, Out: io.Discard}
}

// A DEVELOPER'S LEDGER IS OPENED BY ITS OWN COMMAND ALONE (#1031): once `billet dev browsers`' plane
// made a Local application in it, any other control plane refuses to open it, as ErrDevLedger, and
// the dev plane opens it again.
func TestADevLedgerIsOpenedByTheDevPlaneAlone(t *testing.T) {
	dir := ledgertest.Dir(t)
	cfg := &config.Config{Server: &config.ServerConfig{Listen: "127.0.0.1:0", IdentityDir: dir, MaxVCPU: 8,
		MaxMemory: 16 * config.GiB}}

	// A LEDGER WITH NO LOCAL APPLICATION is every plane's.
	cp, err := OpenControlPlane(t.Context(), cfg, devTestHost(), nil, ControlPlaneOptions{})
	if err != nil {
		t.Fatalf("OpenControlPlane on a ledger with no local application: %v", err)
	}

	if err := cp.Close(); err != nil {
		t.Fatal(err)
	}

	dev, err := OpenControlPlane(t.Context(), cfg, devTestHost(), nil, ControlPlaneOptions{dev: true})
	if err != nil {
		t.Fatalf("the dev plane's open: %v", err)
	}

	quotas := application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1}
	if _, err := dev.allocator.CreateLocalApplication(t.Context(), "dev", "developer", quotas, quotas, devBy); err != nil {
		t.Fatalf("CreateLocalApplication: %v", err)
	}

	if !dev.dev {
		t.Error("the dev plane does not say it is one")
	}

	if err := dev.Close(); err != nil {
		t.Fatal(err)
	}

	if cp, err := OpenControlPlane(t.Context(), cfg, devTestHost(), nil, ControlPlaneOptions{}); !errors.Is(err, ErrDevLedger) {
		if err == nil {
			_ = cp.Close()
		}

		t.Fatalf("a control plane over a developer's ledger: %v, want ErrDevLedger", err)
	}

	again, err := OpenControlPlane(t.Context(), cfg, devTestHost(), nil, ControlPlaneOptions{dev: true})
	if err != nil {
		t.Fatalf("the dev plane over its own ledger again: %v", err)
	}

	if err := again.Close(); err != nil {
		t.Fatal(err)
	}
}

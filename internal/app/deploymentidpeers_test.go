package app

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

const (
	namedDeployment   = "0123456789abcdef0123456789abcdef"
	foreignDeployment = "fedcba9876543210fedcba9876543210"
)

// TestANodeFirstOnAFreshHostAdoptsTheConfiguredIdentity: a certless node beside a control
// plane whose configuration names its deployment (server.deployment_id, #2367) founds the
// control plane's identity directory with that identity when it starts first, never one
// of its own the control plane would then refuse; and beside another deployment's it
// refuses as the control plane does.
func TestANodeFirstOnAFreshHostAdoptsTheConfiguredIdentity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: dir, DeploymentID: namedDeployment}}

	id, err := NodeDeploymentID(cfg, nil)
	if err != nil || id != namedDeployment {
		t.Fatalf("a node first on a fresh host answered %q, %v; want %s", id, err, namedDeployment)
	}

	if held, found, err := state.PeekDeploymentID(dir); err != nil || !found || held != namedDeployment {
		t.Fatalf("the control plane's identity directory holds %q (found %v, %v); want %s", held, found, err, namedDeployment)
	}

	other := t.TempDir()
	if _, err := state.AdoptDeploymentID(other, foreignDeployment); err != nil {
		t.Fatalf("stage another deployment's identity: %v", err)
	}

	cfg = &config.Config{Server: &config.ServerConfig{IdentityDir: other, DeploymentID: namedDeployment}}

	if id, err := NodeDeploymentID(cfg, nil); !errors.Is(err, state.ErrDeploymentIDMismatch) {
		t.Fatalf("a node beside another deployment's identity answered %q, %v; want ErrDeploymentIDMismatch", id, err)
	}
}

// TestADestructiveOwnerIsNeverAnotherThanTheConfiguredOne: the owner decommission and the
// dry runs act as is read without minting and held to server.deployment_id (#2367): a
// directory holding another refuses, and one holding none answers no owner, never the
// configured identity nothing was made under; while a policy or a build asking for it
// before the first start gets the configured one.
func TestADestructiveOwnerIsNeverAnotherThanTheConfiguredOne(t *testing.T) {
	t.Parallel()

	empty := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir(), StateDir: "", DeploymentID: namedDeployment}}

	if owner, err := AuthorizeOwner(empty, nil); err != nil || owner != "" {
		t.Fatalf("an unestablished deployment's owner answered %q, %v; want none", owner, err)
	}

	if id, found, err := PeekConfiguredDeployment(empty, true); err != nil || found || id != namedDeployment {
		t.Fatalf("the configured identity asked for before the first start answered %q, %v, %v; want %s",
			id, found, err, namedDeployment)
	}

	dir := t.TempDir()
	if _, err := state.AdoptDeploymentID(dir, foreignDeployment); err != nil {
		t.Fatalf("stage another deployment's identity: %v", err)
	}

	held := &config.Config{Server: &config.ServerConfig{IdentityDir: dir, DeploymentID: namedDeployment}}

	if owner, err := AuthorizeOwner(held, nil); !errors.Is(err, state.ErrDeploymentIDMismatch) {
		t.Fatalf("an owner beside another deployment's identity answered %q, %v; want ErrDeploymentIDMismatch", owner, err)
	}

	if id, _, err := PeekConfiguredDeployment(held, true); !errors.Is(err, state.ErrDeploymentIDMismatch) {
		t.Fatalf("the configured identity beside another deployment's answered %q, %v; want ErrDeploymentIDMismatch", id, err)
	}
}

// TestEveryStateDirectoryIsHeldToTheConfiguredIdentity: with an identity configured, every
// state directory the configuration names is read before an answer, so a node's directory
// holding another deployment beside a control plane's holding the configured one refuses.
func TestEveryStateDirectoryIsHeldToTheConfiguredIdentity(t *testing.T) {
	t.Parallel()

	server, node := t.TempDir(), t.TempDir()

	if _, err := state.AdoptDeploymentID(server, namedDeployment); err != nil {
		t.Fatalf("stage the control plane's identity: %v", err)
	}

	if _, err := state.AdoptDeploymentID(node, foreignDeployment); err != nil {
		t.Fatalf("stage the node's identity: %v", err)
	}

	cfg := &config.Config{
		Server: &config.ServerConfig{IdentityDir: server, DeploymentID: namedDeployment},
		Node:   &config.NodeConfig{StateDir: node},
	}

	if id, _, err := PeekConfiguredDeployment(cfg, true); !errors.Is(err, state.ErrDeploymentIDMismatch) {
		t.Fatalf("a node's directory holding %s beside the configured %s answered %q, %v; want ErrDeploymentIDMismatch",
			foreignDeployment, namedDeployment, id, err)
	}
}

// TestTheExpectedIdentityIsTheConfiguredOneBeforeAnyFileSaysSo: what a control plane's
// answers are held to (a broker's, a bucket's, a file system's) is, on a fresh host, the
// configured identity, never "anything goes"; with none configured it is nothing; and
// beside another deployment's identity it refuses.
func TestTheExpectedIdentityIsTheConfiguredOneBeforeAnyFileSaysSo(t *testing.T) {
	t.Parallel()

	empty := t.TempDir()

	if id, found, err := ExpectedServerDeployment(empty, namedDeployment); err != nil || !found || id != namedDeployment {
		t.Fatalf("a fresh host configured %s expects %q, %v, %v", namedDeployment, id, found, err)
	}

	if id, found, err := ExpectedServerDeployment(empty, ""); err != nil || found || id != "" {
		t.Fatalf("a fresh host with none configured expects %q, %v, %v; want nothing", id, found, err)
	}

	held := t.TempDir()
	if _, err := state.AdoptDeploymentID(held, foreignDeployment); err != nil {
		t.Fatalf("stage another deployment's identity: %v", err)
	}

	if id, _, err := ExpectedServerDeployment(held, namedDeployment); !errors.Is(err, state.ErrDeploymentIDMismatch) {
		t.Fatalf("beside another deployment's identity the expectation is %q, %v; want ErrDeploymentIDMismatch", id, err)
	}
}

// TestAFreshHostIsHeldToTheLedgerOfTheDeploymentItsConfigNames: an operator command on a
// host whose identity directory holds nothing yet verifies the ledger against the
// configured identity (#2367), so a fresh host pointed at another deployment's ledger is
// refused as one holding the file would be; with none configured, as before, an absent
// identity is no mismatch.
func TestAFreshHostIsHeldToTheLedgerOfTheDeploymentItsConfigNames(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ClaimController(t.Context(), "host-a", foreignDeployment); err != nil {
		t.Fatalf("bind the ledger to %s: %v", foreignDeployment, err)
	}

	for _, tc := range []struct {
		configured string
		foreign    bool
	}{
		{configured: namedDeployment, foreign: true},
		{configured: foreignDeployment},
		{configured: ""},
	} {
		cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir(), DeploymentID: tc.configured}}

		err := VerifyLedgerIdentity(t.Context(), cfg, db)
		if got := errors.Is(err, state.ErrForeignLedger); got != tc.foreign {
			t.Errorf("a fresh host configured %q beside a ledger bound to %s answered %v; want foreign %v",
				tc.configured, foreignDeployment, err, tc.foreign)
		}

		if !tc.foreign && err != nil {
			t.Errorf("a fresh host configured %q answered %v; want nil", tc.configured, err)
		}
	}
}

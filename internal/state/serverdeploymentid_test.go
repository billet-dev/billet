package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
)

const (
	configuredID = "0123456789abcdef0123456789abcdef"
	otherID      = "fedcba9876543210fedcba9876543210"
)

// TestAConfiguredIdentityIsAdoptedWhereNoneIsHeld: a control plane whose configuration
// names its identity (server.deployment_id, #2367) founds its identity directory with it,
// and answers it again on every later read.
func TestAConfiguredIdentityIsAdoptedWhereNoneIsHeld(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "server")

	for range 2 {
		id, err := ServerDeploymentID(dir, configuredID)
		if err != nil || id != configuredID {
			t.Fatalf("ServerDeploymentID = %q, %v; want %s", id, err, configuredID)
		}
	}

	held, found, err := PeekDeploymentID(dir)
	if err != nil || !found || held != configuredID {
		t.Fatalf("the identity directory holds %q (found %v, %v); want %s", held, found, err, configuredID)
	}
}

// TestAConfiguredIdentityNeverRelabelsAnother: an identity directory holding another
// deployment's identity is refused, by its sentinel and naming both, and left as it was.
func TestAConfiguredIdentityNeverRelabelsAnother(t *testing.T) {
	dir := t.TempDir()

	if _, err := AdoptDeploymentID(dir, otherID); err != nil {
		t.Fatalf("stage another deployment's identity: %v", err)
	}

	_, err := ServerDeploymentID(dir, configuredID)
	if !errors.Is(err, ErrDeploymentIDMismatch) {
		t.Fatalf("ServerDeploymentID over another identity answered %v; want ErrDeploymentIDMismatch", err)
	}

	for _, want := range []string{otherID, configuredID, "server.deployment_id"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s: %v", want, err)
		}
	}

	held, err := os.ReadFile(DeploymentIDPath(dir))
	if err != nil || strings.TrimSpace(string(held)) != otherID {
		t.Fatalf("the identity directory holds %q (%v) after the refusal; want %s untouched", held, err, otherID)
	}
}

// TestWithNoConfiguredIdentityOneIsMinted: with none configured, a control plane's identity
// is minted at first use and read back after, as it always was.
func TestWithNoConfiguredIdentityOneIsMinted(t *testing.T) {
	dir := t.TempDir()

	minted, err := ServerDeploymentID(dir, "")
	if err != nil || deploymentid.Validate(minted) != nil {
		t.Fatalf("ServerDeploymentID minted %q, %v", minted, err)
	}

	again, err := ServerDeploymentID(dir, "")
	if err != nil || again != minted {
		t.Fatalf("the second read answered %q, %v; want the minted %s", again, err, minted)
	}
}

// TestTheConfiguredIdentityIsHeldToTheMintedShape: config cannot import deploymentid, so it
// carries its own copy of the rule; the two answer alike on every case.
func TestTheConfiguredIdentityIsHeldToTheMintedShape(t *testing.T) {
	for _, id := range []string{
		configuredID, otherID, deploymentid.Preflight,
		"", "0123456789abcdef0123456789abcde", "0123456789abcdef0123456789abcdef0",
		"0123456789ABCDEF0123456789abcdef", "0123456789abcdeg0123456789abcdef",
		"0123456789abcdef 123456789abcdef", "../23456789abcdef0123456789abcdef",
	} {
		minted, configured := deploymentid.Validate(id) == nil, config.ValidDeploymentID(id) == nil
		if minted != configured {
			t.Errorf("%q: deploymentid.Validate says %v and config.ValidDeploymentID says %v", id, minted, configured)
		}
	}
}

// TestAConfiguredIdentityNeverNamesAMalformedFileAnotherDeployment: an identity file that
// is empty or not an identity is refused as what it is, with the recovery advice, and
// never as another deployment's, whose remedy would be to configure it.
func TestAConfiguredIdentityNeverNamesAMalformedFileAnotherDeployment(t *testing.T) {
	for _, body := range []string{"", "\n", "not-an-identity\n", strings.ToUpper(otherID) + "\n"} {
		dir := t.TempDir()

		if err := os.WriteFile(DeploymentIDPath(dir), []byte(body), 0o600); err != nil {
			t.Fatalf("write the identity file: %v", err)
		}

		_, err := ServerDeploymentID(dir, configuredID)
		if err == nil || errors.Is(err, ErrDeploymentIDMismatch) || !strings.Contains(err.Error(), recoverIdentityAdvice) {
			t.Errorf("an identity file holding %q answered %v; want a malformed identity's refusal, never a mismatch", body, err)
		}
	}
}

// TestALinkToNothingIsRefusedNotRetriedForever: an identity file that is a link to nothing is
// no absence (#2393): the one reader refuses it before any creation is attempted, so adopting
// and minting each refuse at once rather than racing themselves.
func TestALinkToNothingIsRefusedNotRetriedForever(t *testing.T) {
	for name, found := range map[string]func(string) error{
		"adopt": func(dir string) error { _, err := ServerDeploymentID(dir, configuredID); return err },
		"mint":  func(dir string) error { _, err := ServerDeploymentID(dir, ""); return err },
	} {
		dir := t.TempDir()

		if err := os.Symlink(filepath.Join(dir, "nowhere"), DeploymentIDPath(dir)); err != nil {
			t.Fatalf("plant a link to nothing: %v", err)
		}

		err := found(dir)
		if err == nil || !strings.Contains(err.Error(), "could not be read as one") {
			t.Errorf("%s beside a link to nothing answered %v; want its refusal", name, err)
		}

		if _, lerr := os.Lstat(DeploymentIDPath(dir)); lerr != nil {
			t.Errorf("%s beside a link to nothing removed or replaced it: %v", name, lerr)
		}
	}
}

// TestPeekingHoldsTheIdentityToTheConfiguredOne: the read that never mints answers the
// identity held, nothing where none is, and refuses another than the configured one.
func TestPeekingHoldsTheIdentityToTheConfiguredOne(t *testing.T) {
	empty := t.TempDir()

	if id, found, err := PeekServerDeploymentID(empty, configuredID); err != nil || found || id != "" {
		t.Fatalf("an empty directory peeked %q, %v, %v; want nothing found", id, found, err)
	}

	if _, err := os.Stat(DeploymentIDPath(empty)); !os.IsNotExist(err) {
		t.Fatalf("a peek made an identity: %v", err)
	}

	held := t.TempDir()
	if _, err := AdoptDeploymentID(held, otherID); err != nil {
		t.Fatalf("stage an identity: %v", err)
	}

	if id, found, err := PeekServerDeploymentID(held, ""); err != nil || !found || id != otherID {
		t.Fatalf("with none configured the peek answered %q, %v, %v; want %s", id, found, err, otherID)
	}

	if _, _, err := PeekServerDeploymentID(held, configuredID); !errors.Is(err, ErrDeploymentIDMismatch) {
		t.Fatalf("a peek beside another than the configured identity answered %v; want ErrDeploymentIDMismatch", err)
	}
}

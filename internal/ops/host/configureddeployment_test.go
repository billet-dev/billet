package host

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

const (
	configuredDeployment = "0123456789abcdef0123456789abcdef"
	heldDeployment       = "fedcba9876543210fedcba9876543210"
)

// heldIdentityDir is an identity directory holding heldDeployment.
func heldIdentityDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	if _, err := state.AdoptDeploymentID(dir, heldDeployment); err != nil {
		t.Fatalf("stage the identity directory: %v", err)
	}

	return dir
}

// TestARetirementRefusesAnIdentityTheConfigDoesNotName: a controller's retirement reads
// its identity held to server.deployment_id (#2367), and another deployment's is a refusal,
// never an unknown, naming both; the one configured is read as before.
func TestARetirementRefusesAnIdentityTheConfigDoesNotName(t *testing.T) {
	dir := heldIdentityDir(t)

	_, r := retireIdentity(dir, configuredDeployment)
	if r == nil || r.Outcome != retireOutcomeRefused || !strings.Contains(r.Why, heldDeployment) ||
		!strings.Contains(r.Why, configuredDeployment) {
		t.Fatalf("a retirement beside another deployment's identity answered %+v; want a refusal naming both", r)
	}

	if id, r := retireIdentity(dir, heldDeployment); r != nil || id != heldDeployment {
		t.Fatalf("a retirement of the configured deployment answered %q, %+v; want %s", id, r, heldDeployment)
	}
}

// TestARetirementObservationHoldsBesideAnotherDeployment: the identity a retirement's
// routes are decided from is held to server.deployment_id (#2367), so another deployment's
// reads as unreadable, which holds, and never as this host's minted one.
func TestARetirementObservationHoldsBesideAnotherDeployment(t *testing.T) {
	dir := heldIdentityDir(t)

	if id, fact, why := observeRetireIdentity(dir, configuredDeployment); id != "" || fact != "unreadable" ||
		!strings.Contains(why, configuredDeployment) {
		t.Fatalf("an observation beside another deployment's identity answered %q, %q, %q; want unreadable", id, fact, why)
	}

	if id, fact, _ := observeRetireIdentity(dir, heldDeployment); id != heldDeployment || fact != "minted" {
		t.Fatalf("an observation of the configured deployment answered %q, %q; want %s minted", id, fact, heldDeployment)
	}
}

// TestARegistrationIsJudgedOnlyAsTheConfiguredDeployment: the deployment a node's
// registration record is judged against is the control plane's beside it, held to
// server.deployment_id (#2367), so another deployment's identity names none.
func TestARegistrationIsJudgedOnlyAsTheConfiguredDeployment(t *testing.T) {
	dir := heldIdentityDir(t)

	cfg := &config.Config{
		Node:   &config.NodeConfig{Name: "node-a", StateDir: t.TempDir()},
		Server: &config.ServerConfig{IdentityDir: dir, DeploymentID: configuredDeployment},
	}

	id := expectedRegistrationIdentity(cfg)
	if id.deployment != "" || !strings.Contains(id.why, configuredDeployment) {
		t.Fatalf("a registration beside another deployment's identity is judged as %+v; want none, saying why", id)
	}

	cfg.Server.DeploymentID = heldDeployment
	if id := expectedRegistrationIdentity(cfg); id.deployment != heldDeployment {
		t.Fatalf("a registration of the configured deployment is judged as %+v; want %s", id, heldDeployment)
	}
}

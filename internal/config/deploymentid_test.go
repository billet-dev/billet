package config

import (
	"strings"
	"testing"
)

// TestAConfiguredDeploymentIdentityIsTheMintedShape: server.deployment_id (#2367) is taken
// as the 32 lower-case hex billet mints, and refused otherwise, by its key's name; absent,
// it is empty and the identity is minted at the first start.
func TestAConfiguredDeploymentIdentityIsTheMintedShape(t *testing.T) {
	base := serverWith("  state_dir: " + t.TempDir() + "\n")

	cfg, err := loadServer(t, base)
	if err != nil {
		t.Fatalf("a server with no deployment_id: %v", err)
	}

	if cfg.Server.DeploymentID != "" {
		t.Fatalf("an absent deployment_id reads %q", cfg.Server.DeploymentID)
	}

	const id = "0123456789abcdef0123456789abcdef"

	cfg, err = loadServer(t, base+"  deployment_id: "+id+"\n")
	if err != nil || cfg.Server.DeploymentID != id {
		t.Fatalf("deployment_id %s reads %q, %v", id, cfg.Server.DeploymentID, err)
	}

	for _, bad := range []string{
		"0123456789ABCDEF0123456789abcdef", "0123456789abcdef", "0123456789abcdef0123456789abcdeg",
		`"../3456789abcdef0123456789abcdef"`,
	} {
		_, err := loadServer(t, base+"  deployment_id: "+bad+"\n")
		if err == nil || !strings.Contains(err.Error(), "server.deployment_id") {
			t.Errorf("deployment_id %s answered %v; want a refusal naming server.deployment_id", bad, err)
		}
	}
}

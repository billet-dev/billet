package alloc

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// WHICH NODES ENFORCE A SESSION'S LIST OF ALLOWED HOSTS (#1031): a host that runs its guests
// itself on its own network rules, a lambda-microvm node through the deployment's gateway, and a
// dev-docker node through its own; nothing that runs elsewhere does.
func TestOnlyANodeThatHoldsItsSessionsToTheirListEnforcesIt(t *testing.T) {
	t.Parallel()

	for p, want := range map[config.ProviderKind]bool{
		config.ProviderFirecracker:   true,
		config.ProviderDocker:        true,
		config.ProviderTart:          true,
		config.ProviderSimulated:     true,
		config.ProviderLambdaMicroVM: true,
		config.ProviderDevDocker:     true,
		config.ProviderEC2:           false,
		config.ProviderCodeBuild:     false,
	} {
		if got := enforcesHosts(p); got != want {
			t.Errorf("enforcesHosts(%s) = %v, want %v", p, got, want)
		}
	}
}

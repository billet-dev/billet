package nodeplane

import (
	"slices"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// AN ACCEPTED REGISTRATION IS TOLD, A REFUSED ONE IS NOT (#2279): the plane tells WithRegistered's
// hook of each node whose registration it accepted, which wakes the workspace controller, and
// nothing of one it refused.
func TestAnAcceptedRegistrationIsTold(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		told []string
	)

	var p *Plane

	p = testPlane(t, WithRegistered(func(node string) {
		// TOLD ONCE SETTLED: a pass it wakes finds the node's target.
		if _, ok := p.WorkspaceTargetOf(node); !ok {
			t.Errorf("%s was told before its registration settled: no target", node)
		}

		mu.Lock()
		defer mu.Unlock()

		told = append(told, node)
	}))

	register(t, p, "n1", config.ProviderDocker)

	if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		Version: nodeapi.Version, Node: "n2", Provider: config.ProviderDocker, Deployment: "another-deployment",
	}); err == nil {
		t.Fatal("a registration of another deployment was accepted")
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(told, []string{"n1"}) {
		t.Errorf("the hook was told %v, want the accepted registration alone", told)
	}
}

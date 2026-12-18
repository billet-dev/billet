package nodeplane

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// errLedgerDown is refusingRegistrar's outage.
var errLedgerDown = errors.New("the ledger is down")

// refusingRegistrar records registrations until refuse is set, then answers each an outage.
type refusingRegistrar struct {
	recordingRegistrar

	refuse atomic.Bool
}

func (r *refusingRegistrar) RegisterNode(ctx context.Context, reg alloc.NodeRegistration) (int64, error) {
	if r.refuse.Load() {
		return 0, errLedgerDown
	}

	return r.recordingRegistrar.RegisterNode(ctx, reg)
}

// A REGISTERED NODE IS TOLD ONCE ITS REGISTRATIONS HAVE SETTLED (#2279), with its target there: an
// accepted registration, and a refused one of a node already registered, whose pass the refused one
// hid it from; never a node that is not registered, whether refused before or after it began.
func TestARegisteredNodeIsToldOnceItsRegistrationsSettle(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		told []string
	)

	reg := &refusingRegistrar{}

	var p *Plane

	p = testPlane(t, WithRegistrar(reg), WithRegistered(func(node string) {
		// TOLD ONCE SETTLED: a pass it wakes finds the node's target.
		if _, ok := p.WorkspaceTargetOf(node); !ok {
			t.Errorf("%s was told with no target", node)
		}

		mu.Lock()
		defer mu.Unlock()

		told = append(told, node)
	}))

	count := func(node string) int {
		mu.Lock()
		defer mu.Unlock()

		n := 0

		for _, name := range told {
			if name == node {
				n++
			}
		}

		return n
	}

	register(t, p, "n1", config.ProviderDocker)

	if n := count("n1"); n != 1 {
		t.Fatalf("an accepted registration was told %d times, want 1", n)
	}

	// REFUSED BEFORE IT BEGAN, a node not registered: nothing.
	if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		Version: nodeapi.Version, Node: "n2", Provider: config.ProviderDocker, Deployment: "another-deployment",
	}); err == nil {
		t.Fatal("a registration of another deployment was accepted")
	}

	// REFUSED AFTER IT BEGAN: a node not registered is told nothing, and n1, registered, is told
	// again, since its refused registration hid it from any pass meanwhile.
	reg.refuse.Store(true)

	for _, node := range []string{"n3", "n1"} {
		if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: node, Provider: config.ProviderDocker, Deployment: deployment,
			VCPU: 8, Memory: 32 * config.GiB,
		}); !errors.Is(err, errLedgerDown) {
			t.Fatalf("%s's registration was not refused by its ledger: %v", node, err)
		}
	}

	if n := count("n2") + count("n3"); n != 0 {
		t.Errorf("a node not registered was told %d times", n)
	}

	if n := count("n1"); n != 2 {
		t.Errorf("a registered node whose registration was refused was told %d times in all, want 2", n)
	}
}

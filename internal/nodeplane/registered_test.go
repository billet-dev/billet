package nodeplane

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// errLedgerDown is refusingRegistrar's outage.
var errLedgerDown = errors.New("the ledger is down")

// refusingRegistrar records registrations until refuse is set, then answers each an outage, once
// release is closed where it is set.
type refusingRegistrar struct {
	recordingRegistrar

	refuse  atomic.Bool
	release chan struct{}
}

func (r *refusingRegistrar) RegisterNode(ctx context.Context, reg alloc.NodeRegistration) (int64, error) {
	if r.refuse.Load() {
		if r.release != nil {
			select {
			case <-r.release:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}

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
		// TOLD ONCE SETTLED, WITH NOTHING HELD: a pass it wakes finds the node's target.
		if _, ok := p.WorkspaceTargetOf(node); !ok {
			t.Errorf("%s was told with no target", node)
		}

		if registrationGuardHeldForTest(p, node) {
			t.Errorf("%s was told with its registration guard held", node)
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

// A REGISTRATION SETTLING WHILE ANOTHER OF ITS NODE IS UNDER WAY TELLS NOTHING (#2279): the node's
// target is hidden until the last settles, so only the last tells, once, here a refused one.
func TestOnlyTheLastOfOverlappingRegistrationsTells(t *testing.T) {
	t.Parallel()

	reg := &refusingRegistrar{release: make(chan struct{})}
	committed := make(chan struct{})
	proceed := make(chan struct{})

	var (
		once sync.Once
		told atomic.Int32
	)

	p := testPlane(t, WithRegistrar(reg), WithRegistered(func(string) { told.Add(1) }), func(p *Plane) {
		p.afterRegisterNodeForTest = func(ctx context.Context, _ string, _ int64) {
			once.Do(func() {
				close(committed)
				select {
				case <-proceed:
				case <-ctx.Done():
				}
			})
		}
	})

	request := func(incarnation string) nodeapi.RegisterRequest {
		return nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker, Deployment: deployment,
			Incarnation: incarnation, VCPU: 8, Memory: 32 * config.GiB,
		}
	}

	first, second := make(chan error, 1), make(chan error, 1)

	go func() {
		_, err := p.Register(t.Context(), request("a"))
		first <- err
	}()

	// THE FIRST IS RECORDED AND HELD; the second queues behind it, and will be refused.
	select {
	case <-committed:
	case err := <-first:
		t.Fatalf("the first registration returned before its ledger write was held: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first registration never reached its ledger write")
	}

	go func() {
		_, err := p.Register(t.Context(), request("b"))
		second <- err
	}()

	waitFor(t, "the second registration to queue behind the first", func() bool {
		return registrationCountForTest(p, "n1") == 2
	})

	reg.refuse.Store(true)
	close(proceed)

	if err := receive(t, "the first registration", first); err != nil {
		t.Fatalf("the first registration: %v", err)
	}

	// THE FIRST SETTLED, the second still under way at its ledger: nothing is told.
	if n := told.Load(); n != 0 {
		t.Fatalf("a registration settling while another was under way was told (%d)", n)
	}

	close(reg.release)

	if err := receive(t, "the second registration", second); !errors.Is(err, errLedgerDown) {
		t.Fatalf("the second registration was not refused by its ledger: %v", err)
	}

	if n := told.Load(); n != 1 {
		t.Errorf("overlapping registrations were told %d times, want 1, by the last to settle", n)
	}
}

// receive is what ch answers within ten seconds, failing with what.
func receive(t *testing.T, what string, ch <-chan error) error {
	t.Helper()

	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return within 10 s", what)

		return nil
	}
}

package app

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/billet-dev/billet/internal/browsergateway"
)

// THE DEV GATE KEEPS AN ADDRESS ONE SESSION'S AT A TIME (#1031): a container's address is admitted as
// its session's; another container at that address is refused, never overwritten; the container
// admitted again as itself, with its list changed, is admitted; a container is never admitted as
// another session or address; and its forget, by its id alone, frees the address and the session.
func TestTheDevGateKeepsAnAddressOneSessionsAtATime(t *testing.T) {
	t.Parallel()

	g := &devGate{reg: browsergateway.NewRegistry(), sources: browsergateway.NewSources(),
		admitted: map[string]devAdmission{}}
	a, b := netip.MustParseAddr("172.18.0.2"), netip.MustParseAddr("172.18.0.3")

	if err := g.Admit("one", a, "session-1", []string{"example.com"}); err != nil {
		t.Fatalf("admit a free address: %v", err)
	}

	if err := g.Admit("two", a, "session-2", nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
		t.Errorf("admit another container at a held address: %v, want ErrSourceHeld", err)
	}

	if err := g.Admit("one", a, "session-1", []string{"example.org"}); err != nil {
		t.Errorf("admit a container again as itself: %v", err)
	}

	for _, again := range []struct {
		addr    netip.Addr
		session string
	}{{b, "session-1"}, {a, "session-3"}} {
		if err := g.Admit("one", again.addr, again.session, nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
			t.Errorf("admit a container as %s at %s: %v, want ErrSourceHeld", again.session, again.addr, err)
		}
	}

	g.Forget("never-admitted")

	if registered := g.reg.Registered(devGateRegistrant); len(registered) != 1 {
		t.Errorf("forgetting a container never admitted left %d sessions, want 1", len(registered))
	}

	g.Forget("one")

	if registered := g.reg.Registered(devGateRegistrant); len(registered) != 0 {
		t.Errorf("a forgotten container's session is still registered: %d", len(registered))
	}

	if err := g.Admit("two", a, "session-2", nil); err != nil {
		t.Errorf("admit another container at a freed address: %v", err)
	}
}

package app

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/browsergateway"
)

// THE DEV GATE KEEPS AN ADDRESS ONE SESSION'S AT A TIME (#1031): a container's address is admitted as
// its session's; another container at that address, or under its name, is refused, never
// overwritten; the container admitted again as itself, with its list changed, is admitted; a
// container is never admitted as another session, address or name; a forget by a prefix naming
// more than one container forgets nothing; and its forget, by its whole id or the short id `docker
// ps` prints, frees the address, the name and the session.
func TestTheDevGateKeepsAnAddressOneSessionsAtATime(t *testing.T) {
	t.Parallel()

	g := &devGate{reg: browsergateway.NewRegistry(), sources: browsergateway.NewSources(),
		admitted: map[string]devAdmission{}}
	a, b := netip.MustParseAddr("172.18.0.2"), netip.MustParseAddr("172.18.0.3")

	one, two, three := "aaaa1111"+strings.Repeat("0", 56), "bbbb2222"+strings.Repeat("0", 56),
		"aaaa3333"+strings.Repeat("0", 56)

	if err := g.Admit("billet-1", one, a, "session-1", []string{"example.com"}); err != nil {
		t.Fatalf("admit a free address: %v", err)
	}

	if got, ok := g.Admitted("billet-1"); !ok || got != one {
		t.Errorf("admitted under billet-1: %q, %v; want %s", got, ok, one)
	}

	if err := g.Admit("billet-2", two, a, "session-2", nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
		t.Errorf("admit another container at a held address: %v, want ErrSourceHeld", err)
	}

	if err := g.Admit("billet-1", two, b, "session-1", nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
		t.Errorf("admit another container under a held name: %v, want ErrSourceHeld", err)
	}

	if err := g.Admit("billet-1", one, a, "session-1", []string{"example.org"}); err != nil {
		t.Errorf("admit a container again as itself: %v", err)
	}

	for _, again := range []struct {
		name    string
		addr    netip.Addr
		session string
	}{{"billet-1", b, "session-1"}, {"billet-1", a, "session-3"}, {"billet-9", a, "session-1"}} {
		if err := g.Admit(again.name, one, again.addr, again.session, nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
			t.Errorf("admit a container as %s at %s named %s: %v, want ErrSourceHeld", again.session, again.addr,
				again.name, err)
		}
	}

	if err := g.Admit("billet-3", three, b, "session-3", nil); err != nil {
		t.Fatalf("admit a third: %v", err)
	}

	for _, never := range []string{"", "never-admitted", "aaaa"} {
		g.Forget(never)

		if registered := g.reg.Registered(devGateRegistrant); len(registered) != 2 {
			t.Errorf("forgetting %q left %d sessions, want 2", never, len(registered))
		}
	}

	g.Forget(one[:12])

	if registered := g.reg.Registered(devGateRegistrant); len(registered) != 1 {
		t.Errorf("a container forgotten by its short id leaves %d sessions, want 1", len(registered))
	}

	if _, ok := g.Admitted("billet-1"); ok {
		t.Error("a forgotten container's name is still admitted")
	}

	if err := g.Admit("billet-2", two, a, "session-2", nil); err != nil {
		t.Errorf("admit another container at a freed address: %v", err)
	}

	g.Forget(three)

	if _, ok := g.Admitted("billet-3"); ok {
		t.Error("a container forgotten by its whole id is still admitted")
	}
}

// THE DEV GATE ASKS WHAT THE HOST HOLDS AT EVERY ASK: an address on one of its interfaces is held,
// and one on none is not.
func TestTheDevGatewayRefusesWhatTheHostHolds(t *testing.T) {
	t.Parallel()

	if !hostHolds(netip.MustParseAddr("127.0.0.1")) {
		t.Error("the host's loopback is not held")
	}

	if hostHolds(netip.MustParseAddr("192.0.2.77")) {
		t.Error("a documentation address no host holds is held")
	}
}

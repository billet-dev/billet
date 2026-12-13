package app

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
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

	if got, at, ok := g.Admitted("billet-1"); !ok || got != one || at != a {
		t.Errorf("admitted under billet-1: %q at %s, %v; want %s at %s", got, at, ok, one, a)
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

	if _, _, ok := g.Admitted("billet-1"); ok {
		t.Error("a forgotten container's name is still admitted")
	}

	if err := g.Admit("billet-2", two, a, "session-2", nil); err != nil {
		t.Errorf("admit another container at a freed address: %v", err)
	}

	g.Forget(three)

	if _, _, ok := g.Admitted("billet-3"); ok {
		t.Error("a container forgotten by its whole id is still admitted")
	}
}

// THE DEV GATE REFUSES WHAT IS ON THE HOST'S OWN NETWORKS, asked at every ask: an address one of its
// interfaces holds, or one inside such an address's prefix, is near, and one on none is not.
func TestTheDevGatewayRefusesWhatTheHostHolds(t *testing.T) {
	t.Parallel()

	if !hostNear(netip.MustParseAddr("127.0.0.1")) {
		t.Error("the host's loopback is not near")
	}

	// ANOTHER ADDRESS ON A NETWORK THE HOST IS ON: loopback's /8, as a LAN's other machines are.
	if !hostNear(netip.MustParseAddr("127.0.0.2")) {
		t.Error("another address on the host's loopback network is not near")
	}

	if hostNear(netip.MustParseAddr("192.0.2.77")) {
		t.Error("a documentation address on no network of the host's is near")
	}
}

// THE DEV GATE'S FAILED ADMISSION BINDS NOTHING, AND A SESSION'S TWO CONTAINERS ARE TWO (#1031): a list
// the registry refuses leaves the address free for another; refused for a container admitted before,
// it leaves that one's address held; Holder names who holds an address; and forgetting one of a
// session's two containers leaves the other registered.
func TestTheDevGatesFailedAdmissionBindsNothing(t *testing.T) {
	t.Parallel()

	g := &devGate{reg: browsergateway.NewRegistry(), sources: browsergateway.NewSources(),
		admitted: map[string]devAdmission{}}
	a, b := netip.MustParseAddr("172.18.0.2"), netip.MustParseAddr("172.18.0.3")
	one, two := "aaaa1111"+strings.Repeat("0", 56), "bbbb2222"+strings.Repeat("0", 56)

	if err := g.Admit("billet-1", one, a, "session-1", []string{"*.example.com"}); err == nil {
		t.Fatal("a list the registry refuses was admitted")
	}

	if _, ok := g.Holder(a); ok {
		t.Error("a refused admission holds its address")
	}

	if err := g.Admit("billet-2", two, a, "session-2", nil); err != nil {
		t.Errorf("admit at an address a refused admission left: %v", err)
	}

	if err := g.Admit("billet-2", two, a, "session-2", []string{"*.example.com"}); err == nil {
		t.Error("a refused list was admitted again")
	}

	if holder, ok := g.Holder(a); !ok || holder != two {
		t.Errorf("an admitted container's address after its refused list is held by %q, %v; want %s", holder, ok, two)
	}

	if err := g.Admit("billet-1", one, b, "session-2", nil); err != nil {
		t.Fatalf("admit a session's second container: %v", err)
	}

	g.Forget(one)

	if registered := g.reg.Registered(devGateRegistrant); len(registered) != 1 {
		t.Errorf("forgetting one of a session's two containers leaves %d registered, want 1", len(registered))
	}
}

// A DEV PLANE PLACES A LISTED SESSION ON ITS NODE ONLY WHERE ITS GATEWAY IS SERVED: unless it says so,
// its allocator is told the kind enforces none, and a plane that is not dev's is told nothing.
func TestADevPlanePlacesAListOnlyBehindItsGateway(t *testing.T) {
	t.Parallel()

	if got := devPlacement(ControlPlaneOptions{dev: true}); !slices.Equal(got, []config.ProviderKind{config.ProviderDevDocker}) {
		t.Errorf("a dev plane that does not say its gateway is served is told %v enforce none, want dev-docker", got)
	}

	if got := devPlacement(ControlPlaneOptions{dev: true, devGated: true}); len(got) != 0 {
		t.Errorf("a dev plane whose gateway is served is told %v enforce none, want none", got)
	}

	if got := devPlacement(ControlPlaneOptions{}); len(got) != 0 {
		t.Errorf("a deployment's plane is told %v enforce none, want none", got)
	}

	if got := unenforcedOptions([]config.ProviderKind{config.ProviderDevDocker}); len(got) != 1 {
		t.Errorf("one kind made %d allocator options, want 1", len(got))
	}
}

// devStore is a daemon as a dev golden is judged against it.
type devStore struct {
	id       string
	idErr    error
	fetchErr error
}

func (s devStore) FetchGolden(context.Context, string, provider.SnapshotEvidence) error {
	return s.fetchErr
}
func (s devStore) StoreID(context.Context) (string, error) { return s.id, s.idErr }

// devFingerprints is the ledger's fingerprints of a golden, by node.
type devFingerprints map[string]string

func (f devFingerprints) NodeFingerprints(context.Context, string) (map[string]string, error) {
	return f, nil
}

// A PUBLISHED DEV GOLDEN IS JUDGED AGAINST THE DAEMON IT WOULD RUN ON (#1031): another daemon's, or one
// whose image is gone, is superseded on the daemon's word and built anew; one shared and
// fingerprinted by the node is usable; one not yet shared or fingerprinted is waited for; and a
// daemon that cannot say is an error, never superseded.
func TestAPublishedDevGoldenIsJudgedAgainstItsDaemon(t *testing.T) {
	t.Parallel()

	g := workspace.Golden{ID: "g", StoreID: "dev-docker:one", Shared: true,
		Evidence: workspace.GoldenEvidence{Disk: "sha256:aa", Fingerprint: "dev-docker/amd64"}}
	taken := devFingerprints{devNodeName: "dev-docker/amd64"}
	unshared := g
	unshared.Shared = false

	for _, c := range []struct {
		name   string
		store  devStore
		golden workspace.Golden
		prints devFingerprints
		want   devGoldenVerdict
		err    bool
	}{
		{"usable", devStore{id: "dev-docker:one"}, g, taken, devGoldenUsable, false},
		{"another daemon's", devStore{id: "dev-docker:two"}, g, taken, devGoldenSuperseded, false},
		{"its image gone", devStore{id: "dev-docker:one", fetchErr: provider.ErrGoldenAbsent}, g, taken, devGoldenSuperseded, false},
		{"not yet shared", devStore{id: "dev-docker:one"}, unshared, taken, devGoldenWaiting, false},
		{"not yet fingerprinted", devStore{id: "dev-docker:one"}, g, devFingerprints{}, devGoldenWaiting, false},
		{"its image unreadable", devStore{id: "dev-docker:one", fetchErr: errors.New("daemon down")}, g, taken, devGoldenWaiting, true},
		{"its daemon's id unreadable", devStore{idErr: errors.New("daemon down")}, g, taken, devGoldenWaiting, true},
	} {
		got, err := judgeDevGolden(t.Context(), c.prints, c.store, c.golden)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("%s: judged %d, %v; want %d with error %v", c.name, got, err, c.want, c.err)
		}
	}
}

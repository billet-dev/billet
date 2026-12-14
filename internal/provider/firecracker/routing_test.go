package firecracker

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// fakeRouteRules is a host's policy rules as the commands a harness recorded leave them: billet's two
// added by `ip rule add` and taken away by `ip rule del`, from start; and blocked, another rule ahead.
type fakeRouteRules struct {
	h       *harness
	start   egress.RouteRules
	blocked string
}

func (f *fakeRouteRules) read() (egress.RouteRules, error) {
	r := f.start
	r.Blocked = f.blocked

	for _, c := range f.h.commands() {
		if c.bin != ipBinary || len(c.args) < 4 || c.args[0] != "rule" {
			continue
		}

		on := c.args[1] == "add"

		switch c.args[3] {
		case strconv.Itoa(workspacenet.RoutePref):
			r.Main = on
		case strconv.Itoa(workspacenet.UnreachablePref):
			r.Unreachable = on
		}
	}

	return r, nil
}

// ruleCommands are the `ip rule` commands a harness ran, each its verb and priority, where each stands
// among every command, and where the host's rules were last applied.
func ruleCommands(h *harness) (got []string, at []int, hostAt int) {
	hostAt = -1

	for i, c := range h.commands() {
		if c.bin == ipBinary && len(c.args) > 3 && c.args[0] == "rule" {
			got = append(got, c.args[1]+" "+c.args[3])
			at = append(at, i)
		}

		if c.bin == nftBinary && slices.Contains(c.args, "-f") {
			hostAt = i
		}
	}

	return got, at, hostAt
}

// A NODE WHOSE GUESTS ARE ROUTED BY MAIN PUTS BILLET'S RULES IN PLACE BEFORE IT MARKS ANY GUEST, AND
// REFUSES THEM EVERY TABLE'S NETWORKS UNTIL THEY ARE (#2088): its rules added where missing, the lookup
// first, then the host's rules written with the mark, the refusal of every tunnel and the main table's
// networks alone; a host where another rule decides first is routed by its own policy, as before, and
// nothing of billet's is added; and a node routed by the host once more lets go of billet's rules only
// after its rules mark nothing.
func TestAGuestRoutedByMainIsMarkedOnlyOnceBilletsRulesAreProved(t *testing.T) {
	t.Parallel()

	vpn := netip.MustParsePrefix("172.66.3.170/32")
	lan := netip.MustParsePrefix("203.0.114.0/24")

	setUp := func(t *testing.T, routing string, start egress.RouteRules, blocked string) (*harness, *workspaceHost) {
		t.Helper()

		rules := &fakeRouteRules{start: start, blocked: blocked}
		h, w, _ := workspaceHarness(t, egress.WithTableRoutes([]netip.Prefix{lan, vpn}, []netip.Prefix{lan}),
			egress.WithRouteRules(rules.read))
		rules.h = h
		h.p.cfg.WorkspaceRouting = routing

		return h, w
	}

	hostScript := func(w *workspaceHost) string {
		w.mu.Lock()
		defer w.mu.Unlock()

		return w.hostScript
	}

	refusesVPN := func(t *testing.T, h *harness) bool {
		t.Helper()

		onLink, err := h.p.egress.OnLink()
		if err != nil {
			t.Fatal(err)
		}

		return slices.Contains(onLink, vpn)
	}

	t.Run("main", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingMain, egress.RouteRules{}, "")

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		got, at, hostAt := ruleCommands(h)
		if want := []string{"add 98", "add 99"}; !slices.Equal(got, want) {
			t.Fatalf("billet's rules were asked as %v, want %v", got, want)
		}

		if at[1] > hostAt {
			t.Errorf("the host's rules were applied (command %d) before billet's rules were added (%v)", hostAt, at)
		}

		script := hostScript(w)
		for _, want := range []string{"ct mark set 0xb1e90000", "meta oiftype != ether counter drop", lan.String()} {
			if !strings.Contains(script, want) {
				t.Errorf("the host's rules hold no %q:\n%s", want, script)
			}
		}

		if strings.Contains(script, vpn.Addr().String()) {
			t.Errorf("the host's rules refuse the VPN's network, which no marked guest reaches:\n%s", script)
		}

		if refusesVPN(t, h) {
			t.Error("a guest's own rules are still refused the VPN's network once the host's are proved")
		}

		// WRITTEN AGAIN, NOTHING ADDED: both read as billet's.
		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got, _, _ := ruleCommands(h); len(got) != 2 {
			t.Errorf("billet's rules were asked again though they were there: %v", got)
		}
	})

	t.Run("blocked", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingMain, egress.RouteRules{}, "a policy rule at priority 50 decides first")

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got, _, _ := ruleCommands(h); len(got) != 0 {
			t.Errorf("billet's rules were added past another that decides first: %v", got)
		}

		if script := hostScript(w); strings.Contains(script, "0xb1e90000") || !strings.Contains(script, vpn.String()) {
			t.Errorf("a host where another rule decides first marks its guests, or does not refuse the VPN:\n%s", script)
		}

		if !refusesVPN(t, h) {
			t.Error("a guest's own rules are not refused the VPN's network")
		}
	})

	t.Run("host once more", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingHost, egress.RouteRules{Main: true, Unreachable: true}, "")
		h.p.egress.SetRoutedByMain(true)

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		got, at, hostAt := ruleCommands(h)
		if want := []string{"del 99", "del 98"}; !slices.Equal(got, want) {
			t.Fatalf("billet's rules were let go as %v, want %v", got, want)
		}

		if at[0] < hostAt {
			t.Errorf("billet's rules were let go (%v) before the host's rules stopped marking (command %d)", at, hostAt)
		}

		if script := hostScript(w); strings.Contains(script, "0xb1e90000") || !strings.Contains(script, vpn.String()) {
			t.Errorf("a node routed by the host marks its guests, or does not refuse the VPN:\n%s", script)
		}

		if !refusesVPN(t, h) {
			t.Error("a guest's own rules are not refused the VPN's network once routed by the host")
		}
	})
}

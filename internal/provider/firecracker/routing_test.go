package firecracker

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// fakeRouteRules is a host's policy rules as the commands a harness recorded leave them: billet's two
// added by `ip rule add` and taken away by `ip rule del`, from start, unless fixed, where no command
// changes them (an add the kernel refused, a delete that did not happen); and blocked, another rule
// ahead.
type fakeRouteRules struct {
	h       *harness
	start   egress.RouteRules
	blocked string
	fixed   bool
}

func (f *fakeRouteRules) read() (egress.RouteRules, error) {
	r := f.start
	r.Blocked = f.blocked

	if f.fixed {
		return r, nil
	}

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

// ipRules are the `ip rule` commands a harness ran, whole, where each stands among every command, and
// where the host's rules were last applied.
func ipRules(h *harness) (got [][]string, at []int, hostAt int) {
	hostAt = -1

	for i, c := range h.commands() {
		if c.bin == ipBinary && len(c.args) > 0 && c.args[0] == "rule" {
			got = append(got, c.args)
			at = append(at, i)
		}

		if c.bin == nftBinary && slices.Contains(c.args, "-f") {
			hostAt = i
		}
	}

	return got, at, hostAt
}

// billetRule is ip's words for one of billet's two rules after verb, as the kernel is asked them: the
// literal the read-back judges (egress's judgeRules) and the namespace test holds to the kernel.
func billetRule(verb string, pref int) []string {
	if pref == workspacenet.RoutePref {
		return []string{"rule", verb, "priority", "98", "fwmark", "0xb1e90000/0xffffffff", "lookup", "main", "protocol", "177"}
	}

	return []string{"rule", verb, "priority", "99", "fwmark", "0xb1e90000/0xffffffff", "unreachable", "protocol", "177"}
}

// A NODE WHOSE GUESTS ARE ROUTED BY MAIN PUTS BILLET'S RULES IN PLACE BEFORE IT MARKS ANY GUEST, AND
// REFUSES THEM EVERY TABLE'S NETWORKS UNTIL THEY ARE AND ITS MARK IS PROVED IN FORCE (#2088): its rules
// added where missing, the lookup first, then the host's rules written with the mark, the refusal of
// every tunnel and the main table's networks alone. Anything short of that (another rule deciding first,
// an add that did not land, a write that did not hold, rules of billet's left on a host routing by its
// own policy) keeps the host's rules unmarked and every guest refused every table's networks; and a node
// routed by the host once more lets go of billet's rules only after its rules mark nothing.
func TestAGuestRoutedByMainIsMarkedOnlyOnceBilletsRulesAreProved(t *testing.T) {
	t.Parallel()

	vpn := netip.MustParsePrefix("172.66.3.170/32")
	lan := netip.MustParsePrefix("203.0.114.0/24")
	proved := egress.RouteRules{Main: true, Unreachable: true}

	setUp := func(t *testing.T, routing string, rules *fakeRouteRules) (*harness, *workspaceHost) {
		t.Helper()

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

	// unmarked holds the host's rules unmarked and every guest refused the VPN's network.
	unmarked := func(t *testing.T, h *harness, w *workspaceHost) {
		t.Helper()

		if script := hostScript(w); strings.Contains(script, "0xb1e90000") || !strings.Contains(script, vpn.String()) {
			t.Errorf("the host's rules mark a guest, or do not refuse the VPN's network:\n%s", script)
		}

		if !refusesVPN(t, h) {
			t.Error("a guest's own rules are not refused the VPN's network")
		}
	}

	t.Run("main", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{})

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		got, at, hostAt := ipRules(h)
		if want := [][]string{billetRule("add", 99), billetRule("add", 98)}; !slices.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("billet's rules were asked as %q, want %q", got, want)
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

		if got, _, _ := ipRules(h); len(got) != 2 {
			t.Errorf("billet's rules were asked again though they were there: %q", got)
		}
	})

	t.Run("blocked", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{blocked: "a policy rule at priority 50 decides first"})

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got, _, _ := ipRules(h); len(got) != 0 {
			t.Errorf("billet's rules were added past another that decides first: %q", got)
		}

		unmarked(t, h, w)

		// THE REFUSAL OF EVERY TUNNEL ALL THE SAME, main being asked for.
		if script := hostScript(w); !strings.Contains(script, "meta oiftype != ether counter drop") {
			t.Errorf("a node asked to route by main does not refuse a tunnel:\n%s", script)
		}
	})

	t.Run("rules that cannot be read, after a write that marked", func(t *testing.T) {
		t.Parallel()

		var unread atomic.Bool

		rules := &fakeRouteRules{}
		h, w, _ := workspaceHarness(t, egress.WithTableRoutes([]netip.Prefix{lan, vpn}, []netip.Prefix{lan}),
			egress.WithRouteRules(func() (egress.RouteRules, error) {
				if unread.Load() {
					return egress.RouteRules{}, errors.New("netlink is busy")
				}

				return rules.read()
			}))
		rules.h = h
		h.p.cfg.WorkspaceRouting = config.WorkspaceRoutingMain

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		marked := hostScript(w)
		unread.Store(true)

		// COULD-NOT-TELL LEAVES WHAT IS IN FORCE, the mark among it, and says so.
		if err := h.p.ensureHostRules(t.Context()); err == nil || !strings.Contains(err.Error(), "could not read") {
			t.Fatalf("a write whose rules could not be read answered %v, want could-not-tell", err)
		}

		if script := hostScript(w); script != marked {
			t.Errorf("a write whose rules could not be read rewrote the host's rules:\n%s", script)
		}

		// AND THE NEXT ONE TOO: a could-not-tell is no write that un-marked, so the one after it keeps as well.
		if err := h.p.ensureHostRules(t.Context()); err == nil || !strings.Contains(err.Error(), "could not read") {
			t.Fatalf("a second write whose rules could not be read answered %v, want could-not-tell", err)
		}

		if script := hostScript(w); script != marked {
			t.Errorf("a second write whose rules could not be read rewrote the host's rules:\n%s", script)
		}
	})

	t.Run("an add that does not land", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{fixed: true})

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		// THE LOOKUP NEVER, ITS UNREACHABLE RULE NOT READ BACK: a lookup alone would hand on what main
		// cannot route.
		if got, _, _ := ipRules(h); !slices.EqualFunc(got, [][]string{billetRule("add", 99)}, slices.Equal) {
			t.Errorf("billet's rules were asked as %q, want the unreachable rule alone", got)
		}

		unmarked(t, h, w)

		if _, err := os.Lstat(filepath.Join(h.p.cfg.ChrootBase, routedMarker)); err == nil {
			t.Error("a node that never routed a guest by main recorded that it had")
		}
	})

	t.Run("a marking write that does not hold", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{start: proved, fixed: true})
		h.p.egress.SetRoutedByMain(true)

		w.mu.Lock()
		w.shortHost = "inet billet_workspace forward"
		w.mu.Unlock()

		if err := h.p.ensureHostRules(t.Context()); err == nil {
			t.Fatal("host's rules that did not hold were taken for written")
		}

		// THE MARK MAY BE IN FORCE OR NOT, but nothing vouches for it, so every guest is refused every
		// table's networks though billet's rules still read as proved.
		if !refusesVPN(t, h) {
			t.Error("a guest's own rules are narrowed though the host's marking rules are not proved in force")
		}
	})

	t.Run("host once more", func(t *testing.T) {
		t.Parallel()

		h, w := setUp(t, config.WorkspaceRoutingHost, &fakeRouteRules{start: proved})
		h.p.egress.SetRoutedByMain(true)

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		got, at, hostAt := ipRules(h)
		if want := [][]string{billetRule("del", 98), billetRule("del", 99)}; !slices.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("billet's rules were let go as %q, want %q", got, want)
		}

		if at[0] < hostAt {
			t.Errorf("billet's rules were let go (%v) before the host's rules stopped marking (command %d)", at, hostAt)
		}

		unmarked(t, h, w)
	})

	t.Run("host once more, billet's rules not let go", func(t *testing.T) {
		t.Parallel()

		// THE RULES STILL READ AS PROVED, and the provider said its guests were routed by main: the host's
		// rules written now mark nothing, so they and every guest's are every table's.
		h, w := setUp(t, config.WorkspaceRoutingHost, &fakeRouteRules{start: proved, fixed: true})
		h.p.egress.SetRoutedByMain(true)

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		unmarked(t, h, w)

		// THE UNREACHABLE RULE STAYS WHILE THE LOOKUP READS AS THERE.
		if got, _, _ := ipRules(h); !slices.EqualFunc(got, [][]string{billetRule("del", 98)}, slices.Equal) {
			t.Errorf("billet's rules were let go as %q, want the lookup's delete alone", got)
		}
	})

	t.Run("the marker, written and let go", func(t *testing.T) {
		t.Parallel()

		h, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{})
		marker := filepath.Join(h.p.cfg.ChrootBase, routedMarker)

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf("a node routing guests by main did not record it: %v", err)
		}

		h.p.cfg.WorkspaceRouting = config.WorkspaceRoutingHost

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("billet's rules let go, the marker read as %v, want gone", err)
		}
	})

	t.Run("billet's rules gone by hand, a guest's chain still main's", func(t *testing.T) {
		t.Parallel()

		rules := &fakeRouteRules{start: proved, fixed: true}
		h, w := setUp(t, config.WorkspaceRoutingMain, rules)

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		// A ROUTED GUEST WRITTEN NARROWED.
		if err := h.p.egress.Attach(t.Context(), egress.Attachment{
			Key: "billet-guest", Interface: "bw-7", Network: "bw-7", Kind: egress.Routed,
			Gateway: netip.MustParsePrefix("127.0.0.1/30"), Upstream: netip.MustParseAddrPort("127.0.0.1:5353"),
			Made: true,
		}, egress.Observe()); err != nil {
			t.Fatal(err)
		}

		if !h.p.egress.AnyRoutedByMain() {
			t.Fatal("the guest was not written routed by main")
		}

		// BILLET'S RULES TAKEN AWAY BY HAND, then the node routed by the host.
		rules.start = egress.RouteRules{}
		h.p.cfg.WorkspaceRouting = config.WorkspaceRoutingHost

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		if script := hostScript(w); !strings.Contains(script, "meta oiftype != ether counter drop") {
			t.Errorf("the refusal of a tunnel went though a guest's chain may still be main's:\n%s", script)
		}
	})
}

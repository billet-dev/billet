package firecracker

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// fakeRouteRules is a host's policy rules as the commands a harness recorded leave them: billet's two
// added by `ip rule add` and taken away by `ip rule del`, each for the range it names, from start, unless
// fixed, where no command changes them (an add the kernel refused, a delete that did not happen); and
// blocked, another rule ahead.
type fakeRouteRules struct {
	h       *harness
	start   egress.RouteRules
	blocked string
	fixed   bool
	err     error
}

func (f *fakeRouteRules) read() (egress.RouteRules, error) {
	if f.err != nil {
		return egress.RouteRules{}, f.err
	}

	r := f.start
	r.Blocked = f.blocked

	if !f.fixed {
		for _, c := range f.h.commands() {
			if c.bin != ipBinary || len(c.args) < 6 || c.args[0] != "rule" {
				continue
			}

			on := c.args[1] == "add"
			src := netip.MustParsePrefix(c.args[5])

			switch c.args[3] {
			case strconv.Itoa(workspacenet.RoutePref):
				r.Main = on
			case strconv.Itoa(workspacenet.UnreachablePref):
				r.Unreachable = on
			}

			if on {
				r.Source = src
			}
		}
	}

	if !r.Main && !r.Unreachable {
		r.Source = netip.Prefix{}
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

// billetRule is ip's words for one of billet's two rules for src after verb, as the kernel is asked them.
func billetRule(verb string, pref int, src string) []string {
	if pref == workspacenet.RoutePref {
		return []string{"rule", verb, "priority", "98", "from", src, "lookup", "main", "protocol", "177"}
	}

	return []string{"rule", verb, "priority", "99", "from", src, "unreachable", "protocol", "177"}
}

// A NODE WHOSE GUESTS ARE ROUTED BY MAIN PUTS BILLET'S RULES FOR ITS WORKSPACE RANGE IN PLACE BEFORE ANY
// GUEST IS NARROWED, AND REFUSES THEM EVERY TABLE'S NETWORKS UNTIL THEY ARE (#2088): its rules added where
// missing, the unreachable rule first, read back, and the main table's networks alone refused once they
// are, the refusal of every tunnel written whenever main is asked for. Anything short of that (another
// rule deciding first, an add that did not land, rules that cannot be read, a storage network another
// table reaches) keeps every guest refused every table's networks; rules for a range given before are
// replaced; and a node routed by the host once more lets go of billet's rules, the lookup first, then
// its marker.
func TestAGuestIsRoutedByMainOnlyOnceBilletsRulesAreProved(t *testing.T) {
	t.Parallel()

	vpn := netip.MustParsePrefix("172.66.3.170/32")
	lan := netip.MustParsePrefix("203.0.114.0/24")
	proved := func(src string) egress.RouteRules {
		return egress.RouteRules{Main: true, Unreachable: true, Source: netip.MustParsePrefix(src)}
	}

	uplink := func() (egress.MainExit, error) {
		return egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true}, nil
	}

	setUp := func(t *testing.T, routing string, rules *fakeRouteRules, opts ...egress.Option) (*harness, *workspaceHost, string) {
		t.Helper()

		h, w, _ := workspaceHarness(t, append([]egress.Option{
			egress.WithTableRoutes([]netip.Prefix{lan, vpn}, []netip.Prefix{lan}),
			egress.WithRouteRules(rules.read), egress.WithMainExit(uplink),
			egress.WithStorageTables(func(context.Context) ([]string, error) { return nil, nil }),
		}, opts...)...)
		rules.h = h
		h.p.cfg.WorkspaceRouting = routing

		// THIS HOST'S OWN LINKS ARE NOT THE TEST'S: a workspace's veth on it would hold a replacement.
		h.p.hostAddrs = func() (map[string][]netip.Prefix, error) { return map[string][]netip.Prefix{"lo": nil}, nil }

		return h, w, h.p.pool.Masked().String()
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

	// notByMain holds every guest refused the VPN's network, the host's rules and its own alike.
	notByMain := func(t *testing.T, h *harness, w *workspaceHost) {
		t.Helper()

		if script := hostScript(w); !strings.Contains(script, vpn.String()) {
			t.Errorf("the host's rules do not refuse the VPN's network:\n%s", script)
		}

		if !refusesVPN(t, h) {
			t.Error("a guest's own rules are not refused the VPN's network")
		}
	}

	belt := func(t *testing.T, w *workspaceHost, want bool) {
		t.Helper()

		if got := strings.Contains(hostScript(w), "meta oiftype != ether counter drop"); got != want {
			t.Errorf("the host's rules refuse a tunnel: %v, want %v:\n%s", got, want, hostScript(w))
		}
	}

	marker := func(h *harness) bool {
		_, err := os.Lstat(filepath.Join(h.p.cfg.ChrootBase, routedMarker))

		return err == nil
	}

	t.Run("main", func(t *testing.T) {
		t.Parallel()

		h, w, pool := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{})

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		got, at, hostAt := ipRules(h)
		if want := [][]string{billetRule("add", 99, pool), billetRule("add", 98, pool)}; !slices.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("billet's rules were asked as %q, want %q", got, want)
		}

		if at[1] > hostAt {
			t.Errorf("the host's rules were applied (command %d) before billet's rules were added (%v)", hostAt, at)
		}

		script := hostScript(w)
		if !strings.Contains(script, lan.String()) || strings.Contains(script, vpn.Addr().String()) {
			t.Errorf("the host's rules do not refuse main's networks alone:\n%s", script)
		}

		belt(t, w, true)

		if refusesVPN(t, h) {
			t.Error("a guest's own rules are still refused the VPN's network once billet's rules are proved")
		}

		if !marker(h) {
			t.Error("a node routing guests by main did not record it")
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

		h, w, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{blocked: "a policy rule at priority 50 decides first"})

		// MAIN NOT IN PLACE REFUSES THE CALLER, its rules written as they can be.
		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) || !strings.Contains(err.Error(), "priority 50 decides first") {
			t.Fatalf("a write whose routing by main is not in place answered %v, want refused", err)
		}

		if got, _, _ := ipRules(h); len(got) != 0 {
			t.Errorf("billet's rules were added past another that decides first: %q", got)
		}

		notByMain(t, h, w)
		belt(t, w, true)

		if marker(h) {
			t.Error("a node that routed no guest by main recorded that it had")
		}
	})

	t.Run("rules that cannot be read", func(t *testing.T) {
		t.Parallel()

		h, w, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{err: errors.New("netlink is busy")})

		// MAIN NOT IN PLACE REFUSES THE CALLER, its rules written as they can be.
		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) || !strings.Contains(err.Error(), "netlink is busy") {
			t.Fatalf("a write whose routing by main is not in place answered %v, want refused", err)
		}

		notByMain(t, h, w)
		belt(t, w, true)
	})

	t.Run("an add that does not land", func(t *testing.T) {
		t.Parallel()

		h, w, pool := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{fixed: true})

		// MAIN NOT IN PLACE REFUSES THE CALLER, its rules written as they can be.
		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) || !strings.Contains(err.Error(), "does not read back") {
			t.Fatalf("a write whose routing by main is not in place answered %v, want refused", err)
		}

		// THE LOOKUP NEVER, ITS UNREACHABLE RULE NOT READ BACK: a lookup alone would hand on what main
		// cannot route.
		if got, _, _ := ipRules(h); !slices.EqualFunc(got, [][]string{billetRule("add", 99, pool)}, slices.Equal) {
			t.Errorf("billet's rules were asked as %q, want the unreachable rule alone", got)
		}

		notByMain(t, h, w)
	})

	t.Run("rules for a range given before", func(t *testing.T) {
		t.Parallel()

		before := "10.240.0.0/18"
		h, w, pool := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{start: proved(before)})

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		got, _, _ := ipRules(h)
		if want := [][]string{
			billetRule("del", 98, before), billetRule("del", 99, before),
			billetRule("add", 99, pool), billetRule("add", 98, pool),
		}; !slices.EqualFunc(got, want, slices.Equal) {
			t.Errorf("billet's rules were asked as %q, want %q", got, want)
		}

		if refusesVPN(t, h) || strings.Contains(hostScript(w), vpn.Addr().String()) {
			t.Error("guests are not routed by main once billet's rules route this node's range")
		}
	})

	t.Run("host once more, the unreachable rule alone while a guest may be main's", func(t *testing.T) {
		t.Parallel()

		rules := &fakeRouteRules{}
		h, _, pool := setUp(t, config.WorkspaceRoutingMain, rules)

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		policy, err := egress.Compile([]string{"example.com"})
		if err != nil {
			t.Fatal(err)
		}

		if err := h.p.egress.Attach(t.Context(), egress.Attachment{
			Key: "billet-guest", Interface: "bw-7", Network: "bw-7", Kind: egress.Routed,
			Gateway: netip.MustParsePrefix("127.0.0.1/30"), Upstream: netip.MustParseAddrPort("127.0.0.1:5353"),
			Made: true,
		}, policy); err != nil {
			t.Fatal(err)
		}

		if !h.p.egress.AnyRoutedByMain() {
			t.Fatal("the guest was not narrowed to begin with")
		}

		// A NODE KILLED BETWEEN ITS TWO ADDS, AND HOST ASKED FOR: billet's unreachable rule alone.
		before := len(h.commands())
		rules.start, rules.fixed = egress.RouteRules{Unreachable: true, Source: netip.MustParsePrefix(pool)}, true
		h.p.cfg.WorkspaceRouting = config.WorkspaceRoutingHost

		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errRouteRulesLeft) ||
			!strings.Contains(err.Error(), "without its lookup") {
			t.Fatalf("a write with billet's unreachable rule alone answered %v, want refused", err)
		}

		for _, c := range h.commands()[before:] {
			if c.bin == ipBinary && len(c.args) > 1 && c.args[0] == "rule" {
				t.Errorf("a rule was changed while a guest's own rules may still be main's: %q", c.args)
			}
		}
	})

	t.Run("rules for a range given before, a guest running", func(t *testing.T) {
		t.Parallel()

		h, _, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{start: proved("10.240.0.0/18")})

		if err := h.p.egress.Attach(t.Context(), egress.Attachment{
			Key: "billet-guest", Interface: "bw-7", Network: "bw-7", Kind: egress.Routed,
			Gateway: netip.MustParsePrefix("127.0.0.1/30"), Upstream: netip.MustParseAddrPort("127.0.0.1:5353"),
			Made: true,
		}, egress.Observe()); err != nil {
			t.Fatal(err)
		}

		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) || !strings.Contains(err.Error(), "replaced only once") {
			t.Fatalf("rules for another range under a running guest answered %v, want refused", err)
		}

		if got, _, _ := ipRules(h); len(got) != 0 {
			t.Errorf("rules a running guest's veth is routed by were changed under it: %q", got)
		}
	})

	t.Run("rules for a range given before, a workspace's veth egress has not taken up", func(t *testing.T) {
		t.Parallel()

		h, _, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{start: proved("10.240.0.0/18")})
		h.p.hostAddrs = func() (map[string][]netip.Prefix, error) {
			return map[string][]netip.Prefix{"lo": nil, config.WorkspaceLinkPrefix + "3": nil}, nil
		}

		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) ||
			!strings.Contains(err.Error(), "replaced only once") {
			t.Fatalf("rules for another range beside a workspace's veth answered %v, want refused", err)
		}

		if got, _, _ := ipRules(h); len(got) != 0 {
			t.Errorf("rules a workspace's veth is routed by were changed under it: %q", got)
		}
	})

	t.Run("a storage network another table reaches", func(t *testing.T) {
		t.Parallel()

		h, w, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{})
		storageGuard(w)

		h.mu.Lock()
		answer := h.answer
		h.answer = func(bin string, args []string) []byte {
			if bin == ipBinary && slices.Equal(args, []string{"-4", "-j", "route", "get", "10.20.0.0"}) {
				return []byte(`[{"dst":"10.20.0.0","dev":"tailscale0","table":"52","flags":[]}]`)
			}

			return answer(bin, args)
		}
		h.mu.Unlock()

		// MAIN NOT IN PLACE REFUSES THE CALLER, its rules written as they can be.
		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) || !strings.Contains(err.Error(), "by table") {
			t.Fatalf("a write whose routing by main is not in place answered %v, want refused", err)
		}

		if got, _, _ := ipRules(h); len(got) != 0 {
			t.Errorf("billet's rules were added on a host whose storage another table reaches: %q", got)
		}

		notByMain(t, h, w)
	})

	t.Run("a route into storage by another table", func(t *testing.T) {
		t.Parallel()

		h, w, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{},
			egress.WithStorageTables(func(context.Context) ([]string, error) { return []string{"table 52"}, nil }))

		// MAIN NOT IN PLACE REFUSES THE CALLER, its rules written as they can be.
		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) || !strings.Contains(err.Error(), "table 52") {
			t.Fatalf("a write on a host with a mesh route into its storage answered %v, want refused", err)
		}

		if got, _, _ := ipRules(h); len(got) != 0 {
			t.Errorf("billet's rules were added on a host with a mesh route into its storage: %q", got)
		}

		notByMain(t, h, w)
	})

	t.Run("a tunnel in main", func(t *testing.T) {
		t.Parallel()

		h, w, _ := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{},
			egress.WithMainExit(func() (egress.MainExit, error) {
				return egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true,
					Tunnels: []string{"wg0"}}, nil
			}))

		// MAIN NOT IN PLACE REFUSES THE CALLER, its rules written as they can be.
		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errNotRoutedByMain) || !strings.Contains(err.Error(), "by wg0") {
			t.Fatalf("a write on a host whose main routes public addresses by a tunnel answered %v, want refused", err)
		}

		if got, _, _ := ipRules(h); len(got) != 0 {
			t.Errorf("billet's rules were added on a host whose main reaches public addresses by a tunnel: %q", got)
		}

		notByMain(t, h, w)
	})

	t.Run("a write that does not hold", func(t *testing.T) {
		t.Parallel()

		// BILLET'S RULES PROVED ROUTE EVERY GUEST BY MAIN, whatever became of the host's table.
		h, w, pool := setUp(t, config.WorkspaceRoutingMain, &fakeRouteRules{start: proved("127.0.0.0/18"), fixed: true})

		w.mu.Lock()
		w.shortHost = "inet billet_workspace forward"
		w.mu.Unlock()

		if err := h.p.ensureHostRules(t.Context()); err == nil {
			t.Fatal("host's rules that did not hold were taken for written")
		}

		if pool != "127.0.0.0/18" || refusesVPN(t, h) {
			t.Errorf("guests are refused the VPN's network though billet's rules route %s by main", pool)
		}
	})

	t.Run("host once more", func(t *testing.T) {
		t.Parallel()

		h, w, pool := setUp(t, config.WorkspaceRoutingHost, &fakeRouteRules{start: proved("127.0.0.0/18")})
		h.p.egress.SetRoutedByMain(true)

		if err := installEmpty(h.p.cfg.ChrootBase, routedMarker); err != nil {
			t.Fatal(err)
		}

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		got, at, hostAt := ipRules(h)
		if want := [][]string{billetRule("del", 98, pool), billetRule("del", 99, pool)}; !slices.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("billet's rules were let go as %q, want %q", got, want)
		}

		if at[0] < hostAt {
			t.Errorf("billet's rules were let go (%v) before the host's rules were written (command %d)", at, hostAt)
		}

		notByMain(t, h, w)

		if marker(h) {
			t.Error("billet's rules let go, the marker stayed")
		}
	})

	t.Run("host once more, the lookup's delete not landing", func(t *testing.T) {
		t.Parallel()

		h, w, pool := setUp(t, config.WorkspaceRoutingHost, &fakeRouteRules{start: proved("127.0.0.0/18"), fixed: true})

		// RULES THAT DO NOT ALL GO REFUSE THE CALLER, so no guest is launched into an unreachable rule.
		if err := h.p.ensureHostRules(t.Context()); !errors.Is(err, errRouteRulesLeft) {
			t.Fatalf("a write whose rules did not all go answered %v, want refused", err)
		}

		notByMain(t, h, w)

		// THE UNREACHABLE RULE STAYS WHILE THE LOOKUP READS AS THERE.
		if got, _, _ := ipRules(h); !slices.EqualFunc(got, [][]string{billetRule("del", 98, pool)}, slices.Equal) {
			t.Errorf("billet's rules were let go as %q, want the lookup's delete alone", got)
		}
	})

	t.Run("billet's rules gone by hand, a guest's chain still main's", func(t *testing.T) {
		t.Parallel()

		rules := &fakeRouteRules{start: proved("127.0.0.0/18"), fixed: true}
		h, w, _ := setUp(t, config.WorkspaceRoutingMain, rules)

		if err := h.p.ensureHostRules(t.Context()); err != nil {
			t.Fatal(err)
		}

		// A LISTED ROUTED GUEST WRITTEN NARROWED.
		policy, err := egress.Compile([]string{"example.com"})
		if err != nil {
			t.Fatal(err)
		}

		if err := h.p.egress.Attach(t.Context(), egress.Attachment{
			Key: "billet-guest", Interface: "bw-7", Network: "bw-7", Kind: egress.Routed,
			Gateway: netip.MustParsePrefix("127.0.0.1/30"), Upstream: netip.MustParseAddrPort("127.0.0.1:5353"),
			Made: true,
		}, policy); err != nil {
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

		belt(t, w, true)
	})
}

// storageGuard gives w's guard the storage network 10.20.0.0/24, as the host role's does.
func storageGuard(w *workspaceHost) {
	set := `{"set":{"family":"inet","name":"storage_v4","table":"billet_guard","elem":[` +
		`{"prefix":{"addr":"10.20.0.0","len":24}}]}}`
	table := `{"table":{"family":"inet","name":"billet_guard"}},{"chain":{"family":"inet","table":"billet_guard",` +
		`"name":"forward","type":"filter","hook":"forward","prio":0,"policy":"accept"}}`
	drop := `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","comment":"` +
		egress.WorkspaceStorageUnmarkedComment + `","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"` + workspacenet.LinkPrefix + `*"}},` +
		`{"match":{"op":"!=","left":{"meta":{"key":"mark"}},"right":` + strconv.Itoa(int(egress.StorageMark)) + `}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@storage_v4"}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},` +
		`"right":{"set":[3300,6789,{"range":[6800,7568]}]}}},{"drop":null}]}}`

	w.kernel.mu.Lock()
	w.kernel.guardTable = `{"nftables":[` + table + `,` + set + `,` + drop + `]}`
	w.kernel.mu.Unlock()
}

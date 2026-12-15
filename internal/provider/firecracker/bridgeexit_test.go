package firecracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// The guest bridges' networks, as their addresses say.
var bridgeNets = map[string]netip.Prefix{
	"br0": netip.MustParsePrefix("172.31.0.0/24"), "br1": netip.MustParsePrefix("172.31.1.0/24"),
}

// fakeBridgeHost is a host's guest bridges' rules and exit table as billet's commands leave them. It
// does not judge rules (egress's judgeBridgeRules does, tested on its own): it answers routed for a
// bridge holding billet's two or an operator's, unless a test puts a rule ahead.
type fakeBridgeHost struct {
	mu sync.Mutex
	// script is the exit table's last script, "" before any; deleted says it was taken away; empty
	// lists the table with no rule in it whatever was written.
	script         string
	deleted, empty bool
	// billets is billet's own rules for each bridge, by what `ip rule` was asked.
	billets map[string]egress.BridgeRoute
	// operator says an operator's identical rules route each bridge it names; ahead blocks one.
	operator map[string]bool
	ahead    map[string]string
	// asked is each set of networks the rules were read for; events is the exit table's writes and the
	// rules' changes, in order.
	asked  []map[string]netip.Prefix
	events []string
	// readErr fails every read of the rules; refuse refuses billet's unreachable rule's add for a bridge.
	readErr error
	refuse  map[string]bool
	// noLocal says a bridge's local lookup is not first; readErrFrom fails every read from that one on,
	// counting from 1; tablesErr fails nft's listing of the host's tables.
	noLocal     map[string]bool
	readErrFrom int
	tablesErr   bool
}

func (f *fakeBridgeHost) read(bridges map[string]netip.Prefix) (egress.BridgeRules, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, maps.Clone(bridges))

	if f.readErr != nil {
		return egress.BridgeRules{}, f.readErr
	}

	if f.readErrFrom > 0 && len(f.asked) >= f.readErrFrom {
		return egress.BridgeRules{}, errors.New("netlink is busy")
	}

	out := egress.BridgeRules{Bridges: map[string]egress.BridgeRoute{}, Owned: map[string]egress.BridgeRoute{}}

	for bridge, r := range f.billets {
		if r.Lookup || r.Unreachable {
			out.Owned[bridge] = r
		}
	}

	for bridge := range bridges {
		r := f.billets[bridge]
		r.Blocked = f.ahead[bridge]

		if f.noLocal[bridge] {
			r.Blocked, r.NoLocal = "no lookup of the local table at priority 0 decides first", true
		}

		r.Routed = r.Blocked == "" && (f.operator[bridge] || (r.Lookup && r.Unreachable))
		out.Bridges[bridge] = r
	}

	return out, nil
}

// observe records what billet asks of `ip rule` and nft, as the host would hold it.
func (f *fakeBridgeHost) observe(bin string, args []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case bin == ipBinary && len(args) > 5 && args[0] == "rule" && slices.Contains(args, "iif"):
		bridge := args[slices.Index(args, "iif")+1]
		r := f.billets[bridge]
		on := args[1] == "add"

		if on && f.refuse[bridge] && slices.Contains(args, "unreachable") {
			return errors.New("RTNETLINK answers: Operation not permitted")
		}

		if slices.Contains(args, "unreachable") {
			r.Unreachable = on
		} else {
			r.Lookup = on
		}

		f.billets[bridge] = r
		f.events = append(f.events, strings.Join(args, " "))
	case bin == nftBinary && slices.Contains(args, "-f"):
		path := args[slices.Index(args, "-f")+1]
		if !strings.Contains(path, ".billet-bridge-exit-") {
			return nil
		}

		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		f.script, f.deleted = string(raw), strings.Contains(string(raw), "delete table")
		f.events = append(f.events, "exit table")
	case bin == nftBinary && len(args) == 5 && args[1] == "list" && args[4] == "billet_bridge_exit":
		if f.script == "" || f.deleted {
			return errors.New("Error: No such file or directory")
		}
	case bin == nftBinary && slices.Equal(args, []string{"-j", "list", "tables"}) && f.tablesErr:
		return errors.New("Error: Could not process rule: Operation not permitted")
	}

	return nil
}

// answer lists the exit table as its last script wrote it, or with no rule.
func (f *fakeBridgeHost) answer(bin string, args []string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	// THE HOST'S TABLES, the exit table among them once written and not taken away.
	if bin == nftBinary && slices.Equal(args, []string{"-j", "list", "tables"}) {
		tables := `{"metainfo":{"version":"1.0.9"}},{"table":{"family":"inet","name":"billet_egress_routed","handle":1}}`
		if f.script != "" && !f.deleted {
			tables += `,{"table":{"family":"inet","name":"billet_bridge_exit","handle":9}}`
		}

		return []byte(`{"nftables":[` + tables + `]}`)
	}

	if bin == nftBinary && len(args) == 5 && args[1] == "list" && args[4] == "billet_bridge_exit" {
		if f.empty {
			return listing(workspacenet.RuleCounts{bridgeExitTable + " " + bridgeExitChain: 0}, bridgeExitTable)
		}

		return listing(workspacenet.ScriptRules(f.script), bridgeExitTable)
	}

	return nil
}

// bridgeHarness is a provider with a trusted and an untrusted bridge, main's way out exit, and f as
// its host's guest bridges; a bridge named in unreadable has an address that cannot be read.
func bridgeHarness(t *testing.T, exit func() (egress.MainExit, error), f *fakeBridgeHost, unreadable ...string) *harness {
	t.Helper()

	if f.billets == nil {
		f.billets = map[string]egress.BridgeRoute{}
	}

	h, _ := egressHarnessIn(t, &egressKernel{}, t.TempDir(), egress.WithMainExit(exit),
		egress.WithBridgeRules(f.read))
	h.p.cfg.UntrustedBridge = "br1"
	h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
		network, ok := bridgeNets[name]
		if !ok || slices.Contains(unreadable, name) {
			return netip.Prefix{}, fmt.Errorf("no address on %s", name)
		}

		return netip.PrefixFrom(network.Addr().Next(), network.Bits()), nil
	}

	h.mu.Lock()
	h.refuse, h.answer = f.observe, f.answer
	h.mu.Unlock()

	return h
}

// bridgeEvents is f's events.
func bridgeEvents(f *fakeBridgeHost) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.events)
}

// wantScript is the exit table's script for bridges, as nft is to be asked it, main's way out the uplink.
func wantScript(bridges ...string) string { return wantScriptThrough([]string{"eno2np1"}, bridges...) }

// wantScriptThrough is wantScript letting out main's default devices through.
func wantScriptThrough(through []string, bridges ...string) string {
	s := "add table inet billet_bridge_exit\nflush table inet billet_bridge_exit\n" +
		"add chain inet billet_bridge_exit forward { type filter hook forward priority filter - 10; policy accept; }\n"

	except := ""

	if len(through) > 0 {
		quoted := make([]string, len(through))
		for i, d := range through {
			quoted[i] = fmt.Sprintf("%q", d)
		}

		except = " oifname != { " + strings.Join(quoted, ", ") + " }"
	}

	for _, b := range bridges {
		s += fmt.Sprintf("add rule inet billet_bridge_exit forward iifname %q meta oiftype != ether%s counter drop\n",
			b, except)
	}

	return s
}

var (
	uplinkExit = func() (egress.MainExit, error) {
		return egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true}, nil
	}
	addBoth = []string{
		"exit table",
		"rule add priority 101 iif br0 unreachable protocol 177", "rule add priority 100 iif br0 lookup main protocol 177",
		"rule add priority 101 iif br1 unreachable protocol 177", "rule add priority 100 iif br1 lookup main protocol 177",
	}
)

// A GUEST BRIDGE IS ROUTED BY MAIN OR NOWHERE, AND NEVER LEAVES BY A DEVICE THAT IS NOT ETHERNET BUT
// MAIN'S OWN DEFAULT'S (GHSA-7m25): the drop first, written whole and proved, then billet's unreachable rule
// and then its lookup for each bridge not yet routed and whose local lookup comes first, an operator's
// alike serving as well; a trusted bridge an operator routes by the host is left to it and billet's rules
// for it come off, once the drop is proved; a host whose default is a tunnel lets guests out by it; a read
// of main's way out that fails leaves the drop at its strictest. Nothing else is ever taken away, and none
// of it refuses anything: what is wrong is said.
func TestAGuestBridgeIsRoutedByMainAndNeverByATunnel(t *testing.T) {
	t.Parallel()

	tunnel := func() (egress.MainExit, error) {
		return egress.MainExit{Devices: []string{"wg0"}, Covered: true}, nil
	}

	t.Run("both bridges, nothing there", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if f.script != wantScript("br0", "br1") {
			t.Errorf("the exit table was written as\n%s\nwant\n%s", f.script, wantScript("br0", "br1"))
		}

		// THE DROP FIRST, then the unreachable rule before the lookup, each bridge in turn.
		if got := bridgeEvents(f); !slices.Equal(got, addBoth) {
			t.Errorf("billet did %q, want %q", got, addBoth)
		}

		// BOTH SAID TO EGRESS AS ROUTED BY MAIN, so their listed guests are narrowed.
		if got := h.p.egress.BridgesRoutedByMain(); !slices.Equal(got, []string{"br0", "br1"}) {
			t.Errorf("the bridges said routed by main were %q, want both", got)
		}

		// THE RULES READ FOR EACH BRIDGE'S OWN NETWORK, masked.
		if len(f.asked) == 0 || !maps.Equal(f.asked[0], bridgeNets) {
			t.Errorf("the rules were read for %v, want %v", f.asked, bridgeNets)
		}

		// ONCE MORE, THE TABLE WRITTEN AGAIN AND NOTHING ELSE: both read as routed.
		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := bridgeEvents(f); !slices.Equal(got, append(slices.Clone(addBoth), "exit table")) {
			t.Errorf("a second keep left %q", got)
		}
	})

	t.Run("an operator's rules already route them", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{operator: map[string]bool{"br0": true, "br1": true}}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := bridgeEvents(f); !slices.Equal(got, []string{"exit table"}) || f.script != wantScript("br0", "br1") {
			t.Errorf("beside an operator's rules billet did %q, writing\n%s", got, f.script)
		}
	})

	t.Run("billet's unreachable rule there, its lookup not", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br1": {Unreachable: true}},
			operator: map[string]bool{"br0": true}}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got, want := bridgeEvents(f), []string{"exit table", "rule add priority 100 iif br1 lookup main protocol 177"}; !slices.Equal(got, want) {
			t.Errorf("billet did %q, want %q", got, want)
		}
	})

	t.Run("the trusted bridge routed by the host", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br0": {Lookup: true, Unreachable: true}},
			operator: map[string]bool{"br1": true}}
		h := bridgeHarness(t, uplinkExit, f)
		h.p.cfg.BridgeRouting = config.BridgeRoutingHost

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if f.script != wantScript("br1") {
			t.Errorf("the exit table is not the untrusted bridge's alone:\n%s", f.script)
		}

		want := []string{"exit table", "rule del priority 101 iif br0 unreachable protocol 177",
			"rule del priority 100 iif br0 lookup main protocol 177"}
		if got := bridgeEvents(f); !slices.Equal(got, want) {
			t.Errorf("billet did %q, want %q", got, want)
		}

		if got := h.p.egress.BridgesRoutedByMain(); !slices.Equal(got, []string{"br1"}) {
			t.Errorf("the bridges said routed by main were %q, want the untrusted one alone", got)
		}
	})

	t.Run("main's default leaves by a tunnel", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br1": {Lookup: true, Unreachable: true}}}
		h := bridgeHarness(t, tunnel, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		// THE HOST'S OWN WAY OUT LETS OUT, and nothing is taken away.
		if f.script != wantScriptThrough([]string{"wg0"}, "br0", "br1") {
			t.Errorf("the exit table was written as\n%s", f.script)
		}

		want := []string{"exit table", "rule add priority 101 iif br0 unreachable protocol 177",
			"rule add priority 100 iif br0 lookup main protocol 177"}
		if got := bridgeEvents(f); !slices.Equal(got, want) {
			t.Errorf("billet did %q, want %q", got, want)
		}

		// NONE SAID: the drop lets main's own tunnel out, so nothing narrows a guest by it.
		if got := h.p.egress.BridgesRoutedByMain(); len(got) != 0 {
			t.Errorf("with main's default a tunnel the bridges said routed by main were %q, want none", got)
		}
	})

	// WHAT OF MAIN'S WAY OUT A GUEST IS NOT GIVEN IS SAID, the drop and the rules kept all the same: no
	// default at all, a partial cover, one that refuses, or a tunnel route of main's beside an uplink.
	for name, c := range map[string]struct {
		exit egress.MainExit
		said string
	}{
		"no default in main": {said: "no default route"},
		"half the space":     {exit: egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true}, said: "only part"},
		"a tunnel route of main's beside an uplink": {
			exit: egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true, Tunnels: []string{"wg0"}},
			said: "routes a network by wg0",
		},
		"a default that refuses": {
			exit: egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true, Refusing: true},
			said: "refuses",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeBridgeHost{}
			h := bridgeHarness(t, func() (egress.MainExit, error) { return c.exit, nil }, f)

			err := h.p.ensureBridgeExit(t.Context())
			if !errors.Is(err, errBridgesNotRouted) || !strings.Contains(err.Error(), c.said) {
				t.Errorf("billet answered %v, want said %q", err, c.said)
			}

			if f.script != wantScriptThrough(c.exit.Devices, "br0", "br1") || !slices.Equal(bridgeEvents(f), addBoth) {
				t.Errorf("billet did %q, writing\n%s", bridgeEvents(f), f.script)
			}
		})
	}

	t.Run("main's way out unread", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br1": {Lookup: true, Unreachable: true}}}
		h := bridgeHarness(t, func() (egress.MainExit, error) { return egress.MainExit{}, errors.New("netlink is busy") }, f)

		if err := h.p.ensureBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "netlink is busy") {
			t.Fatalf("an unread way out answered %v, want said", err)
		}

		// THE DROP AT ITS STRICTEST, no device let out but Ethernet, and the rules added.
		want := []string{"exit table", "rule add priority 101 iif br0 unreachable protocol 177",
			"rule add priority 100 iif br0 lookup main protocol 177"}
		if f.script != wantScriptThrough(nil, "br0", "br1") || !slices.Equal(bridgeEvents(f), want) {
			t.Errorf("with main's way out unread billet did %q, writing\n%s", bridgeEvents(f), f.script)
		}

		// NONE SAID: main's way out could not be held to Ethernet, so nothing narrows a guest by it.
		if got := h.p.egress.BridgesRoutedByMain(); len(got) != 0 {
			t.Errorf("with main's way out unread the bridges said routed by main were %q, want none", got)
		}
	})

	t.Run("a bridge whose local lookup is not first", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{noLocal: map[string]bool{"br1": true}, operator: map[string]bool{"br0": true}}
		h := bridgeHarness(t, uplinkExit, f)

		err := h.p.ensureBridgeExit(t.Context())
		if !errors.Is(err, errBridgesNotRouted) || !strings.Contains(err.Error(), "no lookup of the local table") {
			t.Fatalf("a bridge with no local lookup first answered %v, want said", err)
		}

		// ITS DROP, AND NO RULE AHEAD OF THE HOST'S OWN ADDRESSES.
		if got := bridgeEvents(f); !slices.Equal(got, []string{"exit table"}) || f.script != wantScript("br0", "br1") {
			t.Errorf("billet did %q, writing\n%s", got, f.script)
		}
	})

	t.Run("a bridge's network unread", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f, "br0")

		err := h.p.ensureBridgeExit(t.Context())
		if err == nil || !strings.Contains(err.Error(), "no address on br0") ||
			strings.Contains(err.Error(), "br0: billet's rules") {
			t.Fatalf("an unread bridge answered %v, want its address said and nothing of its rules", err)
		}

		// ITS DROP ALL THE SAME, and only its rules wait.
		want := []string{"exit table", "rule add priority 101 iif br1 unreachable protocol 177",
			"rule add priority 100 iif br1 lookup main protocol 177"}
		if f.script != wantScript("br0", "br1") || !slices.Equal(bridgeEvents(f), want) {
			t.Errorf("billet did %q, writing\n%s", bridgeEvents(f), f.script)
		}
	})

	t.Run("the drop not in force", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{empty: true}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "billet_bridge_exit") {
			t.Fatalf("a drop that does not list answered %v, want said", err)
		}

		// THE RULES ADDED ALL THE SAME: they keep a guest from the VPN's table on their own.
		if got := bridgeEvents(f); !slices.Equal(got, addBoth) {
			t.Errorf("billet did %q with the drop not proved, want the rules added", got)
		}

		// NONE SAID ROUTED BY MAIN with the drop not proved: no listed guest is narrowed on the rules alone.
		if got := h.p.egress.BridgesRoutedByMain(); len(got) != 0 {
			t.Errorf("with the drop not proved the bridges said routed by main were %q, want none", got)
		}
	})

	t.Run("the drop not in force, a bridge no longer routed", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{empty: true, billets: map[string]egress.BridgeRoute{"br0": {Lookup: true, Unreachable: true}},
			operator: map[string]bool{"br1": true}}
		h := bridgeHarness(t, uplinkExit, f)
		h.p.cfg.BridgeRouting = config.BridgeRoutingHost

		if err := h.p.ensureBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "billet_bridge_exit") {
			t.Fatalf("a drop that does not list answered %v, want said", err)
		}

		// NOTHING TAKEN AWAY until the drop is proved.
		if got := bridgeEvents(f); !slices.Equal(got, []string{"exit table"}) {
			t.Errorf("billet did %q with the drop not proved, want nothing taken away", got)
		}
	})

	t.Run("a rule decides ahead", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{ahead: map[string]string{"br1": "a policy rule at priority 50 decides what br1 forwards first"}}
		h := bridgeHarness(t, uplinkExit, f)

		err := h.p.ensureBridgeExit(t.Context())
		if !errors.Is(err, errBridgesNotRouted) || !strings.Contains(err.Error(), "priority 50") {
			t.Fatalf("a bridge another rule decides first answered %v, want said", err)
		}

		if f.script != wantScript("br0", "br1") {
			t.Errorf("the drop is not the guarantee where the rules are not:\n%s", f.script)
		}

		if got := h.p.egress.BridgesRoutedByMain(); !slices.Equal(got, []string{"br0"}) {
			t.Errorf("the bridges said routed by main were %q, want br0 alone", got)
		}
	})

	t.Run("billet's lookup there, its unreachable rule not", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br1": {Lookup: true}},
			operator: map[string]bool{"br0": true}}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got, want := bridgeEvents(f), []string{"exit table", "rule add priority 101 iif br1 unreachable protocol 177"}; !slices.Equal(got, want) {
			t.Errorf("billet did %q, want %q", got, want)
		}
	})

	t.Run("an unreachable rule the kernel refuses", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{refuse: map[string]bool{"br1": true}, operator: map[string]bool{"br0": true}}
		h := bridgeHarness(t, uplinkExit, f)

		err := h.p.ensureBridgeExit(t.Context())
		if err == nil || !strings.Contains(err.Error(), "Operation not permitted") ||
			!strings.Contains(err.Error(), "br1: billet's rules for it do not read back") {
			t.Fatalf("a refused add answered %v, want said", err)
		}

		// ITS LOOKUP NEVER WITHOUT IT.
		if got := bridgeEvents(f); !slices.Equal(got, []string{"exit table"}) {
			t.Errorf("billet did %q after its unreachable rule was refused", got)
		}
	})

	t.Run("the rules unread", func(t *testing.T) {
		t.Parallel()

		// A GOOD KEEP FIRST, so the one that ends early is seen to clear what it said.
		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil || len(h.p.egress.BridgesRoutedByMain()) != 2 {
			t.Fatalf("a good keep answered %v and said %q", err, h.p.egress.BridgesRoutedByMain())
		}

		f.mu.Lock()
		f.readErr, f.events = errors.New("netlink is busy"), nil
		f.mu.Unlock()

		err := h.p.ensureBridgeExit(t.Context())
		if err == nil || !strings.Contains(err.Error(), "read this host's policy rules for guest bridges: netlink is busy") {
			t.Fatalf("unread rules answered %v, want said", err)
		}

		if got := bridgeEvents(f); !slices.Equal(got, []string{"exit table"}) {
			t.Errorf("billet did %q with the rules unread, want the drop alone", got)
		}

		if got := h.p.egress.BridgesRoutedByMain(); len(got) != 0 {
			t.Errorf("with the rules unread the bridges said routed by main were %q, want none", got)
		}
	})

	t.Run("on a node that does not own the tables", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		// A FAKE KERNEL FOR BOTH, never the machine's own nft.
		k := &egressKernel{}
		lock := filepath.Join(t.TempDir(), "egress.lock")
		owner := newTestEgressHost(t.TempDir(), slog.Default(), egress.WithRunner(k.run), egress.WithExclusionFile(lock))
		t.Cleanup(owner.Close)
		owner.Prepare(t.Context())

		elsewhere := newTestEgressHost(t.TempDir(), slog.Default(), egress.WithRunner(k.run), egress.WithExclusionFile(lock),
			egress.WithMainExit(uplinkExit), egress.WithBridgeRules(f.read))
		t.Cleanup(elsewhere.Close)
		elsewhere.Prepare(t.Context())

		if err := elsewhere.Ready(); !errors.Is(err, egress.ErrExclusionHeld) {
			t.Fatalf("the second egress host's readiness = %v, want another owning the tables", err)
		}

		h.p.egress = elsewhere
		elsewhere.SetBridgesRoutedByMain([]string{"br0", "br1"})

		if err := h.p.ensureBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "does not hold it") {
			t.Fatalf("a node not owning the tables answered %v, want said", err)
		}

		if got := elsewhere.BridgesRoutedByMain(); len(got) != 0 {
			t.Errorf("a node not owning the tables left %q said routed by main, want none", got)
		}

		if got := bridgeEvents(f); len(got) != 0 {
			t.Errorf("a node not owning the tables changed them: %q", got)
		}
	})

	t.Run("a change of the host's networks keeps it", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		// THE NETWORKS AS LAST WRITTEN, so nothing else of the change is asked.
		now, err := h.p.egress.OnLink()
		if err != nil {
			t.Fatal(err)
		}

		h.p.hostRulesMu.Lock()
		h.p.onLinkApplied = now
		h.p.hostRulesMu.Unlock()

		h.p.hostNetworksChanged(t.Context(), false)

		if !slices.Equal(bridgeEvents(f), addBoth) {
			t.Errorf("a change of the host's networks did %q", bridgeEvents(f))
		}
	})

	t.Run("no bridge routed", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br0": {Lookup: true, Unreachable: true}}}
		h := bridgeHarness(t, uplinkExit, f)
		h.p.cfg.UntrustedBridge, h.p.cfg.BridgeRouting = "", config.BridgeRoutingHost

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		want := []string{"exit table", "rule del priority 101 iif br0 unreachable protocol 177",
			"rule del priority 100 iif br0 lookup main protocol 177"}
		if got := bridgeEvents(f); !f.deleted || !slices.Equal(got, want) {
			t.Errorf("with no bridge routed billet did %q, the table deleted %v", got, f.deleted)
		}
	})

	t.Run("billet's lookup alone, for a bridge no longer routed", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br0": {Lookup: true}}, operator: map[string]bool{"br1": true}}
		h := bridgeHarness(t, uplinkExit, f)
		h.p.cfg.BridgeRouting = config.BridgeRoutingHost

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		want := []string{"exit table", "rule del priority 100 iif br0 lookup main protocol 177"}
		if got := bridgeEvents(f); !slices.Equal(got, want) {
			t.Errorf("billet did %q, want %q", got, want)
		}
	})

	t.Run("main's devices twice, and one nft would not read", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{operator: map[string]bool{"br0": true, "br1": true}}
		h := bridgeHarness(t, func() (egress.MainExit, error) {
			return egress.MainExit{Devices: []string{"wg0", "eno2np1", "wg0", `we"ird`}, Covered: true}, nil
		}, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		want := `add rule inet billet_bridge_exit forward iifname "br1" meta oiftype != ether oifname != { "eno2np1", "wg0" } counter drop`
		if !strings.Contains(f.script, want+"\n") {
			t.Errorf("the exit table was written as\n%s\nwant a line\n%s", f.script, want)
		}
	})

	t.Run("the read-back fails", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{readErrFrom: 2}
		h := bridgeHarness(t, uplinkExit, f)

		h.p.egress.SetBridgesRoutedByMain([]string{"br0", "br1"})

		if err := h.p.ensureBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "read back") {
			t.Fatalf("a read-back that failed answered %v, want said", err)
		}

		if got := h.p.egress.BridgesRoutedByMain(); len(got) != 0 {
			t.Errorf("a keep whose read-back failed left %q said routed by main, want none", got)
		}
	})

	t.Run("a keep whose caller has gone", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		h.p.keepBridgeExit(ctx)

		if got := bridgeEvents(f); !slices.Equal(got, addBoth) {
			t.Errorf("a keep whose caller had gone did %q, want it whole", got)
		}
	})

	t.Run("the sweep keeps it", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		h.p.KeepWorkspaces(t.Context(), nil)

		if f.script != wantScript("br0", "br1") || !slices.Equal(bridgeEvents(f), addBoth) {
			t.Errorf("a sweep did %q, writing\n%s", bridgeEvents(f), f.script)
		}
	})
}

// BILLET CHECK READS WHAT IS KEPT AND WRITES NOTHING (GHSA-7m25): each bridge's rules and the drop, a tunnel
// default said as the host's own way out, and a drop that cannot be listed said as could-not-tell.
func TestBilletCheckReadsTheGuestBridgesWayOut(t *testing.T) {
	t.Parallel()

	t.Run("kept", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		before := len(bridgeEvents(f))

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || !r.Dropped || !r.Ethernet || r.Note != "" || !slices.Equal(r.Through, []string{"eno2np1"}) ||
			!r.Routed["br0"].Routed || !r.Routed["br1"].Routed {
			t.Errorf("a kept host read as %+v (%v)", r, err)
		}

		if len(bridgeEvents(f)) != before {
			t.Errorf("the check changed the host: %q", bridgeEvents(f)[before:])
		}
	})

	t.Run("nothing written", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || r.Dropped || r.DropErr != nil || r.Routed["br1"].Routed {
			t.Errorf("a host with nothing kept read as %+v (%v)", r, err)
		}
	})

	t.Run("a drop that lists short", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		f.mu.Lock()
		f.empty = true
		f.mu.Unlock()

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || r.Dropped || r.DropErr == nil || !strings.Contains(r.DropErr.Error(), "holds 0 rules") {
			t.Errorf("a drop listed short read as %+v (%v), want could-not-tell", r, err)
		}
	})

	t.Run("the host's tables unlisted", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{tablesErr: true}
		h := bridgeHarness(t, uplinkExit, f)

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || r.Dropped || r.DropErr == nil || !strings.Contains(r.DropErr.Error(), "list the host's tables") {
			t.Errorf("tables nft would not list read as %+v (%v), want could-not-tell", r, err)
		}
	})

	t.Run("main's way out unread", func(t *testing.T) {
		t.Parallel()

		h := bridgeHarness(t, func() (egress.MainExit, error) { return egress.MainExit{}, errors.New("netlink is busy") },
			&fakeBridgeHost{})

		if _, err := h.p.CheckBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "read how the main table") {
			t.Errorf("an unread way out answered %v, want said", err)
		}
	})

	t.Run("the rules unread", func(t *testing.T) {
		t.Parallel()

		h := bridgeHarness(t, uplinkExit, &fakeBridgeHost{readErr: errors.New("netlink is busy")})

		if _, err := h.p.CheckBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "policy rules for guest bridges") {
			t.Errorf("unread rules answered %v, want said", err)
		}
	})

	t.Run("no bridge routed", func(t *testing.T) {
		t.Parallel()

		h := bridgeHarness(t, uplinkExit, &fakeBridgeHost{})
		h.p.cfg.UntrustedBridge, h.p.cfg.BridgeRouting = "", config.BridgeRoutingHost

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || len(r.Bridges) != 0 || r.Dropped || r.DropErr != nil {
			t.Errorf("no bridge routed read as %+v (%v)", r, err)
		}
	})

	t.Run("a tunnel default", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, func() (egress.MainExit, error) {
			return egress.MainExit{Devices: []string{"wg0"}, Covered: true}, nil
		}, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || r.Ethernet || !slices.Equal(r.Through, []string{"wg0"}) || !r.Dropped || r.Note != "" {
			t.Errorf("a tunnel default read as %+v (%v)", r, err)
		}
	})

	t.Run("a tunnel route of main's beside an uplink", func(t *testing.T) {
		t.Parallel()

		exit := egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true, Tunnels: []string{"wg0"}}
		f := &fakeBridgeHost{}
		h := bridgeHarness(t, func() (egress.MainExit, error) { return exit, nil }, f)

		if err := h.p.ensureBridgeExit(t.Context()); !errors.Is(err, errBridgesNotRouted) {
			t.Fatalf("a tunnel route beside an uplink answered %v, want said", err)
		}

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || !strings.Contains(r.Note, "routes a network by wg0") || !r.Dropped {
			t.Errorf("a tunnel route beside an uplink read as %+v (%v)", r, err)
		}
	})

	t.Run("a bridge's network unread", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
			if name == "br0" {
				return netip.Prefix{}, errors.New("no address on br0")
			}

			return netip.MustParsePrefix("172.31.1.1/24"), nil
		}

		r, err := h.p.CheckBridgeExit(t.Context())
		if _, read := r.Routed["br0"]; err != nil || !r.Dropped || read || !r.Routed["br1"].Routed ||
			r.NetworksErr == nil || !strings.Contains(r.NetworksErr.Error(), "no address on br0") {
			t.Errorf("a bridge unread read as %+v (%v)", r, err)
		}
	})
}

// A BRIDGE GUEST'S WAY OUT IS KEPT BEFORE ITS TAP JOINS THE BRIDGE (GHSA-7m25): the exit table is
// written, by its staged script, ahead of the tap's `master`, so no frame of the guest's is forwarded
// before it.
func TestABridgeGuestsWayOutIsKeptBeforeItJoinsTheBridge(t *testing.T) {
	t.Parallel()

	f := &fakeBridgeHost{}
	h := bridgeHarness(t, uplinkExit, f)

	launchListed(t, h, nil)

	exit, master := -1, -1

	for i, c := range h.commands() {
		switch {
		case c.bin == nftBinary && slices.Contains(c.args, "-f") && exit < 0 &&
			strings.Contains(c.args[slices.Index(c.args, "-f")+1], ".billet-bridge-exit-"):
			exit = i
		case c.bin == ipBinary && slices.Contains(c.args, "master"):
			master = i
		}
	}

	if exit < 0 || master < 0 || exit > master {
		t.Errorf("the exit table was written at command %d and the tap joined its bridge at %d", exit, master)
	}
}

// WHAT BECAME OF A GUEST BRIDGE'S WAY OUT IS SAID ONCE UNTIL IT CHANGES, AND ITS FIRST OUTCOME IS SAID
// (GHSA-7m25): a sweep, a launch and a change of the host's networks each ask it, and the log carries each
// change, never each ask.
func TestAGuestBridgesWayOutIsSaidOnceUntilItChanges(t *testing.T) {
	t.Parallel()

	f := &fakeBridgeHost{}
	h := bridgeHarness(t, uplinkExit, f)

	var (
		mu  sync.Mutex
		out bytes.Buffer
	)

	h.p.log = slog.New(slog.NewTextHandler(writerFunc(func(b []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()

		return out.Write(b)
	}), nil))

	said := func() string {
		mu.Lock()
		defer mu.Unlock()

		return out.String()
	}

	h.p.keepBridgeExit(t.Context())
	h.p.keepBridgeExit(t.Context())

	if n := strings.Count(said(), "never leave by a device that is not Ethernet"); n != 1 {
		t.Errorf("two keeps that went well said so %d times:\n%s", n, said())
	}

	f.mu.Lock()
	f.readErr = errors.New("netlink is busy")
	f.mu.Unlock()

	h.p.keepBridgeExit(t.Context())
	h.p.keepBridgeExit(t.Context())

	if n := strings.Count(said(), "netlink is busy"); n != 1 {
		t.Errorf("two keeps that failed alike said so %d times:\n%s", n, said())
	}
}

// writerFunc is an io.Writer of a function.
type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(b []byte) (int, error) { return w(b) }

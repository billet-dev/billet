package firecracker

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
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
}

func (f *fakeBridgeHost) read(bridges map[string]netip.Prefix) (egress.BridgeRules, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, maps.Clone(bridges))
	out := egress.BridgeRules{Bridges: map[string]egress.BridgeRoute{}, Owned: map[string]egress.BridgeRoute{}}

	for bridge, r := range f.billets {
		if r.Lookup || r.Unreachable {
			out.Owned[bridge] = r
		}
	}

	for bridge := range bridges {
		r := f.billets[bridge]
		r.Blocked = f.ahead[bridge]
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
	}

	return nil
}

// answer lists the exit table as its last script wrote it, or with no rule.
func (f *fakeBridgeHost) answer(bin string, args []string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()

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

// wantScript is the exit table's script for bridges, as nft is to be asked it.
func wantScript(bridges ...string) string {
	s := "add table inet billet_bridge_exit\nflush table inet billet_bridge_exit\n" +
		"add chain inet billet_bridge_exit forward { type filter hook forward priority filter - 10; policy accept; }\n"

	for _, b := range bridges {
		s += fmt.Sprintf("add rule inet billet_bridge_exit forward iifname %q meta oiftype != ether counter drop\n", b)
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

// A GUEST BRIDGE IS ROUTED BY MAIN OR NOWHERE, AND NEVER LEAVES BY A DEVICE THAT IS NOT ETHERNET, UNLESS
// MAIN ITSELF LEAVES BY ONE (GHSA-7m25): the drop first, written whole and proved, then billet's
// unreachable rule and then its lookup for each bridge not yet routed, an operator's alike serving as
// well; a trusted bridge an operator routes by the host is left to it and billet's rules for it come off;
// on a host whose main default leaves by a tunnel nothing of billet's stays; and a read of main's way out
// that fails changes nothing. None of it refuses anything: what is wrong is said.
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

		// THE RULES READ FOR EACH BRIDGE'S OWN NETWORK, masked.
		if len(f.asked) == 0 || !maps.Equal(f.asked[0], bridgeNets) {
			t.Errorf("the rules were read for %v, want %v", f.asked, bridgeNets)
		}

		// ONCE MORE, THE TABLE WRITTEN AGAIN AND NOTHING ELSE: both read as routed.
		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := bridgeEvents(f); !slices.Equal(got, append(slices.Clone(addBoth), "exit table")) {
			t.Errorf("a second keep did %q", got[len(addBoth):])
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
	})

	t.Run("main's default leaves by a tunnel", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br1": {Lookup: true, Unreachable: true}}}
		h := bridgeHarness(t, tunnel, f)

		err := h.p.ensureBridgeExit(t.Context())
		if !errors.Is(err, errBridgesNotRouted) || !strings.Contains(err.Error(), "leaves by wg0") {
			t.Fatalf("a host whose main leaves by a tunnel answered %v, want said why", err)
		}

		if !f.deleted {
			t.Errorf("the exit table stayed on a host whose only way out is a tunnel:\n%s", f.script)
		}

		if got := f.billets["br1"]; got.Lookup || got.Unreachable {
			t.Errorf("billet's rules stayed on a host whose only way out is a tunnel: %+v", got)
		}
	})

	// WHAT IS NOT A TUNNEL DEFAULT KEEPS THE DROP, AND THE RULES: no default at all, or a tunnel route of
	// main's beside an Ethernet default, which the drop keeps guests out of.
	for name, exit := range map[string]egress.MainExit{
		"no default in main":                        {},
		"a tunnel route of main's beside an uplink": {Devices: []string{"eno2np1"}, Ethernet: true, Covered: true, Tunnels: []string{"wg0"}},
		"a default that refuses":                    {Devices: []string{"eno2np1"}, Ethernet: true, Covered: true, Refusing: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeBridgeHost{}
			h := bridgeHarness(t, func() (egress.MainExit, error) { return exit, nil }, f)

			if err := h.p.ensureBridgeExit(t.Context()); err != nil {
				t.Fatal(err)
			}

			if f.script != wantScript("br0", "br1") || !slices.Equal(bridgeEvents(f), addBoth) {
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

		if got := bridgeEvents(f); len(got) != 0 {
			t.Errorf("an unread way out changed the host: %q", got)
		}
	})

	t.Run("a bridge's network unread", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplinkExit, f, "br0")

		err := h.p.ensureBridgeExit(t.Context())
		if err == nil || !strings.Contains(err.Error(), "no address on br0") {
			t.Fatalf("an unread bridge answered %v, want said", err)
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

		if err := h.p.ensureBridgeExit(t.Context()); err == nil {
			t.Fatal("a drop that does not list answered nothing")
		}

		if got := bridgeEvents(f); !slices.Equal(got, []string{"exit table"}) {
			t.Errorf("rules were changed with the drop not proved: %q", got)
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
		if err != nil || !r.Dropped || r.Tunnel || r.Exit != "" || !r.Routed["br0"].Routed || !r.Routed["br1"].Routed {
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
		if err != nil || r.Dropped || r.DropErr == nil {
			t.Errorf("a drop listed short read as %+v (%v), want could-not-tell", r, err)
		}
	})

	t.Run("a tunnel default", func(t *testing.T) {
		t.Parallel()

		h := bridgeHarness(t, func() (egress.MainExit, error) {
			return egress.MainExit{Devices: []string{"wg0"}, Covered: true}, nil
		}, &fakeBridgeHost{})

		r, err := h.p.CheckBridgeExit(t.Context())
		if err != nil || !r.Tunnel || !slices.Equal(r.Devices, []string{"wg0"}) {
			t.Errorf("a tunnel default read as %+v (%v)", r, err)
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

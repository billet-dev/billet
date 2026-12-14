package firecracker

import (
	"errors"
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

// fakeBridgeHost is a host's guest bridges' rules and exit table as billet's commands leave them: each
// bridge's own rules of billet's, by the `ip rule` commands run, beside an operator's and anything ahead.
type fakeBridgeHost struct {
	mu sync.Mutex
	// script is the exit table's last script, "" before any; deleted says it was taken away.
	script  string
	deleted bool
	// billets is billet's own rules for each bridge, by what `ip rule` was asked.
	billets map[string]egress.BridgeRoute
	// operator says an operator's identical rules route each bridge it names; ahead blocks one.
	operator map[string]bool
	ahead    map[string]string
}

func (f *fakeBridgeHost) read(bridges map[string]netip.Prefix) (egress.BridgeRules, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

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
	case bin == nftBinary && slices.Contains(args, "-f"):
		raw, err := os.ReadFile(args[slices.Index(args, "-f")+1])
		if err != nil {
			return err
		}

		if !strings.Contains(string(raw), "billet_bridge_exit") {
			return nil
		}

		f.script, f.deleted = string(raw), strings.Contains(string(raw), "delete table")
	case bin == nftBinary && len(args) == 5 && args[1] == "list" && args[4] == "billet_bridge_exit":
		if f.script == "" || f.deleted {
			return errors.New("Error: No such file or directory")
		}
	}

	return nil
}

// answer lists the exit table as its last script wrote it.
func (f *fakeBridgeHost) answer(bin string, args []string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	if bin == nftBinary && len(args) == 5 && args[1] == "list" && args[4] == "billet_bridge_exit" {
		return listing(workspacenet.ScriptRules(f.script), bridgeExitTable)
	}

	return nil
}

// bridgeHarness is a provider with a trusted and an untrusted bridge, main's way out exit, and f as
// its host's guest bridges.
func bridgeHarness(t *testing.T, exit func() (egress.MainExit, error), f *fakeBridgeHost) *harness {
	t.Helper()

	if f.billets == nil {
		f.billets = map[string]egress.BridgeRoute{}
	}

	h, _ := egressHarnessIn(t, &egressKernel{}, t.TempDir(), egress.WithMainExit(exit),
		egress.WithBridgeRules(f.read))
	h.p.cfg.UntrustedBridge = "br1"
	h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
		return map[string]netip.Prefix{"br0": netip.MustParsePrefix("172.31.0.1/24"),
			"br1": netip.MustParsePrefix("172.31.1.1/24")}[name], nil
	}

	h.mu.Lock()
	h.refuse, h.answer = f.observe, f.answer
	h.mu.Unlock()

	return h
}

// bridgeRuleRuns is every `ip rule` command run for a guest bridge, in order.
func bridgeRuleRuns(h *harness) []string {
	var out []string

	for _, c := range h.commands() {
		if c.bin == ipBinary && len(c.args) > 1 && c.args[0] == "rule" && slices.Contains(c.args, "iif") {
			out = append(out, strings.Join(c.args, " "))
		}
	}

	return out
}

// A GUEST BRIDGE IS ROUTED BY MAIN OR NOWHERE, AND NEVER LEAVES BY A DEVICE THAT IS NOT ETHERNET, WHERE
// MAIN'S OWN WAY OUT IS ETHERNET (GHSA-7m25): the drop first, proved, then billet's unreachable rule and
// then its lookup for each bridge not yet routed, an operator's alike serving as well; a trusted bridge
// an operator routes by the host is left to it and billet's rules for it come off; on a host whose main
// leaves by a tunnel, nothing of billet's stays; and a read that fails changes nothing. None of it
// refuses anything: what is wrong is said.
func TestAGuestBridgeIsRoutedByMainAndNeverByATunnel(t *testing.T) {
	t.Parallel()

	uplink := func() (egress.MainExit, error) {
		return egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true}, nil
	}
	tunnel := func() (egress.MainExit, error) {
		return egress.MainExit{Devices: []string{"wg0"}, Covered: true}, nil
	}
	unread := func() (egress.MainExit, error) { return egress.MainExit{}, errors.New("netlink is busy") }

	t.Run("both bridges, nothing there", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{}
		h := bridgeHarness(t, uplink, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		for _, want := range []string{`iifname "br0" meta oiftype != ether counter drop`,
			`iifname "br1" meta oiftype != ether counter drop`} {
			if !strings.Contains(f.script, want) {
				t.Errorf("the exit table does not hold %q:\n%s", want, f.script)
			}
		}

		want := []string{
			"rule add priority 101 iif br0 unreachable protocol 177", "rule add priority 100 iif br0 lookup main protocol 177",
			"rule add priority 101 iif br1 unreachable protocol 177", "rule add priority 100 iif br1 lookup main protocol 177",
		}
		if got := bridgeRuleRuns(h); !slices.Equal(got, want) {
			t.Errorf("billet asked %q, want %q", got, want)
		}

		// ONCE MORE, NOTHING ASKED BUT THE TABLE WRITTEN AGAIN: both read as routed.
		before := len(bridgeRuleRuns(h))
		if err := h.p.ensureBridgeExit(t.Context()); err != nil || len(bridgeRuleRuns(h)) != before {
			t.Errorf("a second keep answered %v and asked %q", err, bridgeRuleRuns(h)[before:])
		}
	})

	t.Run("an operator's rules already route them", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{operator: map[string]bool{"br0": true, "br1": true}}
		h := bridgeHarness(t, uplink, f)

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := bridgeRuleRuns(h); len(got) != 0 {
			t.Errorf("billet added rules beside an operator's that route the bridges already: %q", got)
		}

		if !strings.Contains(f.script, `"br1"`) {
			t.Errorf("the drop was not written where an operator's rules route the bridge:\n%s", f.script)
		}
	})

	t.Run("the trusted bridge routed by the host", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br0": {Lookup: true, Unreachable: true}}}
		h := bridgeHarness(t, uplink, f)
		h.p.cfg.BridgeRouting = config.BridgeRoutingHost

		if err := h.p.ensureBridgeExit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if strings.Contains(f.script, `"br0"`) || !strings.Contains(f.script, `"br1"`) {
			t.Errorf("the exit table is not the untrusted bridge's alone:\n%s", f.script)
		}

		got := bridgeRuleRuns(h)
		if want := []string{"rule del priority 101 iif br0 unreachable protocol 177",
			"rule del priority 100 iif br0 lookup main protocol 177"}; len(got) < 2 || !slices.Equal(got[:2], want) {
			t.Errorf("billet's rules for the trusted bridge came off as %q, want %q first", got, want)
		}
	})

	t.Run("main leaves by a tunnel", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br1": {Lookup: true, Unreachable: true}}}
		h := bridgeHarness(t, tunnel, f)

		err := h.p.ensureBridgeExit(t.Context())
		if !errors.Is(err, errBridgesNotRouted) || !strings.Contains(err.Error(), "by wg0") {
			t.Fatalf("a host whose main leaves by a tunnel answered %v, want said why", err)
		}

		if !f.deleted {
			t.Errorf("the exit table stayed on a host whose only way out is a tunnel:\n%s", f.script)
		}

		if got := f.billets["br1"]; got.Lookup || got.Unreachable {
			t.Errorf("billet's rules stayed on a host whose only way out is a tunnel: %+v", got)
		}
	})

	t.Run("main's way out unread", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{billets: map[string]egress.BridgeRoute{"br1": {Lookup: true, Unreachable: true}}}
		h := bridgeHarness(t, unread, f)

		if err := h.p.ensureBridgeExit(t.Context()); err == nil || !strings.Contains(err.Error(), "netlink is busy") {
			t.Fatalf("an unread way out answered %v, want said", err)
		}

		if f.script != "" || len(bridgeRuleRuns(h)) != 0 {
			t.Errorf("an unread way out changed the host: %q, %q", f.script, bridgeRuleRuns(h))
		}
	})

	t.Run("a rule decides ahead", func(t *testing.T) {
		t.Parallel()

		f := &fakeBridgeHost{ahead: map[string]string{"br1": "a policy rule at priority 50 decides what br1 forwards first"}}
		h := bridgeHarness(t, uplink, f)

		err := h.p.ensureBridgeExit(t.Context())
		if !errors.Is(err, errBridgesNotRouted) || !strings.Contains(err.Error(), "priority 50") {
			t.Fatalf("a bridge another rule decides first answered %v, want said", err)
		}

		if !strings.Contains(f.script, `iifname "br1" meta oiftype != ether counter drop`) {
			t.Errorf("the drop is not the guarantee where the rules are not:\n%s", f.script)
		}
	})
}

// A BRIDGE GUEST'S WAY OUT IS KEPT BEFORE ITS TAP JOINS THE BRIDGE (GHSA-7m25): the exit table is
// written ahead of the tap's `master`, so no frame of the guest's is forwarded before it.
func TestABridgeGuestsWayOutIsKeptBeforeItJoinsTheBridge(t *testing.T) {
	t.Parallel()

	f := &fakeBridgeHost{}
	h := bridgeHarness(t, func() (egress.MainExit, error) {
		return egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true}, nil
	}, f)

	launchListed(t, h, nil)

	exit, master := -1, -1

	for i, c := range h.commands() {
		switch {
		case c.bin == nftBinary && slices.Contains(c.args, "-f") && exit < 0 && f.script != "":
			exit = i
		case c.bin == ipBinary && slices.Contains(c.args, "master"):
			master = i
		}
	}

	if exit < 0 || master < 0 || exit > master {
		t.Errorf("the exit table was written at command %d and the tap joined its bridge at %d", exit, master)
	}
}

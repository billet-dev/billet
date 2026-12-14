package host

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// BILLET CHECK SAYS HOW EACH GUEST BRIDGE LEAVES THE HOST, AND WARNS WITHOUT FAILING (GHSA-7m25): routed
// by main and kept off tunnels but main's own default's, which it names when one is not Ethernet; by the
// host's own routing where the operator asks; and WARNING for a bridge with no drop or one that could not
// be listed, one another rule decides first, one not yet routed, what of main's way out a guest is not
// given, or a host that could not be read. None of it is an error, as the node refuses no launch on it.
func TestTheCheckSaysHowEachGuestBridgeLeaves(t *testing.T) {
	t.Parallel()

	routed := egress.BridgeRoute{Routed: true}
	both := []string{"billet0", "billet1"}

	for name, c := range map[string]struct {
		routing   string
		report    firecracker.BridgeExitReport
		err       error
		want      []string
		notWant   []string
		noTrusted bool
	}{
		"both routed": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true, Through: []string{"eno2np1"}, Ethernet: true,
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": routed}},
			want:    []string{"guests on billet0 leave by the main table alone", "guests on billet1 leave by the main table alone"},
			notWant: []string{"WARNING", "own routing", "own way out", "but main's own"},
		},
		"the trusted bridge by the host": {
			routing: config.BridgeRoutingHost,
			report: firecracker.BridgeExitReport{Bridges: []string{"billet1"}, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet1": routed}},
			want:    []string{"guests on billet0 leave by this host's own routing", "guests on billet1 leave by the main table alone"},
			notWant: []string{"WARNING"},
		},
		"no drop": {
			report: firecracker.BridgeExitReport{Bridges: both, Routed: map[string]egress.BridgeRoute{"billet0": routed,
				"billet1": routed}},
			want: []string{"WARNING: no drop keeps guests on billet0"},
		},
		"a rule ahead, said": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true, Routed: map[string]egress.BridgeRoute{
				"billet0": routed, "billet1": {Blocked: "a policy rule at priority 50 decides what billet1 forwards first"}}},
			want: []string{"WARNING: guests on billet1 are not routed by the main table, since a policy rule at priority 50"},
		},
		"not yet routed": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": {}}},
			want: []string{"WARNING: guests on billet1 are not routed by the main table until the node"},
		},
		"main leaves by a tunnel": {
			report: firecracker.BridgeExitReport{Bridges: both, Through: []string{"wg0"}, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": routed}},
			want: []string{"the main table's default route leaves by wg0, this host's own way out, which guests on the " +
				"bridges are let out by too", "guests on billet1 leave by the main table alone, and never by a device " +
				"that is not Ethernet but main's own (wg0)"},
			notWant: []string{"WARNING"},
		},
		"a tunnel route of main's beside an Ethernet default": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true, Through: []string{"eno2np1"}, Ethernet: true,
				Note:   "the main table routes a network by wg0, which guests on the bridges are kept from",
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": routed}},
			want:    []string{"WARNING: the main table routes a network by wg0", "guests on billet1 leave by the main table alone"},
			notWant: []string{"this host's own way out"},
		},
		"the drop unread": {
			report: firecracker.BridgeExitReport{Bridges: both, DropErr: errors.New("nft: Operation not permitted"),
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": routed}},
			want:    []string{"WARNING: whether a drop keeps guests on billet0", "could not be told: nft: Operation not permitted"},
			notWant: []string{"no drop"},
		},
		"a bridge's network unread": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true, NetworksErr: errors.New("no address on billet1"),
				Routed: map[string]egress.BridgeRoute{"billet0": routed}},
			want: []string{"WARNING: how guests on billet1 are routed could not be told (no address on billet1)",
				"guests on billet0 leave by the main table alone"},
		},
		"unread": {
			report: firecracker.BridgeExitReport{Bridges: both}, err: errors.New("netlink is busy"),
			want: []string{"WARNING: whether guests on the bridges", "netlink is busy"}, notWant: []string{"no drop"},
		},
		"no trusted bridge": {
			report: firecracker.BridgeExitReport{Bridges: []string{"billet1"}, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet1": routed}},
			noTrusted: true, notWant: []string{"own routing"}, want: []string{"guests on billet1 leave by the main table alone"},
		},
	} {
		var out bytes.Buffer

		env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
		fc := config.FirecrackerConfig{Bridge: "billet0", UntrustedBridge: "billet1", BridgeRouting: c.routing}
		if c.noTrusted {
			fc.Bridge, fc.BridgeRouting = "", config.BridgeRoutingHost
		}

		sayBridgeExit(env, fc, c.report, c.err)

		for _, want := range c.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: the check said %q, want %q", name, out.String(), want)
			}
		}

		for _, notWant := range c.notWant {
			if strings.Contains(out.String(), notWant) {
				t.Errorf("%s: the check said %q, which holds %q", name, out.String(), notWant)
			}
		}
	}
}

// THE CHECK ASKS THE PROVIDER AND SAYS WHAT IT ANSWERED: checkFirecrackerHost calls CheckBridgeExit and
// then sayBridgeExit, each a statement of its own.
func TestTheCheckAsksForTheGuestBridgesWayOut(t *testing.T) {
	t.Parallel()

	calls := topCalls(t, "preflight.go", "checkFirecrackerHost")
	asked, said := slices.Index(calls, "p.CheckBridgeExit"), slices.Index(calls, "sayBridgeExit")

	if asked < 0 || said < 0 || said < asked {
		t.Errorf("checkFirecrackerHost calls %q, want p.CheckBridgeExit and then sayBridgeExit", calls)
	}
}

// topCalls is the selector call of every statement at the top of fn's body in file, in order, as
// "receiver.Method": a call inside a branch, or commented out, is not one.
func topCalls(t *testing.T, file, fn string) []string {
	t.Helper()

	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range f.Decls {
		decl, ok := d.(*ast.FuncDecl)
		if !ok || decl.Name.Name != fn || decl.Body == nil {
			continue
		}

		var out []string

		for _, stmt := range decl.Body.List {
			var expr ast.Expr

			switch st := stmt.(type) {
			case *ast.ExprStmt:
				expr = st.X
			case *ast.AssignStmt:
				if len(st.Rhs) == 1 {
					expr = st.Rhs[0]
				}
			}

			call, ok := expr.(*ast.CallExpr)
			if !ok {
				continue
			}

			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				if x, ok := fun.X.(*ast.Ident); ok {
					out = append(out, x.Name+"."+fun.Sel.Name)
				}
			case *ast.Ident:
				out = append(out, fun.Name)
			}
		}

		return out
	}

	t.Fatalf("%s is not in %s", fn, file)

	return nil
}

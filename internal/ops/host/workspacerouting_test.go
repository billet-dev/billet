package host

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/netip"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
)

// THE CHECK SAYS HOW A NAMESPACED GUEST LEAVES THIS HOST (#2088), AND FAILS A ROUTING BY MAIN THE NODE
// WOULD NOT CARRY OUT OR THAT WOULD LEAVE ITS GUESTS NO WAY OUT: another rule deciding first, rules that
// cannot be read, a storage network the host reaches by another table, no default in main, or a default by
// a tunnel the host's rules refuse. Billet's rules not yet there, or for another range than this node's,
// are the node's to put in place, said and never fatal; and billet's rules left under a host's routing are
// said.
func TestTheCheckJudgesHowANamespacedGuestLeaves(t *testing.T) {
	t.Parallel()

	pool := netip.MustParsePrefix("10.231.0.0/18")
	proved := egress.RouteRules{Main: true, Unreachable: true, Source: pool}
	elsewhere := egress.RouteRules{Main: true, Unreachable: true, Source: netip.MustParsePrefix("10.240.0.0/18")}
	uplink := egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true}
	storage := netip.MustParseAddr("192.168.1.0")
	unread := errors.New("netlink is busy")

	for name, c := range map[string]struct {
		routing    string
		rules      egress.RouteRules
		rulesErr   error
		exit       egress.MainExit
		exitErr    error
		storage    map[netip.Addr]string
		storageErr error
		tables     []string
		narrowErr  error
		wantErr    string
		wantLine   string
	}{
		"main, in place": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink,
			storage: map[netip.Addr]string{storage: "main"}, wantLine: "route 10.231.0.0/18 by main",
		},
		"main, storage in local": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink,
			storage: map[netip.Addr]string{storage: "local"}, wantLine: "route 10.231.0.0/18 by main",
		},
		"main, not yet in place": {routing: config.WorkspaceRoutingMain, exit: uplink, wantLine: "once the node puts"},
		"main, rules for another range": {
			routing: config.WorkspaceRoutingMain, rules: elsewhere, exit: uplink, wantErr: "a range given before",
		},
		"main, another rule first": {
			routing: config.WorkspaceRoutingMain, rules: egress.RouteRules{Blocked: "a policy rule at priority 50 decides before billet's"},
			exit: uplink, wantErr: "priority 50",
		},
		"main, rules unread": {routing: config.WorkspaceRoutingMain, rulesErr: unread, exit: uplink, wantErr: "netlink is busy"},
		"main, storage by another table": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink,
			storage: map[netip.Addr]string{storage: "52"}, wantErr: "by table 52",
		},
		"main, the narrow view unread": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink,
			storage: map[netip.Addr]string{storage: "main"}, narrowErr: unread, wantErr: "is refused could not be read",
		},
		"main, a route into storage by another table": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink,
			storage: map[netip.Addr]string{storage: "main"}, tables: []string{"table 52"}, wantErr: "table 52 routes into",
		},
		"main, storage unread": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, storageErr: unread,
			wantErr: "storage network could not be read",
		},
		"main, no default": {routing: config.WorkspaceRoutingMain, rules: proved, wantErr: "no default route"},
		"main, by a tunnel": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: egress.MainExit{Devices: []string{"wg0"}, Covered: true},
			wantErr: "leaves by wg0",
		},
		"main, half the space covered": {
			routing: config.WorkspaceRoutingMain, rules: proved,
			exit: egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true}, wantErr: "only part",
		},
		"main, a default that refuses": {
			routing: config.WorkspaceRoutingMain, rules: proved,
			exit:    egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true, Refusing: true},
			wantErr: "refuses",
		},
		"main, public addresses by a tunnel": {
			routing: config.WorkspaceRoutingMain, rules: proved,
			exit: egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true, Covered: true,
				Tunnels: []string{"wg0"}},
			wantErr: "by wg0",
		},
		"main, its exit unread": {
			routing: config.WorkspaceRoutingMain, rules: proved, exitErr: unread, wantErr: "leaves this host could not be read",
		},
		"host, billet's rules left":  {rules: proved, exitErr: unread, wantLine: "still here"},
		"host, billet's lookup left": {rules: egress.RouteRules{Main: true}, wantLine: "still here"},
		"host, billet's unreachable left alone": {
			rules:   egress.RouteRules{Unreachable: true, Source: netip.MustParsePrefix("10.231.0.0/18")},
			wantErr: "answering 10.231.0.0/18 unreachable is here without its lookup",
		},
		"host, nothing": {routing: config.WorkspaceRoutingHost, rulesErr: unread, exitErr: unread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

			err := judgeWorkspaceRouting(env, config.FirecrackerConfig{
				WorkspaceRouting: c.routing, WorkspaceNetwork: pool.String(),
			}, routingReads{
				rules:         func() (egress.RouteRules, error) { return c.rules, c.rulesErr },
				exit:          func() (egress.MainExit, error) { return c.exit, c.exitErr },
				storage:       func() (map[netip.Addr]string, error) { return c.storage, c.storageErr },
				storageTables: func() ([]string, error) { return c.tables, nil },
				narrow:        func() ([]netip.Prefix, error) { return nil, c.narrowErr },
			})

			if c.wantErr == "" && err != nil {
				t.Fatalf("the check failed: %v", err)
			}

			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("the check answered %v, want a failure saying %q", err, c.wantErr)
			}

			switch {
			case c.wantLine != "" && !strings.Contains(out.String(), c.wantLine):
				t.Errorf("the check said %q, want %q", out.String(), c.wantLine)
			case c.wantLine == "" && c.wantErr == "" && out.Len() != 0:
				t.Errorf("the check said %q of a host's routing with nothing of billet's", out.String())
			}
		})
	}
}

// THE FIRECRACKER PREFLIGHT ASKS THE JUDGE (#2088): a helper tested alone proves nothing of a check that
// never calls it.
func TestTheFirecrackerPreflightJudgesTheWorkspaceRouting(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "preflight.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	called := false

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "checkFirecrackerHost" {
			continue
		}

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "judgeWorkspaceRouting" {
					called = true
				}
			}

			return true
		})
	}

	if !called {
		t.Error("checkFirecrackerHost does not call judgeWorkspaceRouting")
	}
}

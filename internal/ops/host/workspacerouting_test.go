package host

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// THE CHECK SAYS HOW A NAMESPACED GUEST LEAVES THIS HOST (#2088), AND FAILS A ROUTING BY MAIN THE NODE
// WOULD NOT CARRY OUT OR THAT WOULD LEAVE ITS GUESTS NO WAY OUT: another rule deciding first, rules that
// cannot be read, no default in main, a default by a tunnel the host's rules refuse, or a strict reverse
// path blind to the mark on main's way out. Billet's rules or the host's mark not yet in place are the
// node's to put there, said and never fatal; and billet's rules left under a host's routing are said.
func TestTheCheckJudgesHowANamespacedGuestLeaves(t *testing.T) {
	t.Parallel()

	proved := egress.RouteRules{Main: true, Unreachable: true}
	uplink := egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true}
	unread := errors.New("netlink is busy")
	loose := map[string]int{"rp_filter": 2}
	strict := map[string]int{"rp_filter": 1}
	strictMarked := map[string]int{"rp_filter": 1, "src_valid_mark": 1}

	for name, c := range map[string]struct {
		routing   string
		rules     egress.RouteRules
		rulesErr  error
		exit      egress.MainExit
		exitErr   error
		sysctl    map[string]int // the uplink's; all's are 0
		sysctlErr error
		marking   int
		markErr   error
		wantErr   string
		wantLine  string
	}{
		"main, in place and marking": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, sysctl: loose, marking: workspacenet.MarkRules,
			wantLine: "mark guests by them",
		},
		"main, in place, not yet marking": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, sysctl: loose,
			wantLine: "mark no guest by them yet",
		},
		"main, in place, the marking unread": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, sysctl: loose, markErr: unread,
			wantLine: "could not be read",
		},
		"main, in place, the mark chain partial": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, sysctl: loose, marking: 1,
			wantLine: "cannot be told",
		},
		"main, not yet in place": {
			routing: config.WorkspaceRoutingMain, exit: uplink, sysctl: loose, wantLine: "once the node puts",
		},
		"main, another rule first": {
			routing: config.WorkspaceRoutingMain, rules: egress.RouteRules{Blocked: "a policy rule at priority 50 decides before billet's"},
			exit: uplink, sysctl: loose, wantErr: "priority 50",
		},
		"main, rules unread": {
			routing: config.WorkspaceRoutingMain, rulesErr: unread, exit: uplink, sysctl: loose, wantErr: "netlink is busy",
		},
		"main, no default": {routing: config.WorkspaceRoutingMain, rules: proved, wantErr: "no default route"},
		"main, by a tunnel": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: egress.MainExit{Devices: []string{"wg0"}},
			wantErr: "leaves by wg0",
		},
		"main, its exit unread": {
			routing: config.WorkspaceRoutingMain, rules: proved, exitErr: unread, wantErr: "could not be read",
		},
		"main, a strict reverse path": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, sysctl: strict, marking: workspacenet.MarkRules,
			wantErr: "src_valid_mark=1",
		},
		"main, a strict reverse path that takes the mark": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, sysctl: strictMarked, marking: workspacenet.MarkRules,
			wantLine: "mark guests by them",
		},
		"main, the reverse path unread": {
			routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, sysctlErr: unread, marking: workspacenet.MarkRules,
			wantErr: "reverse-path filter could not be read",
		},
		"host, billet's rules left":       {rules: proved, exitErr: unread, wantLine: "still here"},
		"host, billet's lookup left":      {rules: egress.RouteRules{Main: true}, wantLine: "still here"},
		"host, billet's unreachable left": {rules: egress.RouteRules{Unreachable: true}, wantLine: "still here"},
		"host, nothing":                   {routing: config.WorkspaceRoutingHost, rulesErr: unread, exitErr: unread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

			err := judgeWorkspaceRouting(env, c.routing, routingReads{
				rules: func() (egress.RouteRules, error) { return c.rules, c.rulesErr },
				exit:  func() (egress.MainExit, error) { return c.exit, c.exitErr },
				sysctl: func(device, name string) (int, error) {
					if c.sysctlErr != nil {
						return 0, c.sysctlErr
					}

					if device == "all" {
						return 0, nil
					}

					if device != "eno2np1" {
						t.Errorf("the check read %s of %q, which is not main's way out", name, device)
					}

					return c.sysctl[name], nil
				},
				marking: func() (int, error) { return c.marking, c.markErr },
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

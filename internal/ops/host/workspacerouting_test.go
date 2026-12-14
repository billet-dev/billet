package host

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
)

// THE CHECK SAYS HOW A NAMESPACED GUEST LEAVES THIS HOST (#2088), AND FAILS A ROUTING BY MAIN THE NODE
// WOULD NOT CARRY OUT OR THAT WOULD LEAVE ITS GUESTS NO WAY OUT: another rule deciding first, rules that
// cannot be read, no default in main, or a default by a tunnel the host's rules refuse. Billet's rules not
// yet there are the node's to add, and its rules left under a host's routing are said, never fatal.
func TestTheCheckJudgesHowANamespacedGuestLeaves(t *testing.T) {
	t.Parallel()

	proved := egress.RouteRules{Main: true, Unreachable: true}
	uplink := egress.MainExit{Devices: []string{"eno2np1"}, Ethernet: true}
	unread := errors.New("netlink is busy")

	for name, c := range map[string]struct {
		routing  string
		rules    egress.RouteRules
		rulesErr error
		exit     egress.MainExit
		exitErr  error
		wantErr  string
		wantLine string
	}{
		"main, in place":         {routing: config.WorkspaceRoutingMain, rules: proved, exit: uplink, wantLine: "are in place"},
		"main, not yet in place": {routing: config.WorkspaceRoutingMain, exit: uplink, wantLine: "once the node puts"},
		"main, another rule first": {
			routing: config.WorkspaceRoutingMain, rules: egress.RouteRules{Blocked: "a policy rule at priority 50 decides before billet's"},
			exit: uplink, wantErr: "priority 50",
		},
		"main, rules unread": {routing: config.WorkspaceRoutingMain, rulesErr: unread, exit: uplink, wantErr: "netlink is busy"},
		"main, no default":   {routing: config.WorkspaceRoutingMain, rules: proved, wantErr: "no default route"},
		"main, by a tunnel": {
			routing: config.WorkspaceRoutingMain, rules: proved,
			exit: egress.MainExit{Devices: []string{"wg0"}}, wantErr: "leaves by wg0",
		},
		"main, its exit unread":     {routing: config.WorkspaceRoutingMain, rules: proved, exitErr: unread, wantErr: "could not be read"},
		"host, billet's rules left": {routing: "", rules: proved, exitErr: unread, wantLine: "still here"},
		"host, nothing":             {routing: config.WorkspaceRoutingHost, rulesErr: unread, exitErr: unread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

			err := judgeWorkspaceRouting(env, c.routing,
				func() (egress.RouteRules, error) { return c.rules, c.rulesErr },
				func() (egress.MainExit, error) { return c.exit, c.exitErr })

			if c.wantErr == "" && err != nil {
				t.Fatalf("the check failed: %v", err)
			}

			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("the check answered %v, want a failure saying %q", err, c.wantErr)
			}

			if c.wantLine == "" && c.wantErr == "" && out.Len() != 0 {
				t.Errorf("the check said %q of a host's routing with nothing of billet's", out.String())
			}

			if !strings.Contains(out.String(), c.wantLine) {
				t.Errorf("the check said %q, want %q", out.String(), c.wantLine)
			}
		})
	}
}

package ws

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api/apiwire"
)

// A STACK IS SAID IN BILLET'S WORDS AND LABELLED THE GUEST'S (#518): every closed state in words of
// billet's own, the services not healthy by name, a failed start's end and its last lines quoted,
// an unknown read by why, and anything outside the sets quoted, never printed bare.
func TestAStackIsSaidInBilletsWords(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		state apiwire.StackState
		want  []string
	}{
		{apiwire.StackState{Read: apiwire.StackRead, State: "healthy", Seconds: 12,
			Services: map[string]string{"db": "healthy"}},
			[]string{"healthy (12s), as its guest reports it"}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "starting", Began: "2026-12-13T20:08:40Z"},
			[]string{"starting since 2026-12-13T20:08:40Z (the guest's clock)"}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "failed", Seconds: 2,
			Services: map[string]string{"db": "healthy", "web": "starting", "api": "unhealthy"},
			Start: &apiwire.StackStart{Result: "exit-code", Exit: "status 1",
				Output: []string{"stack: ERROR: no api/.env", "\x1b[2J"}}},
			[]string{"failed: its start did not bring it up; the workspace runs on (2s)",
				"services not healthy: api unhealthy, web starting",
				"its start command: result exit-code, status 1; its last lines",
				`  | "stack: ERROR: no api/.env"`, `  | "\x1b[2J"`}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "timed_out",
			Start: &apiwire.StackStart{Running: true}},
			[]string{"timed out before every service was healthy", "still running, left running"}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "timed_out",
			Start: &apiwire.StackStart{Stopped: true}},
			[]string{"stopped at its bound"}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "unhealthy", Undeclared: []string{"stray"}},
			[]string{"a service will not be healthy", "containers no service declares: stray"}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "not_started"},
			[]string{"not started"}},
		{apiwire.StackState{Read: apiwire.StackUnknown, Why: apiwire.AgentWhyNodeTooOld},
			[]string{"unknown: its node's billet does not ask a stack's state; an operator upgrades the node"}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "starting", Began: "now\x1b[2J"},
			[]string{`starting since "now\x1b[2J" (the guest's clock)`}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "failed",
			Services: map[string]string{"a\x1bb": "starting\u202e"}, Undeclared: []string{"x\ny"},
			Start: &apiwire.StackStart{Result: "exit\x07", Exit: "status 1\r"}},
			[]string{`services not healthy: "a\x1bb" "starting\u202e"`, `containers no service declares: "x\ny"`,
				`result "exit\a", "status 1\r"`}},
		{apiwire.StackState{Read: apiwire.StackRead, State: "exploded\x1b[2J"},
			[]string{`said "exploded\x1b[2J"`}},
	} {
		lines := describeStack(tc.state)
		got := strings.Join(lines, "\n")

		for _, line := range lines {
			if strings.ContainsAny(line, "\x1b\x07\r\n\u202e") {
				t.Errorf("%+v was said with a raw control in %q", tc.state, line)
			}
		}

		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%+v was said\n%s\nwant it to say %q", tc.state, got, want)
			}
		}

	}
}

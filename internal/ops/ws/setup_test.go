package ws

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api/apiwire"
)

// A SETUP IS SAID IN BILLET'S WORDS AND LABELLED THE GUEST'S (#1588): every closed value in
// words of billet's own, a failure with its reason and its step and that the workspace runs
// on, an unknown read by why, and anything outside the sets quoted, never printed bare.
func TestASetupIsSaidInBilletsWords(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		state apiwire.SetupState
		want  []string
	}{
		{apiwire.SetupState{Read: apiwire.SetupRead, State: "ran", Commit: strings.Repeat("a", 40), Seconds: 42},
			[]string{"ran: its declared stack is healthy", "at commit " + strings.Repeat("a", 40), "42s",
				"as its guest reports it"}},
		{apiwire.SetupState{Read: apiwire.SetupRead, State: "none_declared"},
			[]string{"declares none (.billet/golden.yaml)", "yours or its agent's"}},
		{apiwire.SetupState{Read: apiwire.SetupRead, State: "failed", Reason: "warm_up_failed", Step: "warm_up"},
			[]string{"failed, its warm-up exited other than 0", `at "warm_up"`, "the workspace runs on",
				"guest's journal"}},
		{apiwire.SetupState{Read: apiwire.SetupRead, State: "failed", Reason: "stopped", Step: "warm_up"},
			[]string{"its guest stopped it before it ended", `at "warm_up"`}},
		{apiwire.SetupState{Read: apiwire.SetupRead, State: "failed", Reason: "stack_unhealthy", Step: "postgres"},
			[]string{"a declared service never became healthy", `at "postgres"`}},
		{apiwire.SetupState{Read: apiwire.SetupUnknown, Why: apiwire.AgentWhyNodeTooOld},
			[]string{"unknown: its node's billet does not ask"}},
		{apiwire.SetupState{Read: apiwire.SetupRead, State: "exploded\x1b[2J"},
			[]string{`said "exploded\x1b[2J"`}},
		{apiwire.SetupState{Read: apiwire.SetupRead, State: "failed", Reason: "gremlins"},
			[]string{`for a reason it said as "gremlins"`}},
	} {
		got := describeSetup(tc.state)

		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%+v is said %q, which does not say %q", tc.state, got, w)
			}
		}

		if strings.ContainsRune(got, '\x1b') {
			t.Errorf("%+v is said with a raw escape: %q", tc.state, got)
		}
	}
}

package guest

import (
	"slices"
	"testing"
)

// A SCHEDULED RUN'S MODE IS NAMED ON ITS AGENT'S EVERY START, AND bypassPermissions STARTS WITHOUT
// ITS ONE-TIME DIALOG (#1321): that start alone is given the setting that skips it, which Claude
// Code 2.1.331 honours without displacing the image's managed settings (measured 2026-12-06),
// never another mode, and never a person's own start, which names no mode.
func TestAScheduledRunsModeIsNamedAndBypassSkipsItsDialog(t *testing.T) {
	t.Parallel()

	if skipBypassDialog != `{"skipDangerousModePermissionPrompt":true}` {
		t.Fatalf("bypassPermissions' start is given %s", skipBypassDialog)
	}

	for _, mode := range []string{"auto", "acceptEdits", "bypassPermissions"} {
		for _, resume := range []bool{false, true} {
			c := agentStartConfig{claude: "/usr/local/bin/claude", name: "nightly", conversation: conversation,
				prompt: "Fix the flaky test.", permissionMode: mode, resume: resume}

			argv := c.argv()
			want := []string{"--permission-mode", mode}

			if mode == agentBypassMode {
				want = append(want, "--settings", skipBypassDialog)
			}

			if !slices.Equal(argv[len(argv)-len(want):], want) {
				t.Errorf("%s (resume %t): the agent's command line is %q, want it to end %q", mode, resume, argv, want)
			}

			if mode != agentBypassMode && slices.Contains(argv, "--settings") {
				t.Errorf("%s: the agent's command line %q carries a setting of its own", mode, argv)
			}
		}
	}

	plain := agentStartConfig{claude: "/usr/local/bin/claude", name: "w", conversation: conversation}
	if argv := plain.argv(); slices.Contains(argv, "--permission-mode") || slices.Contains(argv, "--settings") {
		t.Errorf("a person's own start is %q, want no mode and no setting", argv)
	}
}

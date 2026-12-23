//go:build linux

package e2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A REAL TEST'S CLEANUP WAITS OUT A BUSY IMAGE, takes one already gone for removed, and
// returns every other refusal: a killed client's watch once left a golden behind a run that passed.
func TestACleanupWaitsOutABusyImageAndSaysWhatItLeaves(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		exits []string // each command's exit status in turn, the last one repeated
		calls int      // how many commands are run, 0 where the bound decides
		left  string   // what the error says, "" for none
	}{
		"removed":              {exits: []string{"0"}, calls: 1},
		"already gone":         {exits: []string{"2"}, calls: 1},
		"busy, then removed":   {exits: []string{"16", "16", "0"}, calls: 3},
		"busy, then gone":      {exits: []string{"16", "2"}, calls: 2},
		"busy to the end":      {exits: []string{"16"}, left: "exit status 16 (it said why)"},
		"refused":              {exits: []string{"39"}, calls: 1, left: "exit status 39 (it said why)"},
		"busy, then a refusal": {exits: []string{"16", "1"}, calls: 2, left: "exit status 1 (it said why)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// ONLY THE CASE THAT NEVER ENDS MEETS ITS BOUND; the rest are given far more than they take.
			within := time.Minute
			if tc.calls == 0 {
				within = 300 * time.Millisecond
			}

			calls := 0
			err := doneOrGone(t.Context(), within, time.Millisecond, func(context.Context) ([]byte, error) {
				status := tc.exits[min(calls, len(tc.exits)-1)]
				calls++

				// ON THE TEST'S OWN CONTEXT, so the bound ends the asking and never the command.
				return exec.CommandContext(t.Context(), "sh", "-c", "echo it said why; exit "+status).CombinedOutput()
			})

			if tc.left == "" && err != nil || tc.left != "" && (err == nil || !strings.Contains(err.Error(), tc.left)) {
				t.Errorf("the cleanup answered %v, want %q", err, tc.left)
			}

			if tc.calls != 0 && calls != tc.calls || tc.calls == 0 && calls < 2 {
				t.Errorf("the cleanup asked %d times, want %d", calls, tc.calls)
			}
		})
	}
}

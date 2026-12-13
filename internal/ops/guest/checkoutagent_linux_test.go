package guest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// THE CHECKOUT SERVICE'S AGENT SETTLES BY ITS ATTEMPT AND NAMES WHAT IT ENDS (#1463, #1508): built as
// checkout serve builds it, its end reads the attempt through the settle, so one whose end its
// attempt recorded is no agent and is named nowhere; and an agent that runs is named to the settle's
// note as it is signalled and, once its unit's cgroup drained, by the attempt recorded then.
func TestTheCheckoutsAgentNamesWhatItEnds(t *testing.T) {
	t.Parallel()

	for name, recorded := range map[string]bool{"an agent that runs": false, "its end recorded": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			run := t.TempDir()
			roots := func(os.FileInfo) bool { return true }
			c := agentServeConfig{attempt: filepath.Join(run, "agent-attempt"), state: filepath.Join(run, "agent"),
				rootOnly: roots}

			if err := os.MkdirAll(c.state, 0o700); err != nil {
				t.Fatal(err)
			}

			a := started(t, c)
			if recorded {
				if err := writeAgentExit(c.state, agentExit{Attempt: a.id}); err != nil {
					t.Fatal(err)
				}
			}

			// THE UNIT'S CGROUP, populated, which the fake systemctl's kill drains.
			cgroups := t.TempDir()
			events := filepath.Join(cgroups, defaultAgentUnit, "cgroup.events")

			if err := os.MkdirAll(filepath.Dir(events), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(events, []byte("populated 1\nfrozen 0\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			systemctl := filepath.Join(t.TempDir(), "systemctl")
			script := "#!/bin/sh\n[ \"$1\" = kill ] && printf 'populated 0\\nfrozen 0\\n' >'" + events + "'\nexit 0\n"

			if err := forkSafeWriteFile(systemctl, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			settle := agentSettle{attempt: c.attempt, state: c.state, ticket: filepath.Join(run, "agent-restart"),
				note: filepath.Join(run, "agent-settle-ended"), rootOnly: roots,
				unitState: func(context.Context) (string, error) { return unitActive, nil }}

			agent := checkoutAgent(settle, systemctl, defaultAgentUnit, "", t.TempDir())
			agent.CgroupRoot, agent.Marker = cgroups, filepath.Join(run, "agent-settled")

			if err := agent.End(t.Context()); err != nil {
				t.Fatalf("End: %v", err)
			}

			note, ok := settleNoteOf(settle.note, roots)

			switch {
			case recorded && ok:
				t.Errorf("an agent whose end its attempt recorded was named ended: %+v", note)
			case !recorded && (!ok || note.Attempt != a.id):
				t.Errorf("the settle's note is %+v (%t), want it to name %s once its cgroup drained", note, ok, a.id)
			}
		})
	}
}

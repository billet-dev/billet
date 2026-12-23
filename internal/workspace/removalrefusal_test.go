package workspace

import (
	"strings"
	"testing"
)

// EVERY REFUSAL OF A REMOVAL SAYS WHY AND THE WAY PAST IT (#1039, #1182), and one that ended the
// workspace's agent says what became of it; a word outside the set says nothing.
func TestEveryRefusedRemovalSaysWhyAndTheWayPastIt(t *testing.T) {
	t.Parallel()

	said := map[string]RemovalRefusal{}

	for _, r := range RemovalRefusals() {
		words := r.Describe()
		if !strings.HasPrefix(words, "removal refused: ") || !strings.Contains(words, "discard") {
			t.Errorf("%s says %q, want why and that discard goes past it", r, words)
		}

		if ended := strings.Contains(words, "its coding agent, ended for the removal"); ended !=
			strings.Contains(string(r), "_agent_") {
			t.Errorf("%s says %q of its agent", r, words)
		}

		if ofHome := strings.HasPrefix(string(r), "home_"); ofHome != strings.Contains(words, "your home") {
			t.Errorf("%s says %q of its owner's home", r, words)
		}

		if other, twice := said[words]; twice {
			t.Errorf("%s and %s say the same: %q", r, other, words)
		}

		said[words] = r
	}

	for _, r := range []RemovalRefusal{"", "home", "no_agent_restarted", "not_running_agent_restarted"} {
		if got := r.Describe(); got != "" {
			t.Errorf("%q says %q, want nothing", r, got)
		}
	}
}

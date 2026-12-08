package ws

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A RECOVERED WORKSPACE SAYS SO, AND ONE RECOVERED FROM THE BASE GOLDEN SAYS ITS SETUP WAS NOT RUN
// AND ITS STACK NOT STARTED (#1688), so its owner is never left guessing why; one never recovered
// says neither, and one from the base golden alone still says it runs its setup.
func TestARecoveredWorkspaceSaysItsSetupWasNotRun(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		ws          apiwire.WorkspaceResponse
		want, never []string
	}{
		"recovered from the base golden": {
			ws:    apiwire.WorkspaceResponse{ID: "w", Name: "n", Repository: "acme/web", GoldenBase: true, RecoveredAt: "2026-12-08T12:00:00Z"},
			want:  []string{"recovered:   at 2026-12-08T12:00:00Z, onto its old checkout", "its setup was not run and its stack was not started"},
			never: []string{"runs its setup"},
		},
		"recovered from its repository's golden": {
			ws:    apiwire.WorkspaceResponse{ID: "w", Name: "n", Repository: "acme/web", RecoveredAt: "2026-12-08T12:00:00Z"},
			want:  []string{"recovered:   at 2026-12-08T12:00:00Z"},
			never: []string{"setup was not run"},
		},
		"recovered from the base golden before its first clone ran": {
			ws: apiwire.WorkspaceResponse{ID: "w", Name: "n", Repository: "acme/web", GoldenBase: true, Clone: "pending",
				RecoveredAt: "2026-12-08T12:00:00Z"},
			want:  []string{"recovered:", "runs its setup"},
			never: []string{"setup was not run"},
		},
		"from the base golden, never recovered": {
			ws:    apiwire.WorkspaceResponse{ID: "w", Name: "n", Repository: "acme/web", GoldenBase: true},
			want:  []string{"runs its setup"},
			never: []string{"recovered:", "setup was not run"},
		},
	} {
		var out bytes.Buffer

		if err := printWorkspace(&out, c.ws, false); err != nil {
			t.Fatalf("%s: printWorkspace: %v", name, err)
		}

		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%s: show printed\n%s\nwant %q in it", name, out.String(), w)
			}
		}

		for _, n := range c.never {
			if strings.Contains(out.String(), n) {
				t.Errorf("%s: show printed\n%s\nwant no %q in it", name, out.String(), n)
			}
		}
	}
}

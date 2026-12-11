package deploy_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
)

// A GUEST-DISKS RULE IS JUDGED BY ITS RULE LINES, NEVER ITS COMMENTS: an installed rule whose
// comments and blank lines differ from the shipped one, as a release that only rewords a
// comment leaves every host until it is converged (#1844), still holds, so a comment edit asks
// no converge before untrusted work is placed again; one rule line changed, dropped, added or
// moved still differs. Measured with the shipped rules themselves.
func TestAGuestDisksRuleIsJudgedByItsRuleLinesAlone(t *testing.T) {
	t.Parallel()

	for _, file := range deploy.GuestDisksRuleFiles() {
		lines := deploy.GuestDisksRuleLines(file.Shipped)
		if len(lines) < 2 {
			t.Fatalf("%s has %d rule lines; the cases below need two", file.Name, len(lines))
		}

		first, second := lines[0], lines[1]

		for _, c := range []struct {
			name      string
			installed string
			holds     bool
		}{
			{"as shipped", file.Shipped, true},
			{"its comments reworded", strings.ReplaceAll(file.Shipped, "# ", "# reworded: "), true},
			{"a comment added and blank lines doubled",
				"# a note a release added\n" + strings.ReplaceAll(file.Shipped, "\n\n", "\n\n\n"), true},
			{"its comments and blank lines removed", strings.Join(lines, "\n") + "\n", true},
			{"a rule line changed", strings.Replace(file.Shipped, first, first+`, ENV{X}="1"`, 1), false},
			{"a rule line dropped", strings.Replace(file.Shipped, first+"\n", "", 1), false},
			{"a rule line added", file.Shipped + `KERNEL=="sdz", GOTO="billet_guest_disks_end"` + "\n", false},
			{"two rule lines swapped", strings.Replace(strings.Replace(strings.Replace(file.Shipped,
				first, "\x00first", 1), second, first, 1), "\x00first", second, 1), false},
		} {
			dir := t.TempDir()
			installed := filepath.Join(dir, file.Name)

			if err := os.WriteFile(installed, []byte(c.installed), 0o644); err != nil {
				t.Fatal(err)
			}

			read, differences, err := deploy.JudgeGuestDisksRule(deploy.GuestDisksRuleFile{
				Name: file.Name, Shipped: file.Shipped, Search: []string{installed},
			})
			if err != nil || read != installed {
				t.Fatalf("%s %s: judged %q with %v", file.Name, c.name, read, err)
			}

			if holds := len(differences) == 0; holds != c.holds {
				t.Errorf("%s %s: holds %v (%v), want %v", file.Name, c.name, holds, differences, c.holds)
			}
		}
	}
}

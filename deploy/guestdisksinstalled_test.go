package deploy_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
)

// THE RULE UDEV READS IS JUDGED WHOLE AGAINST THE SHIPPED ONE (#1719): the first of the paths
// that exists decides; a line missing or edited is named by its first clause; a comment is
// not a line; a mask lacks every line; none installed lacks every line; a file that could not
// be read is an error, never a verdict.
func TestTheInstalledGuestDisksRuleIsJudgedWhole(t *testing.T) {
	t.Parallel()

	shipped := deploy.GuestDisksRuleLines(deploy.GuestDisksRules)
	if len(shipped) < 5 {
		t.Fatalf("the shipped rule has %d deciding lines", len(shipped))
	}

	dir := t.TempDir()
	at := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}

		return path
	}
	whole := at("whole", deploy.GuestDisksRules)
	reordered := at("reordered", strings.Join(append([]string{"# a comment of the operator's"},
		append(shipped[1:], shipped[0])...), "\n")+"\n")
	older := at("older", strings.Replace(deploy.GuestDisksRules, `KERNEL=="rbd*"`, `KERNEL=="rbdx*"`, 1))
	masked := filepath.Join(dir, "masked")
	if err := os.Symlink(os.DevNull, masked); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "unreadable")
	if err := os.Mkdir(unreadable, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")

	for name, tc := range map[string]struct {
		paths   []string
		path    string
		lacks   int
		names   string
		errored bool
	}{
		"the shipped rule":           {[]string{missing, whole}, whole, 0, "", false},
		"its lines in another order": {[]string{reordered}, reordered, 0, "", false},
		"an earlier older one":       {[]string{older, whole}, older, 1, `KERNEL=="rbd*"`, false},
		"a mask":                     {[]string{masked, whole}, masked, len(shipped), `KERNEL=="rbd*"`, false},
		"none installed":             {[]string{missing}, "", len(shipped), `KERNEL=="nvme*"`, false},
		"a file that cannot be read": {[]string{unreadable, whole}, unreadable, 0, "", true},
	} {
		path, lacks, err := deploy.GuestDisksRuleInstalled(tc.paths)
		if path != tc.path || len(lacks) != tc.lacks || (err != nil) != tc.errored {
			t.Errorf("%s: answered %q, %d lacking (%v), %v; want %q, %d, error %v",
				name, path, len(lacks), lacks, err, tc.path, tc.lacks, tc.errored)
		}
		if tc.names != "" && !strings.Contains(strings.Join(lacks, ";"), tc.names) {
			t.Errorf("%s: the lines it lacks %v do not name %s", name, lacks, tc.names)
		}
	}
}

// THE SEARCH IS WHERE THE PACKAGE AND THE ROLE INSTALL THE RULE, in udev's order.
func TestTheGuestDisksRuleSearchIsUdevsOrder(t *testing.T) {
	t.Parallel()

	want := []string{deploy.GuestDisksRulesRolePath, "/run/udev/rules.d/59-billet-guest-disks.rules",
		deploy.GuestDisksRulesPath}
	if strings.Join(deploy.GuestDisksRuleSearch, " ") != strings.Join(want, " ") {
		t.Fatalf("the search is %v, want %v", deploy.GuestDisksRuleSearch, want)
	}
}

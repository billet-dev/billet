package deploy_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
)

// THE RULE UDEV READS IS JUDGED AGAINST THE SHIPPED ONE, WHOLE AND IN ORDER (#1719): the first
// name of the search that exists decides, a dangling link included, which udev's own listing
// takes for the file; a line missing, added or moved is a difference, named; a comment is not
// a line; a mask lacks every line; none installed lacks every line; a file that could not be
// read is an error, never a verdict.
func TestTheInstalledGuestDisksRuleIsJudgedWholeAndInOrder(t *testing.T) {
	t.Parallel()

	shipped := deploy.GuestDisksRuleLines(deploy.GuestDisksRules)
	if len(shipped) < 6 {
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
	commented := at("commented", "# a comment of the operator's\n"+deploy.GuestDisksRules)
	reordered := at("reordered", strings.Join(append(append([]string{}, shipped[1:]...), shipped[0]), "\n")+"\n")
	older := at("older", strings.Replace(deploy.GuestDisksRules, `KERNEL=="rbd*"`, `KERNEL=="rbdx*"`, 1))
	prepended := at("prepended", "KERNEL==\"rbd*\", GOTO=\"billet_guest_disks_end\"\n"+deploy.GuestDisksRules)
	masked := filepath.Join(dir, "masked")
	if err := os.Symlink(os.DevNull, masked); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(dir, "directory")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	unreadable := at("unreadable", deploy.GuestDisksRules)
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")

	for name, tc := range map[string]struct {
		search  []string
		path    string
		holds   bool
		names   string
		errored bool
	}{
		"the shipped rule":             {[]string{missing, whole}, whole, true, "", false},
		"a comment added":              {[]string{commented}, commented, true, "", false},
		"its lines in another order":   {[]string{reordered}, reordered, false, "out of the shipped order", false},
		"an earlier older one":         {[]string{older, whole}, older, false, `missing KERNEL=="rbd*"`, false},
		"a line added before the rest": {[]string{prepended}, prepended, false, `adds KERNEL=="rbd*"`, false},
		"a mask":                       {[]string{masked, whole}, masked, false, `missing KERNEL=="rbd*"`, false},
		"a dangling link shadows":      {[]string{dangling, whole}, dangling, false, `missing KERNEL=="rbd*"`, false},
		"none installed":               {[]string{missing}, "", false, `missing KERNEL=="nvme*"`, false},
		"a directory at the name":      {[]string{directory, whole}, directory, false, `missing KERNEL=="rbd*"`, false},
		"a file that cannot be read":   {[]string{unreadable, whole}, unreadable, false, "", true},
	} {
		if name == "a file that cannot be read" && os.Geteuid() == 0 {
			continue
		}
		path, differences, err := deploy.JudgeGuestDisksRule(deploy.GuestDisksRuleFile{
			Name: "59", Shipped: deploy.GuestDisksRules, Search: tc.search,
		})
		holds := err == nil && path != "" && len(differences) == 0
		if path != tc.path || holds != tc.holds || (err != nil) != tc.errored {
			t.Errorf("%s: answered %q, %v, %v; want %q, holds %v, error %v",
				name, path, differences, err, tc.path, tc.holds, tc.errored)
		}
		if tc.names != "" && !strings.Contains(strings.Join(differences, ";"), tc.names) {
			t.Errorf("%s: the differences %v do not name %s", name, differences, tc.names)
		}
	}
}

// THE FILES JUDGED ARE BOTH SHIPPED RULES, EACH WHERE UDEV READS IT, in udev's order across
// its four rules directories (read from udevadm and systemd-udevd 255 and 259, 2026-12-08),
// and each call's slices are its own.
func TestTheGuestDisksRuleFilesAreBothShippedRulesInUdevsOrder(t *testing.T) {
	t.Parallel()

	files := deploy.GuestDisksRuleFiles()
	if len(files) != 2 || files[0].Shipped != deploy.GuestDisksRules || files[1].Shipped != deploy.GuestDisksDMRules {
		t.Fatalf("the files judged are %v", files)
	}
	for i, installed := range []string{deploy.GuestDisksRulesPath, deploy.GuestDisksDMRulesPath} {
		name := filepath.Base(installed)
		want := []string{"/etc/udev/rules.d/" + name, "/run/udev/rules.d/" + name,
			"/usr/local/lib/udev/rules.d/" + name, "/usr/lib/udev/rules.d/" + name}
		if !slices.Equal(files[i].Search, want) {
			t.Errorf("%s is searched for at %v, want %v", name, files[i].Search, want)
		}
	}
	if !slices.Contains(files[0].Search, deploy.GuestDisksRulesRolePath) ||
		!slices.Contains(files[1].Search, deploy.GuestDisksDMRulesRolePath) {
		t.Error("the search misses where the role renders the rules")
	}

	files[0].Search[0] = "changed"
	if deploy.GuestDisksRuleFiles()[0].Search[0] == "changed" || deploy.GuestDisksRuleSearch()[0] == "changed" {
		t.Error("one caller's change to the search reached another's")
	}
}

// THE REMEDY NAMES WHAT PUTS RIGHT THE FILE UDEV READ: the package cannot replace the role's
// copy in /etc, and nothing of billet's writes /run's or /usr/local/lib's.
func TestTheGuestDisksRemedyNamesWhatPutsTheFileRight(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]string{
		"":                                       "install this release's package",
		"/etc/udev/rules.d/59-x.rules":           "converge the host role, which rewrites it",
		"/run/udev/rules.d/59-x.rules":           "remove it",
		"/usr/local/lib/udev/rules.d/59-x.rules": "remove it",
		"/usr/lib/udev/rules.d/59-x.rules":       "install this release's package",
	} {
		if got := deploy.GuestDisksRemedy(path); !strings.Contains(got, want) {
			t.Errorf("the remedy for %q is %q, want %q", path, got, want)
		}
	}
}

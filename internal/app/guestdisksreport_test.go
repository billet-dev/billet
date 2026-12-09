package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/config"
)

// A NODE SAYS AT EACH REGISTRATION WHAT IT FOUND OF ITS GUEST-DISKS RULES (#1761): holds for the
// shipped rules, absent for one installed nowhere, differs for one that is not this billet's,
// unread for one it could not read (never holds), and a node that is not Firecracker's says the
// rules are not its to judge.
func TestANodeSaysWhatItFoundOfItsGuestDisksRules(t *testing.T) {
	t.Parallel()

	whole, dmAbsent, differs, unreadable := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	lines := deploy.GuestDisksRuleLines(deploy.GuestDisksRules)
	edited := strings.Replace(deploy.GuestDisksRules, lines[len(lines)-1], "", 1)
	if edited == deploy.GuestDisksRules {
		t.Fatal("removing the 59 rule's last line changed nothing, so the differs case would hold")
	}
	for dir, body := range map[string]string{
		whole: deploy.GuestDisksRules, dmAbsent: deploy.GuestDisksRules, differs: edited,
		unreadable: deploy.GuestDisksRules,
	} {
		if err := os.WriteFile(filepath.Join(dir, "59-billet-guest-disks.rules"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{whole, differs} {
		if err := os.WriteFile(filepath.Join(dir, "12-billet-guest-disks-dm.rules"),
			[]byte(deploy.GuestDisksDMRules), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// UNREADABLE, NOT ABSENT: a file its mode keeps from this test's user.
	if err := os.WriteFile(filepath.Join(unreadable, "12-billet-guest-disks-dm.rules"),
		[]byte(deploy.GuestDisksDMRules), 0o000); err != nil {
		t.Fatal(err)
	}

	firecracker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}
	unread := config.GuestDisksUnread
	if os.Geteuid() == 0 {
		unread = config.GuestDisksHolds
	}

	for name, tc := range map[string]struct {
		cfg  *config.Config
		dir  string
		want config.GuestDisks
	}{
		"the shipped rules":     {firecracker, whole, config.GuestDisksHolds},
		"the 12 rule nowhere":   {firecracker, dmAbsent, config.GuestDisksAbsent},
		"a line of the 59 gone": {firecracker, differs, config.GuestDisksDiffers},
		"a rule unread":         {firecracker, unreadable, unread},
		"a docker node": {
			&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}, differs,
			config.GuestDisksNotApplicable,
		},
		"an ec2 node": {
			&config.Config{Node: &config.NodeConfig{Provider: config.ProviderEC2}}, differs,
			config.GuestDisksNotApplicable,
		},
		"no node at all": {&config.Config{}, differs, config.GuestDisksNotApplicable},
	} {
		if got := NodeGuestDisks(tc.cfg, guestDisksFiles(tc.dir)); got != tc.want {
			t.Errorf("%s: the node says %q, want %q", name, got, tc.want)
		}
	}
}

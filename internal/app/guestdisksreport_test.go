package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/config"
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

	// THE FIRST RULE THAT IS NOT THIS BILLET'S DECIDES, in udev's order (the 59 rule, then the 12): a 59
	// that differs beside a 12 that cannot be read says differs, and a 59 that cannot be read beside a 12
	// installed nowhere says unread.
	if os.Geteuid() != 0 {
		differsFirst, unreadFirst := t.TempDir(), t.TempDir()
		for _, w := range []struct {
			dir, name, body string
			unreadable      bool
		}{
			{differsFirst, "59-billet-guest-disks.rules", edited, false},
			{differsFirst, "12-billet-guest-disks-dm.rules", deploy.GuestDisksDMRules, true},
			{unreadFirst, "59-billet-guest-disks.rules", deploy.GuestDisksRules, true},
		} {
			path := filepath.Join(w.dir, w.name)
			if err := os.WriteFile(path, []byte(w.body), 0o644); err != nil {
				t.Fatal(err)
			}
			// UNREADABLE BY ITS MODE, set after the write so no write chooses a mode at run time.
			if w.unreadable {
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := NodeGuestDisks(firecracker, guestDisksFiles(differsFirst)); got != config.GuestDisksDiffers {
			t.Errorf("a 59 rule that differs beside a 12 unread says %q, want differs", got)
		}
		if got := NodeGuestDisks(firecracker, guestDisksFiles(unreadFirst)); got != config.GuestDisksUnread {
			t.Errorf("a 59 rule unread beside a 12 installed nowhere says %q, want unread", got)
		}
	}
}

// ONLY A FIRECRACKER NODE JUDGES ITS GUEST-DISKS RULES FOR ITS REGISTRATIONS, AND ITS ASSEMBLY USES THAT
// READER (#1761): any other hands guests no host block device, and saying not_applicable would cost it
// a second registration at every start for a word nothing reads.
func TestOnlyAFirecrackerNodeJudgesItsGuestDisksForItsRegistrations(t *testing.T) {
	t.Parallel()

	for _, provider := range []config.ProviderKind{
		config.ProviderDocker, config.ProviderTart, config.ProviderEC2, config.ProviderCodeBuild,
	} {
		if nodeGuestDisksReader(&config.Config{Node: &config.NodeConfig{Provider: provider}}) != nil {
			t.Errorf("a %s node judges guest-disks rules", provider)
		}
	}
	if nodeGuestDisksReader(&config.Config{}) != nil {
		t.Error("a config with no node judges guest-disks rules")
	}

	read := nodeGuestDisksReader(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}})
	if read == nil {
		t.Fatal("a Firecracker node judges nothing")
	}
	if got := read(); !got.Valid() || got == config.GuestDisksNotApplicable {
		t.Errorf("a Firecracker node's reader says %q, want one of its host's states", got)
	}

	// USED, NOT ONLY WRITTEN: the node's loop is given this reader, and no other.
	source, err := os.ReadFile("node.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(source), "ReadGuestDisks: nodeGuestDisksReader(cfg),") != 1 ||
		strings.Count(string(source), "ReadGuestDisks:") != 1 {
		t.Error("the node's loop is not given nodeGuestDisksReader(cfg) as its one ReadGuestDisks")
	}
}

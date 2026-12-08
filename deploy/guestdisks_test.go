package deploy_test

import (
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
)

// THE ROLE RENDERS THE PACKAGE'S GUEST-DISKS RULES BYTE FOR BYTE (#1719), so a host converged by
// the role and one that installed the package hold the same rules; a template carries no Jinja
// delimiter, or its render would differ from its source.
func TestTheRoleRendersThePackagedGuestDisksRules(t *testing.T) {
	t.Parallel()

	tasks, err := os.ReadFile("../ansible_collections/junioryono/billet/roles/host/tasks/guest-disks.yml")
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range []struct{ template, dest, want string }{
		{"guest-disks.rules.j2", deploy.GuestDisksRulesRolePath, deploy.GuestDisksRules},
		{"guest-disks-dm.rules.j2", deploy.GuestDisksDMRulesRolePath, deploy.GuestDisksDMRules},
	} {
		role, err := os.ReadFile("../ansible_collections/junioryono/billet/roles/host/templates/" + r.template)
		if err != nil {
			t.Fatal(err)
		}

		if string(role) != r.want {
			t.Errorf("the role's %s differs from the package's rule", r.template)
		}

		for _, delimiter := range []string{"{{", "{%", "{#"} {
			if strings.Contains(string(role), delimiter) {
				t.Errorf("the role's %s carries the Jinja delimiter %q", r.template, delimiter)
			}
		}

		if !strings.Contains(string(tasks), "src: "+r.template+", dest: "+r.dest) {
			t.Errorf("the role does not render %s at %s", r.template, r.dest)
		}
	}
}

// THE PACKAGE INSTALLS THE RULES WHERE UDEV READS THEM, EACH BEFORE THE RULES THAT PROBE (#1719):
// 59 after lvm2's 55-dm.rules (Debian's name for the rules that name a device-mapper device) and
// before 60-persistent-storage*.rules; 12 after lvm2's own 10-dm.rules and before its
// 13-dm-disk.rules, where a layout with those names runs blkid.
func TestThePackageInstallsTheGuestDisksRules(t *testing.T) {
	t.Parallel()

	release, err := os.ReadFile("../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range []struct{ src, dst, after, before string }{
		{"deploy/billet-guest-disks.rules", deploy.GuestDisksRulesPath, "55-dm.rules", "60-"},
		{"deploy/billet-guest-disks-dm.rules", deploy.GuestDisksDMRulesPath, "10-dm.rules", "13-dm-disk.rules"},
	} {
		if !strings.Contains(string(release), "- src: "+r.src+"\n        dst: "+r.dst) {
			t.Errorf(".goreleaser.yaml does not install %s at %s", r.src, r.dst)
		}

		name := r.dst[strings.LastIndex(r.dst, "/")+1:]
		if name <= r.after || name >= r.before {
			t.Errorf("%s does not sort after %s and before %s", name, r.after, r.before)
		}
	}
}

// EACH CLASS OF DEVICE THE RULES NAME HAS EXACTLY ONE LINE, AND IT TURNS OFF THE PROBE AND LVM'S
// RULES (#1719): a class dropped, or a line that left either on, is a guest's bytes read again.
func TestEveryClassOfGuestDiskIsKeptFromTheProbe(t *testing.T) {
	t.Parallel()

	classes := map[string]string{
		"rbd":            `KERNEL=="rbd*"`,
		"device-mapper":  `KERNEL=="dm-*", ATTR{dm/name}=="billet-*"`,
		"loop":           `KERNEL=="loop*", ATTRS{loop/backing_file}=="/dev/dm-*"`,
		"data partition": `ENV{DEVTYPE}=="partition", ENV{PARTNAME}=="billet-thin-data"`,
	}

	lines := map[string]int{}

	for _, line := range strings.Split(deploy.GuestDisksRules, "\n") {
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "==") || strings.HasPrefix(line, "ACTION") ||
			strings.HasPrefix(line, "SUBSYSTEM") {
			continue
		}

		matched := ""
		for class, match := range classes {
			if strings.HasPrefix(line, match) {
				matched = class
			}
		}

		if matched == "" {
			t.Errorf("a line of the rule names no class of guest disk: %s", line)

			continue
		}

		lines[matched]++

		probe := strings.Contains(line, `ENV{DM_UDEV_DISABLE_DISK_RULES_FLAG}="1"`) ||
			strings.Contains(line, `ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"`)
		if !probe || !strings.Contains(line, `ENV{DM_UDEV_DISABLE_OTHER_RULES_FLAG}="1"`) {
			t.Errorf("the %s line leaves the probe or LVM's rules on: %s", matched, line)
		}
	}

	for class := range classes {
		if lines[class] != 1 {
			t.Errorf("the rule has %d lines for %s, want one", lines[class], class)
		}
	}

	// THE POOL'S DATA PARTITION KEEPS THE LINK THE NODE'S CONFIGURATION NAMES IT BY, which the
	// persistent-storage rules the flag turns off would have made.
	if !strings.Contains(deploy.GuestDisksRules, `SYMLINK+="disk/by-partlabel/billet-thin-data"`) {
		t.Error("the rule takes the data partition's by-partlabel link away")
	}

	// AND THE EARLY RULE SETS THE SAME FLAGS FOR BILLET'S DEVICE-MAPPER DEVICES.
	if !strings.Contains(deploy.GuestDisksDMRules, classes["device-mapper"]+`, ENV{DM_UDEV_DISABLE_DISK_RULES_FLAG}="1", `+
		`ENV{DM_UDEV_DISABLE_OTHER_RULES_FLAG}="1"`) {
		t.Error("the early rule does not turn the probe and LVM's rules off for billet's device-mapper devices")
	}
}

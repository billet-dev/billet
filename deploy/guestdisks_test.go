package deploy_test

import (
	"os"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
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
		"loop":           `KERNEL=="loop*", ATTRS{loop/backing_file}=="/dev/dm-*|/dm-*"`,
		"ebs":            `KERNEL=="nvme*", ATTRS{serial}=="vol*", PROGRAM=="/bin/sh -c 'test -e /var/lib/billet/node/guest-volumes/$$1' billet-guest-disks $attr{serial}"`,
		"data partition": `KERNEL!="rbd*|nbd*|dm-*", ENV{DEVTYPE}=="partition", ENV{PARTNAME}=="billet-thin-data"`,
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

	// AND EACH CLASS'S LINE CARRIES WHAT ITS CLASS NEEDS (#1719): the rbd line first, so a guest's
	// partition named like the pool's is decided there; the rbd, dm and loop lines ending the rules
	// for their device; rbd and loops unwatched, since a watch re-reads a guest's partition table;
	// the dm line's own probe flag; udisks told off every one; the data partition never a guest
	// table's partition, and keeping the link the node's configuration names it by.
	line := map[string]string{}
	order := map[string]int{}

	for i, l := range strings.Split(deploy.GuestDisksRules, "\n") {
		for class, match := range classes {
			if strings.HasPrefix(l, match) {
				line[class], order[class] = l, i
			}
		}
	}

	for _, first := range []string{"rbd", "ebs"} {
		if order[first] >= order["data partition"] {
			t.Errorf("the %s line does not come before the data partition's", first)
		}
	}

	for class, needs := range map[string][]string{
		"rbd":            {`GOTO="billet_guest_disks_end"`, `OPTIONS:="nowatch"`, `ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"`},
		"device-mapper":  {`GOTO="billet_guest_disks_end"`, `ENV{DM_UDEV_DISABLE_DISK_RULES_FLAG}="1"`},
		"loop":           {`GOTO="billet_guest_disks_end"`, `OPTIONS:="nowatch"`, `ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"`},
		"ebs":            {`GOTO="billet_guest_disks_end"`, `OPTIONS:="nowatch"`, `ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"`},
		"data partition": {`KERNEL!="rbd*|nbd*|dm-*"`, `SYMLINK+="disk/by-partlabel/billet-thin-data"`, `ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"`},
	} {
		for _, need := range append(needs, `ENV{UDISKS_IGNORE}="1"`) {
			if !strings.Contains(line[class], need) {
				t.Errorf("the %s line lacks %s: %s", class, need, line[class])
			}
		}
	}

	// AND THE ROLE REPLAYS A CHANGE TO EVERY CLASS; an EBS volume's replay, by its marked
	// serial, is TestTheRoleReplaysOnlyTheEBSVolumesANodeMarked's.
	tasks, err := os.ReadFile("../ansible_collections/junioryono/billet/roles/host/tasks/guest-disks.yml")
	if err != nil {
		t.Fatal(err)
	}

	for class, trigger := range map[string]string{
		"rbd": "[--sysname-match=rbd*]", "device-mapper": "[--sysname-match=dm-*, --property-match=DM_NAME=billet-*]",
		"loop": "[--sysname-match=loop*]", "data partition": "[--property-match=PARTNAME=billet-thin-data]",
	} {
		if !strings.Contains(string(tasks), trigger) {
			t.Errorf("the role replays no change to the %s class (%s)", class, trigger)
		}
	}

	// AND THE EARLY RULE SETS THE SAME FLAGS FOR BILLET'S DEVICE-MAPPER DEVICES.
	if !strings.Contains(deploy.GuestDisksDMRules, classes["device-mapper"]+`, ENV{DM_UDEV_DISABLE_DISK_RULES_FLAG}="1", `+
		`ENV{DM_UDEV_DISABLE_OTHER_RULES_FLAG}="1"`) {
		t.Error("the early rule does not turn the probe and LVM's rules off for billet's device-mapper devices")
	}
}

// THE ROLE'S TRIGGERS TAKE ONLY ARGUMENTS EVERY UDEVADM IT MEETS ACCEPTS (#1719): udevadm 259
// refuses an --attr-match key holding a slash ("dm/name is not a valid key name", Ubuntu 26.04,
// 2026-12-08), which 255 took, and v0.61.0's converge failed on it. Each argument a trigger
// passes is one of the shapes measured to exit 0 under --dry-run on both 255 and 259.
func TestTheRolesTriggersTakeOnlyArgumentsUdevadm259Accepts(t *testing.T) {
	t.Parallel()

	tasks, err := os.ReadFile("../ansible_collections/junioryono/billet/roles/host/tasks/guest-disks.yml")
	if err != nil {
		t.Fatal(err)
	}

	measured := []string{
		"--action=change", "--subsystem-match=block", "--sysname-match=rbd*", "--sysname-match=loop*",
		"--sysname-match=dm-*", "--property-match=DM_NAME=billet-*", "--property-match=PARTNAME=billet-thin-data",
		"--parent-match=",
	}
	seen := 0
	for line := range strings.Lines(string(tasks)) {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "#") || trimmed == "---" {
			continue
		}
		for _, field := range strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(" []',\"\n", r) }) {
			if !strings.HasPrefix(field, "--") || strings.HasPrefix(field, "--timeout") ||
				strings.HasPrefix(field, "--reload") || strings.HasPrefix(field, "--ping") {
				continue
			}
			seen++
			if strings.HasPrefix(field, "--attr-match=") {
				if key, _, _ := strings.Cut(strings.TrimPrefix(field, "--attr-match="), "="); strings.Contains(key, "/") {
					t.Errorf("the role passes %s, an attribute key udevadm 259 refuses", field)

					continue
				}
			}
			ok := false
			for _, m := range measured {
				if field == m || (strings.HasSuffix(m, "=") && strings.HasPrefix(field, m)) {
					ok = true
				}
			}
			if !ok {
				t.Errorf("the role passes %s, which was not measured on udevadm 255 and 259", field)
			}
		}
	}
	if seen < 6 {
		t.Fatalf("read %d udevadm arguments from the role, fewer than its triggers pass", seen)
	}
}

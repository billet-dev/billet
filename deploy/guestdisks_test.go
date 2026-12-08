package deploy_test

import (
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
)

// THE ROLE RENDERS THE PACKAGE'S GUEST-DISKS RULE BYTE FOR BYTE (#1719), so a host converged by
// the role and one that installed the package hold one rule; the template carries no Jinja
// delimiter, or its render would differ from its source.
func TestTheRoleRendersThePackagedGuestDisksRule(t *testing.T) {
	t.Parallel()

	role, err := os.ReadFile("../ansible_collections/junioryono/billet/roles/host/templates/guest-disks.rules.j2")
	if err != nil {
		t.Fatal(err)
	}

	if string(role) != deploy.GuestDisksRules {
		t.Errorf("the role's guest-disks template differs from deploy/billet-guest-disks.rules:\nrole:\n%s\npackage:\n%s",
			role, deploy.GuestDisksRules)
	}

	for _, delimiter := range []string{"{{", "{%", "{#"} {
		if strings.Contains(string(role), delimiter) {
			t.Errorf("the role's guest-disks template carries the Jinja delimiter %q", delimiter)
		}
	}

	tasks, err := os.ReadFile("../ansible_collections/junioryono/billet/roles/host/tasks/guest-disks.yml")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(tasks), "dest: "+deploy.GuestDisksRulesRolePath) {
		t.Errorf("the role does not render the rule at %s", deploy.GuestDisksRulesRolePath)
	}
}

// THE PACKAGE INSTALLS THE RULE WHERE UDEV READS IT, ordered before the rules that run blkid
// (#1719): every billet device the rule names is decided before 60-persistent-storage*.rules.
func TestThePackageInstallsTheGuestDisksRule(t *testing.T) {
	t.Parallel()

	release, err := os.ReadFile("../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}

	want := "- src: deploy/billet-guest-disks.rules\n        dst: " + deploy.GuestDisksRulesPath
	if !strings.Contains(string(release), want) {
		t.Errorf(".goreleaser.yaml does not install the rule at %s", deploy.GuestDisksRulesPath)
	}

	for _, path := range []string{deploy.GuestDisksRulesPath, deploy.GuestDisksRulesRolePath} {
		name := path[strings.LastIndex(path, "/")+1:]
		if name >= "60-" || name <= "55-dm.rules" {
			t.Errorf("%s does not sort after lvm2's 55-dm.rules and before 60-persistent-storage", name)
		}
	}

	// EVERY LINE THAT MATCHES A DEVICE TURNS OFF THE PROBE AND LVM'S RULES FOR IT.
	for _, line := range strings.Split(deploy.GuestDisksRules, "\n") {
		if !strings.HasPrefix(line, "KERNEL==") {
			continue
		}

		probe := strings.Contains(line, `ENV{DM_UDEV_DISABLE_DISK_RULES_FLAG}="1"`) ||
			strings.Contains(line, `ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"`)
		if !probe || !strings.Contains(line, `ENV{DM_UDEV_DISABLE_OTHER_RULES_FLAG}="1"`) {
			t.Errorf("a line of the rule leaves the probe or LVM's rules on: %s", line)
		}
	}
}

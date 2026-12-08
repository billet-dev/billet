package deploy_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// guestVolumesReplay is the shell the role runs to replay a change to the EBS cache volumes
// a node marked, read from the task as Ansible reads it.
func guestVolumesReplay(t *testing.T) string {
	t.Helper()

	body, err := os.ReadFile("../ansible_collections/junioryono/billet/roles/host/tasks/guest-disks.yml")
	if err != nil {
		t.Fatal(err)
	}

	var tasks []struct {
		Block []struct {
			Name    string `yaml:"name"`
			Command struct {
				Argv any `yaml:"argv"`
			} `yaml:"ansible.builtin.command"`
		} `yaml:"block"`
	}
	if err := yaml.Unmarshal(body, &tasks); err != nil {
		t.Fatal(err)
	}

	for _, task := range tasks {
		for _, step := range task.Block {
			if step.Name != "Tell the EBS cache volumes a node marked of a change" {
				continue
			}
			argv, ok := step.Command.Argv.([]any)
			if !ok || len(argv) != 4 || argv[0] != "sh" || argv[1] != "-c" {
				t.Fatalf("the replay is not one sh -c script: %q", step.Command.Argv)
			}
			script, ok := argv[2].(string)
			if !ok {
				t.Fatalf("the replay's script is %T, not text", argv[2])
			}

			return script
		}
	}

	t.Fatal("the role replays no change to the EBS cache volumes a node marked")

	return ""
}

// THE ROLE TELLS AN EBS DISK OF A CHANGE ONLY WHERE ITS NODE MARKED ITS SERIAL (#1719), the
// padding EBS reports stripped, and leaves the instance's own root and every other NVMe disk
// alone; a trigger that fails fails the task.
func TestTheRoleReplaysOnlyTheEBSVolumesANodeMarked(t *testing.T) {
	t.Parallel()

	script := guestVolumesReplay(t)
	dir := t.TempDir()
	sys, marks, bin := filepath.Join(dir, "sys"), filepath.Join(dir, "marks"), filepath.Join(dir, "bin")
	for _, d := range []string{marks, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for disk, serial := range map[string]string{
		"nvme0n1": "vol0root00000000000  ",
		"nvme1n1": "vol0cache0000000000  ",
		"nvme2n1": "S6B0NL0W123456",
		"nvme3n1": "",
	} {
		if err := os.MkdirAll(filepath.Join(sys, disk, "device"), 0o755); err != nil {
			t.Fatal(err)
		}
		if serial != "" {
			if err := os.WriteFile(filepath.Join(sys, disk, "device", "serial"), []byte(serial+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, mark := range []string{"vol0cache0000000000", "S6B0NL0W123456"} {
		if err := os.WriteFile(filepath.Join(marks, mark), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	calls := filepath.Join(dir, "calls")
	udevadm := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + calls + "\n[ -z \"${FAIL:-}\" ]\n"
	if err := forkSafeWriteFile(filepath.Join(bin, "udevadm"), []byte(udevadm), 0o755); err != nil {
		t.Fatal(err)
	}

	run := func(fail bool) error {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", script, "billet-guest-disks")
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "BILLET_SYS_BLOCK=" + sys, "BILLET_GUEST_VOLUMES=" + marks}
		if fail {
			cmd.Env = append(cmd.Env, "FAIL=1")
		}

		return cmd.Run()
	}

	if err := run(false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"trigger --action=change --subsystem-match=block --parent-match=" + filepath.Join(sys, "nvme1n1")}
	if lines := strings.Split(strings.TrimSpace(string(got)), "\n"); !slices.Equal(lines, want) {
		t.Fatalf("the replay asked %q, want only the marked EBS volume's disk and partitions", lines)
	}

	if err := run(true); err == nil {
		t.Fatal("a trigger that failed passed the task")
	}

	// A HOST WITH NO NVME DISK AT ALL replays nothing and passes: the glob that matches
	// nothing is read as no disk, under set -eu.
	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", script, "billet-guest-disks")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "BILLET_SYS_BLOCK=" + empty, "BILLET_GUEST_VOLUMES=" + marks}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("a host with no NVMe disk failed the task: %v: %s", err, out)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a host with no NVMe disk asked udevadm something: %v", err)
	}
}

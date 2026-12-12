package scripts_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// heredocUnit is the unit build-guest-image.sh writes at path, the text between its opening and UNIT.
func heredocUnit(t *testing.T, build, path string) string {
	t.Helper()

	opening := `"$rootfs` + path + `" <<'UNIT'` + "\n"

	start := strings.Index(build, opening)
	if start < 0 {
		t.Fatalf("build-guest-image.sh writes no %s", path)
	}

	body := build[start+len(opening):]

	end := strings.Index(body, "\nUNIT\n")
	if end < 0 {
		t.Fatalf("%s has no end", path)
	}

	return body[:end+1]
}

// A FORK'S RSA HOST KEY IS MADE BY A UNIT OF THE IMAGE'S, AND THE SSH SERVER WAITS FOR IT (#1986): its
// barrier leaves the key to this unit after the release, so the unit makes exactly that key, only where
// none is there, and the server requires it and starts after it, each in its own section; the socket
// keeps listening, so a connection waits for the server rather than being refused; and the hold asks
// for the unit by the name the image writes.
func TestTheImageMakesAForksRSAKeyBeforeItsSSHServerStarts(t *testing.T) {
	t.Parallel()

	build := readScriptFile(t, "build-guest-image.sh")

	unit := sections(heredocUnit(t, build, "/etc/systemd/system/billet-ssh-rsa-key.service"))
	for section, lines := range map[string][]string{
		"Unit":    {"ConditionPathExists=!/etc/ssh/ssh_host_rsa_key", "Before=ssh.service"},
		"Service": {"Type=oneshot", `ExecStart=/usr/bin/ssh-keygen -q -N "" -t rsa -f /etc/ssh/ssh_host_rsa_key`},
	} {
		for _, line := range lines {
			if !slices.Contains(unit[section], line) {
				t.Errorf("the RSA key's unit's [%s] says no %q: %v", section, line, unit)
			}
		}
	}

	dropIn := sections(heredocUnit(t, build, "/etc/systemd/system/ssh.service.d/billet-ssh-rsa-key.conf"))
	for _, line := range []string{"Requires=billet-ssh-rsa-key.service", "After=billet-ssh-rsa-key.service"} {
		if !slices.Contains(dropIn["Unit"], line) {
			t.Errorf("the SSH server's drop-in's [Unit] says no %q: %v", line, dropIn)
		}
	}

	// THE HOLD ASKS FOR THE UNIT THE IMAGE WRITES, by the one name.
	hold, err := os.ReadFile(filepath.Join("..", "internal", "ops", "guest", "guest.go"))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(hold), `const rsaKeyUnit = "billet-ssh-rsa-key.service"`) {
		t.Error("the guest's hold asks for an RSA key unit by another name than the image's")
	}

	for name, parsed := range map[string]map[string][]string{"unit": unit, "drop-in": dropIn} {
		for _, lines := range parsed {
			if slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "ssh.socket") }) {
				t.Errorf("the %s orders the socket on the RSA key, which would refuse connections while it is made", name)
			}
		}
	}

	if _, installed := unit["Install"]; installed {
		t.Errorf("the RSA key's unit is installed to start by itself at every boot: %v", unit)
	}
}

// sections is a unit's lines by the section each is under, blank lines and comments left out.
func sections(text string) map[string][]string {
	out := map[string][]string{}
	section := ""

	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)

		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.Trim(line, "[]")
			out[section] = out[section][:0:0]
		default:
			out[section] = append(out[section], line)
		}
	}

	return out
}

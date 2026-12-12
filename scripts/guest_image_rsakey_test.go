package scripts_test

import (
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
// none is there, and the server requires it and starts after it; the socket, which the barrier restarts,
// is never made to wait for it.
func TestTheImageMakesAForksRSAKeyBeforeItsSSHServerStarts(t *testing.T) {
	t.Parallel()

	build := readScriptFile(t, "build-guest-image.sh")

	unit := heredocUnit(t, build, "/etc/systemd/system/billet-ssh-rsa-key.service")
	for _, line := range []string{
		"ConditionPathExists=!/etc/ssh/ssh_host_rsa_key",
		"Before=ssh.service",
		"Type=oneshot",
		`ExecStart=/usr/bin/ssh-keygen -q -N "" -t rsa -f /etc/ssh/ssh_host_rsa_key`,
	} {
		if !strings.Contains(unit, line+"\n") {
			t.Errorf("the RSA key's unit says no %q:\n%s", line, unit)
		}
	}

	dropIn := heredocUnit(t, build, "/etc/systemd/system/ssh.service.d/billet-ssh-rsa-key.conf")
	for _, line := range []string{"Requires=billet-ssh-rsa-key.service", "After=billet-ssh-rsa-key.service"} {
		if !strings.Contains(dropIn, line+"\n") {
			t.Errorf("the SSH server's drop-in says no %q:\n%s", line, dropIn)
		}
	}

	if strings.Contains(unit+dropIn, "ssh.socket") {
		t.Errorf("the socket the barrier restarts is ordered on the RSA key:\n%s%s", unit, dropIn)
	}

	if strings.Contains(unit, "[Install]") {
		t.Errorf("the RSA key's unit is installed to start by itself at every boot:\n%s", unit)
	}
}

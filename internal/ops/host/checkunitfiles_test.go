package host

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeUnit writes a unit file at path with mode, set past the umask.
func writeUnit(t *testing.T, path string, mode os.FileMode) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("[Unit]\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// A BILLET UNIT FILE ANY ACCOUNT CAN WRITE IS NAMED (#2023): in the administrator's
// directory, a unit, a drop-in, and a link resolving to one, each with its mode; one in
// a vendor directory too. A unit at 0644, a mask (a link to /dev/null), another package's
// unit and a dangling link are not. Run as an account other than root, every file here
// is the test's own, so each is a warning and nothing fails.
func TestAUnitFileAnyAccountCanWriteIsNamed(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "etc")
	vendor := filepath.Join(dir, "lib")

	writeUnit(t, filepath.Join(admin, "billet-node.service"), 0o666)
	writeUnit(t, filepath.Join(admin, "billet-server.service.d", "override.conf"), 0o646)
	writeUnit(t, filepath.Join(admin, "billet-backup.service"), 0o644)
	writeUnit(t, filepath.Join(admin, "other.service"), 0o666)
	writeUnit(t, filepath.Join(dir, "elsewhere", "target.service"), 0o666)
	writeUnit(t, filepath.Join(vendor, "billet-upgrade.service"), 0o666)

	for name, target := range map[string]string{
		"billet-gateway.service": os.DevNull,
		"billet-linked.service":  filepath.Join(dir, "elsewhere", "target.service"),
		"billet-dangling.timer":  filepath.Join(dir, "nothing"),
	} {
		if err := os.Symlink(target, filepath.Join(admin, name)); err != nil {
			t.Fatal(err)
		}
	}

	findings, unread := writableUnitFiles([]string{admin, vendor, filepath.Join(dir, "absent")}, admin)
	if len(unread) != 0 {
		t.Fatalf("unread = %v, want none: an absent directory is not one that could not be read", unread)
	}

	var got []string
	for _, f := range findings {
		got = append(got, strings.TrimPrefix(f.name, dir+"/"))
	}

	want := []string{"etc/billet-linked.service", "etc/billet-node.service",
		"etc/billet-server.service.d/override.conf", "lib/billet-upgrade.service"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("findings = %v, want %v", got, want)
	}

	for _, f := range findings {
		if f.admin != strings.HasPrefix(f.name, admin+"/") {
			t.Errorf("%s: admin = %t", f.name, f.admin)
		}
	}

	if os.Geteuid() != 0 {
		var out bytes.Buffer
		if err := checkUnitFiles(&out, []string{admin, vendor}, admin, false); err != nil {
			t.Fatalf("files the test's own account owns failed the check: %v", err)
		}

		if n := strings.Count(out.String(), "units    WARN"); n != len(want) {
			t.Fatalf("the check said %d warnings, want %d:\n%s", n, len(want), out.String())
		}
	}
}

// ONE THAT IS ROOT'S AND UNDER /etc/systemd/system FAILS THE CHECK, naming it; anything else
// writable by every account is a warning (#2023). The ownership is the finding's, so the
// rule is held without a root test.
func TestARootOwnedWritableUnitInTheAdministratorsDirectoryFails(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "etc")

	writeUnit(t, filepath.Join(admin, "billet-node.service"), 0o666)

	findings, _ := writableUnitFiles([]string{admin}, admin)
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want the one unit", findings)
	}

	for _, c := range []struct {
		rootOwned, admin, fails bool
	}{
		{rootOwned: true, admin: true, fails: true},
		{rootOwned: true, admin: false},
		{rootOwned: false, admin: true},
	} {
		f := findings[0]
		f.rootOwned, f.admin = c.rootOwned, c.admin

		var out bytes.Buffer

		err := reportUnitFindings(&out, []unitFileFinding{f}, nil, false)
		if c.fails != (err != nil) || (err != nil && !errors.Is(err, errWritableUnit)) {
			t.Fatalf("root-owned %t, admin %t: err = %v, want failing %t", c.rootOwned, c.admin, err, c.fails)
		}

		if c.fails && !strings.Contains(err.Error(), "billet-node.service") {
			t.Fatalf("the failure names nothing: %v", err)
		}

		level := "units    WARN"
		if c.fails {
			level = "units    FAIL"
		}

		if !strings.Contains(out.String(), level) || !strings.Contains(out.String(), "-rw-rw-rw-") {
			t.Fatalf("root-owned %t, admin %t said:\n%s", c.rootOwned, c.admin, out.String())
		}
	}
}

// A DIRECTORY THAT COULD NOT BE READ IS SAID, never taken for one holding nothing.
func TestAnUnreadableUnitDirectoryIsSaid(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}

	dir := t.TempDir()
	admin := filepath.Join(dir, "etc")

	writeUnit(t, filepath.Join(admin, "billet-node.service"), 0o666)

	if err := os.Chmod(admin, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(admin, 0o755); err != nil {
			t.Errorf("give the directory back: %v", err)
		}
	})

	var out bytes.Buffer
	if err := checkUnitFiles(&out, []string{admin}, admin, false); err != nil {
		t.Fatalf("an unreadable directory failed the check: %v", err)
	}

	if !strings.Contains(out.String(), "could not read "+admin) {
		t.Fatalf("the unreadable directory was not said:\n%s", out.String())
	}
}

// BILLET CHECK RUNS IT, AND ITS FAILURE IS THE CHECK'S OUTSIDE AN UPGRADE'S PROBE (#2023): a
// structural test, since a check of the host's own /etc/systemd/system cannot be staged.
// runCheck calls checkUnitFiles on unitFileDirs and adminUnitDir, keeps its error only
// when opts.maintenanceProbe is false, and joins it into what it returns.
func TestBilletCheckFailsOnAWritableUnitOutsideTheProbe(t *testing.T) {
	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)

	start := strings.Index(body, "func runCheck(")
	if start < 0 {
		t.Fatal("runCheck is gone; this gate is watching a name that moved")
	}

	run := body[start:]
	if end := strings.Index(run, "\n}\n"); end > 0 {
		run = run[:end]
	}

	for _, want := range []string{
		"unitFailure = checkUnitFiles(env.Stdout, unitFileDirs, adminUnitDir,",
		"opts.maintenanceProbe || env.Getenv(\"BILLET_MAINTENANCE\") == \"1\")",
		"errors.Join(unitFailure, ",
	} {
		if !strings.Contains(run, want) {
			t.Errorf("runCheck does not hold %q", want)
		}
	}
}

// A DIRECTORY EVERY ACCOUNT CAN WRITE IS A FINDING WHERE IT HOLDS A BILLET UNIT, a drop-in
// directory reached through a link is scanned, and a file reached twice through a linked
// vendor directory (/lib on a merged-usr host) is said once (#2023). A sticky directory is
// not: adding a file is what its bit is for.
func TestADirectoryAnyAccountCanWriteIsNamedOnce(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "etc")
	vendor := filepath.Join(dir, "usr-lib")
	linkedVendor := filepath.Join(dir, "lib")
	sticky := filepath.Join(dir, "run")

	writeUnit(t, filepath.Join(admin, "billet-node.service"), 0o644)
	writeUnit(t, filepath.Join(dir, "dropins", "override.conf"), 0o666)
	writeUnit(t, filepath.Join(vendor, "billet-upgrade.service"), 0o666)
	writeUnit(t, filepath.Join(sticky, "billet-server.service"), 0o644)

	if err := os.Symlink(filepath.Join(dir, "dropins"), filepath.Join(admin, "billet-node.service.d")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(vendor, linkedVendor); err != nil {
		t.Fatal(err)
	}

	for d, mode := range map[string]os.FileMode{admin: 0o777, sticky: 0o777 | os.ModeSticky} {
		if err := os.Chmod(d, mode); err != nil {
			t.Fatal(err)
		}
	}

	findings, unread := writableUnitFiles([]string{admin, sticky, vendor, linkedVendor}, admin)
	if len(unread) != 0 {
		t.Fatalf("unread = %v", unread)
	}

	var got []string
	for _, f := range findings {
		got = append(got, strings.TrimPrefix(f.name, dir+"/"))
	}

	want := []string{"etc", "etc/billet-node.service.d/override.conf", "usr-lib/billet-upgrade.service"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("findings = %v, want %v", got, want)
	}

	if !findings[0].dir || findings[0].file != findings[0].name {
		t.Fatalf("the directory's finding = %+v, want a directory that is no link", findings[0])
	}
}

// A DROP-IN DIRECTORY THAT COULD NOT BE READ IS SAID, as the unit directory is.
func TestAnUnreadableDropInDirectoryIsSaid(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}

	dir := t.TempDir()
	admin := filepath.Join(dir, "etc")
	dropins := filepath.Join(admin, "billet-node.service.d")

	writeUnit(t, filepath.Join(dropins, "override.conf"), 0o644)

	if err := os.Chmod(dropins, 0o300); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dropins, 0o755); err != nil {
			t.Errorf("give the directory back: %v", err)
		}
	})

	_, unread := writableUnitFiles([]string{admin}, admin)
	if len(unread) != 1 || !strings.HasPrefix(unread[0], dropins+":") {
		t.Fatalf("unread = %v, want the drop-in directory", unread)
	}
}

// IN MAINTENANCE A ROOT-OWNED WRITABLE UNIT IS SAID AND NOTHING FAILS (#2023): an upgrade's
// probe and a rollback's validation judge the candidate and the snapshot.
func TestAWritableUnitFailsNothingInMaintenance(t *testing.T) {
	f := unitFileFinding{name: "/etc/systemd/system/billet-node.service", file: "/etc/systemd/system/billet-node.service",
		mode: 0o666, rootOwned: true, admin: true, empty: true}

	var out bytes.Buffer
	if err := reportUnitFindings(&out, []unitFileFinding{f}, nil, true); err != nil {
		t.Fatalf("maintenance failed on it: %v", err)
	}

	if !strings.Contains(out.String(), "FAIL (not fatal in maintenance)") ||
		!strings.Contains(out.String(), "systemctl mask") {
		t.Fatalf("maintenance said:\n%s", out.String())
	}
}

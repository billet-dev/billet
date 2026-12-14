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
// is the test's own.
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
}

// ANYTHING UNDER /etc/systemd/system THAT EVERY ACCOUNT CAN WRITE FAILS THE CHECK, naming it,
// whoever owns it; one in another unit directory is a warning (#2023). Run as the test's
// own account, so an owner other than root is what fails here.
func TestAWritableUnitInTheAdministratorsDirectoryFails(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "etc")
	vendor := filepath.Join(dir, "lib")

	writeUnit(t, filepath.Join(admin, "billet-node.service"), 0o666)
	writeUnit(t, filepath.Join(vendor, "billet-upgrade.service"), 0o666)

	var out bytes.Buffer

	err := checkUnitFiles(&out, []string{admin, vendor}, admin, false)
	if !errors.Is(err, errWritableUnit) || !strings.Contains(err.Error(), "billet-node.service") ||
		strings.Contains(err.Error(), "billet-upgrade.service") {
		t.Fatalf("err = %v, want the administrator's unit alone", err)
	}

	said := out.String()
	if !strings.Contains(said, "units    FAIL "+filepath.Join(admin, "billet-node.service")) ||
		!strings.Contains(said, "units    WARN "+filepath.Join(vendor, "billet-upgrade.service")) ||
		!strings.Contains(said, "-rw-rw-rw-") {
		t.Fatalf("the check said:\n%s", said)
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

// BILLET CHECK RUNS IT, AND ITS FAILURE IS THE CHECK'S OUTSIDE MAINTENANCE (#2023): a
// structural test, since a check of the host's own /etc/systemd/system cannot be staged.
// runCheck calls checkUnitFiles on unitFileDirs and adminUnitDir, in maintenance when the
// probe flag or BILLET_MAINTENANCE says so, and joins its error into what it returns.
func TestBilletCheckFailsOnAWritableUnitOutsideMaintenance(t *testing.T) {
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

// A DIRECTORY EVERY ACCOUNT CAN WRITE IS A FINDING WHERE IT HOLDS A BILLET UNIT, sticky or
// not, and so is a billet directory of the administrator's, a drop-in directory reached
// through a link is scanned, and a file reached twice through a linked vendor directory
// (/lib on a merged-usr host) is said once, and as strictly as its strictest name (#2023).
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
	writeUnit(t, filepath.Join(admin, "billet-x.target.wants", "keep"), 0o644)

	if err := os.Chmod(filepath.Join(admin, "billet-x.target.wants"), 0o777); err != nil {
		t.Fatal(err)
	}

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

	want := []string{"etc", "etc/billet-node.service.d/override.conf", "etc/billet-x.target.wants", "run",
		"usr-lib/billet-upgrade.service"}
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
		mode: 0o666, admin: true, empty: true}

	var out bytes.Buffer
	if err := reportUnitFindings(&out, []unitFileFinding{f}, nil, true); err != nil {
		t.Fatalf("maintenance failed on it: %v", err)
	}

	if !strings.Contains(out.String(), "FAIL (not fatal in maintenance)") ||
		!strings.Contains(out.String(), "systemctl mask") {
		t.Fatalf("maintenance said:\n%s", out.String())
	}
}

// A FILE REACHED THROUGH A CONTROL DIRECTORY AND THROUGH /etc/systemd/system IS THE
// LATTER'S, whichever is read first (#2023); a drop-in directory of the administrator's that
// every account can write is a finding of its own; and a name that is a link is labelled
// with what it links to.
func TestAFileReachedTwiceKeepsItsStrictestVerdict(t *testing.T) {
	dir := t.TempDir()
	control := filepath.Join(dir, "control")
	admin := filepath.Join(dir, "etc")

	writeUnit(t, filepath.Join(admin, "billet-node.service"), 0o666)
	writeUnit(t, filepath.Join(admin, "billet-server.service.d", "override.conf"), 0o644)

	if err := os.Chmod(filepath.Join(admin, "billet-server.service.d"), 0o777); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(control, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(admin, "billet-node.service"), filepath.Join(control, "billet-node.service")); err != nil {
		t.Fatal(err)
	}

	findings, _ := writableUnitFiles([]string{control, admin}, admin)

	var got []string
	for _, f := range findings {
		got = append(got, strings.TrimPrefix(f.name, dir+"/"))
	}

	want := []string{"control/billet-node.service", "etc/billet-server.service.d"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("findings = %v, want %v", got, want)
	}

	if !findings[0].admin || findings[0].file == findings[0].name {
		t.Fatalf("the twice-reached unit = %+v, want the administrator's, labelled with its link", findings[0])
	}
}

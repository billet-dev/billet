package host

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

func guestDisksEnv() (cli.Env, *bytes.Buffer) {
	var out bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}, &out
}

// AN FSTAB ENTRY BY A NAME A GUEST WRITES IS WARNED OF, one by device path or a comment is
// not, and an fstab that could not be read is could-not-tell.
func TestFstabEntriesByAGuestWritableNameAreWarnedOf(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fstab := filepath.Join(dir, "fstab")
	body := "# UUID=commented /x ext4 defaults 0 0\n" +
		"/dev/md0 / ext4 defaults 0 1\n" +
		"/dev/disk/by-uuid/82C2-E35C /boot/efi vfat defaults 0 1\n" +
		"LABEL=data /srv ext4 defaults 0 2\n" +
		"tmpfs /tmp tmpfs defaults 0 0\n"
	if err := os.WriteFile(fstab, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	env, out := guestDisksEnv()
	reportGuestNameableMounts(env, fstab)
	said := out.String()
	for _, want := range []string{"/boot/efi (/dev/disk/by-uuid/82C2-E35C)", "/srv (LABEL=data)", "WARNING"} {
		if !strings.Contains(said, want) {
			t.Errorf("the warning %q does not say %q", said, want)
		}
	}
	for _, not := range []string{"/x (", "/dev/md0", "/tmp (tmpfs)"} {
		if strings.Contains(said, not) {
			t.Errorf("the warning %q names %q, which a guest cannot take", said, not)
		}
	}

	if err := os.WriteFile(fstab, []byte("/dev/md0 / ext4 defaults 0 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env, out = guestDisksEnv()
	reportGuestNameableMounts(env, fstab)
	if out.Len() != 0 {
		t.Fatalf("an fstab naming nothing a guest writes was warned of: %q", out.String())
	}

	env, out = guestDisksEnv()
	reportGuestNameableMounts(env, filepath.Join(dir, "missing"))
	if !strings.Contains(out.String(), "could not tell") {
		t.Fatalf("an fstab that could not be read said %q", out.String())
	}
}

// guestDisksFixture is a host whose two rule files, /dev/disk and sysfs are a test's.
type guestDisksFixture struct {
	t   *testing.T
	dir string
	h   guestDisksHost
}

func newGuestDisksFixture(t *testing.T) guestDisksFixture {
	t.Helper()

	dir := t.TempDir()
	files := deploy.GuestDisksRuleFiles()
	for i := range files {
		files[i].Search = []string{filepath.Join(dir, "etc", "udev", "rules.d", files[i].Name),
			filepath.Join(dir, "usr", "lib", "udev", "rules.d", files[i].Name)}
	}
	for _, sub := range []string{"etc/udev/rules.d", "usr/lib/udev/rules.d", "dev/disk", "sys", "fstab.d"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f := guestDisksFixture{t: t, dir: dir, h: guestDisksHost{files: files, devDisk: filepath.Join(dir, "dev", "disk"),
		sysBlock: filepath.Join(dir, "sys"), fstab: filepath.Join(dir, "fstab.d", "fstab")}}
	f.write("fstab.d/fstab", "/dev/md0 / ext4 defaults 0 1\n")

	return f
}

func (f guestDisksFixture) write(rel, body string) {
	f.t.Helper()
	path := filepath.Join(f.dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f guestDisksFixture) shipped() {
	f.write("usr/lib/udev/rules.d/59-billet-guest-disks.rules", deploy.GuestDisksRules)
	f.write("usr/lib/udev/rules.d/12-billet-guest-disks-dm.rules", deploy.GuestDisksDMRules)
}

// dm makes a device-mapper device named name in sysfs, as dm-N.
func (f guestDisksFixture) dm(n, name string) {
	f.write("sys/dm-"+n+"/dm/name", name+"\n")
}

// link makes /dev/disk/dir/name lead to ../../target.
func (f guestDisksFixture) link(dir, name, target string) {
	f.t.Helper()
	at := filepath.Join(f.dir, "dev", "disk", dir)
	if err := os.MkdirAll(at, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink("../../"+target, filepath.Join(at, name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f guestDisksFixture) check(maintenance bool) (string, error) {
	env, out := guestDisksEnv()
	err := checkGuestDisks(env, f.h, maintenance)

	return out.String(), err
}

// THE RULES UDEV READS MUST BE THE SHIPPED ONES, BOTH, WHOLE AND IN ORDER (#1719): either one
// missing or not this billet's fails, naming the file and what puts it right; one that could
// not be read is could-not-tell; and in the upgrade's maintenance probe every failure is said
// and fails nothing, since a rollout cannot install the rule.
func TestTheGuestDisksRulesMustBeTheShippedOnes(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		arrange func(guestDisksFixture)
		fails   bool
		says    string
	}{
		"both shipped": {func(f guestDisksFixture) { f.shipped() }, false, "keeps guests' disks"},
		"the 12 rule missing": {func(f guestDisksFixture) {
			f.write("usr/lib/udev/rules.d/59-billet-guest-disks.rules", deploy.GuestDisksRules)
		}, true, "12-billet-guest-disks-dm.rules is installed nowhere"},
		"an older 59 in /etc": {func(f guestDisksFixture) {
			f.shipped()
			f.write("etc/udev/rules.d/59-billet-guest-disks.rules", strings.Replace(deploy.GuestDisksRules, `KERNEL=="rbd*"`, `KERNEL=="rbdx*"`, 1))
		}, true, "converge the host role, which rewrites it"},
		"a line prepended": {func(f guestDisksFixture) {
			f.shipped()
			f.write("usr/lib/udev/rules.d/59-billet-guest-disks.rules", "KERNEL==\"rbd*\", GOTO=\"billet_guest_disks_end\"\n"+deploy.GuestDisksRules)
		}, true, `adds KERNEL=="rbd*"`},
		"a rule that cannot be read": {func(f guestDisksFixture) {
			f.shipped()
			if err := os.Mkdir(filepath.Join(f.dir, "etc", "udev", "rules.d", "59-billet-guest-disks.rules"), 0o755); err != nil {
				f.t.Fatal(err)
			}
		}, false, "could not tell"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newGuestDisksFixture(t)
			tc.arrange(f)

			said, err := f.check(false)
			if (err != nil) != tc.fails {
				t.Fatalf("the check answered %v, want a failure: %v (said %q)", err, tc.fails, said)
			}
			if err != nil {
				said = err.Error()
			}
			if !strings.Contains(said, tc.says) {
				t.Fatalf("the check said %q, want %q", said, tc.says)
			}

			said, err = f.check(true)
			if err != nil {
				t.Fatalf("the maintenance probe failed on it: %v", err)
			}
			if tc.fails && !strings.Contains(said, "NOT KEPT (said, not failed, in the upgrade's probe)") {
				t.Fatalf("the maintenance probe did not say it: %q", said)
			}
		})
	}
}

// A /DEV/DISK LINK A GUEST'S BYTES NAMED THAT LEADS TO A GUEST'S DISK FAILS THE CHECK: an RBD
// device, a dm device billet named or a partition of it, a loop over one; the host's own
// disks, the pool's own partlabel links and a dm device of the host's do not.
func TestALinkAGuestNamedFailsTheCheck(t *testing.T) {
	t.Parallel()

	f := newGuestDisksFixture(t)
	f.shipped()
	f.dm("2", "billet-roots")
	f.dm("12", "billet-c845")
	f.dm("3", "vg0-root")
	// A PARTITION'S CLASS ENTRY IS A LINK INTO ITS DISK'S DIRECTORY, as sysfs makes it.
	f.write("sys/dm-12/dm-12p1/partition", "1\n")
	if err := os.Symlink("dm-12/dm-12p1", filepath.Join(f.dir, "sys", "dm-12p1")); err != nil {
		t.Fatal(err)
	}
	f.write("sys/loop7/loop/backing_file", "/dev/dm-12\n")
	f.write("sys/loop1/loop/backing_file", "/srv/image.img\n")
	f.link("by-partlabel", "billet-thin-data", "nvme1n1p2")
	f.link("by-uuid", "82C2-E35C", "nvme2n1p1")
	f.link("by-uuid", "host-root", "dm-3")
	f.link("by-uuid", "plain-loop", "loop1")

	if said, err := f.check(false); err != nil {
		t.Fatalf("a host with no guest-named link failed: %v (said %q)", err, said)
	}

	f.link("by-uuid", "f47cca0c", "dm-12")
	f.link("by-label", "guestlabel", "rbd3")
	f.link("by-partuuid", "loopuuid", "loop7")
	f.link("by-uuid", "partuuid", "dm-12p1")
	_, err := f.check(false)
	if err == nil {
		t.Fatal("links a guest named failed nothing")
	}
	for _, want := range []string{"/dev/disk/by-uuid/f47cca0c", "/dev/disk/by-label/guestlabel",
		"/dev/disk/by-partuuid/loopuuid", "/dev/disk/by-uuid/partuuid"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure %q does not name %s", err, want)
		}
	}
	for _, not := range []string{"82C2-E35C", "host-root", "plain-loop", "billet-thin-data"} {
		if strings.Contains(err.Error(), not) {
			t.Errorf("the failure %q names %s, which is not a guest's", err, not)
		}
	}
}

// BILLET CHECK JUDGES THE GUEST DISKS BESIDE THE FIRECRACKER HOST'S OTHER CHECKS, joined so
// neither hides the other, and with the maintenance probe's flag.
func TestTheCheckJudgesGuestDisksBesideTheFirecrackerHost(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"disksErr := checkGuestDisks(env, thisGuestDisksHost(), opts.maintenanceProbe)",
		"if err := errors.Join(disksErr, checkFirecrackerHost(ctx, env, cfg)); err != nil {",
	} {
		if !strings.Contains(string(src), want) {
			t.Fatalf("check.go does not say %q", want)
		}
	}
}

// BILLET STATUS SAYS, ON A FIRECRACKER NODE'S HOST, WHETHER EACH RULE KEEPS GUESTS' DISKS, and
// nothing on another host.
func TestStatusSaysWhetherThisHostsUdevKeepsGuestsDisks(t *testing.T) {
	t.Parallel()

	f := newGuestDisksFixture(t)
	fc := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}

	env, out := guestDisksEnv()
	printGuestDisksRule(env, &config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}, f.h.files)
	printGuestDisksRule(env, &config.Config{}, f.h.files)
	printGuestDisksRule(env, nil, f.h.files)
	if out.Len() != 0 {
		t.Fatalf("a host running no Firecracker node said %q", out.String())
	}

	env, out = guestDisksEnv()
	printGuestDisksRule(env, fc, f.h.files)
	if strings.Count(out.String(), "is NOT INSTALLED") != 2 {
		t.Fatalf("no rules installed said %q", out.String())
	}

	f.shipped()
	f.write("etc/udev/rules.d/59-billet-guest-disks.rules", "# empty\n")
	env, out = guestDisksEnv()
	printGuestDisksRule(env, fc, f.h.files)
	if !strings.Contains(out.String(), "is NOT this billet's") || !strings.Contains(out.String(), "kept from this host's udev by") {
		t.Fatalf("one rule not this billet's and one kept said %q", out.String())
	}

	src, err := os.ReadFile("../../../cmd/billet/status.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "host.PrintGuestDisksRule(env, cfg)") {
		t.Fatal("billet status does not print the guest-disks lines")
	}
}

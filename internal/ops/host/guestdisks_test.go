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

// THE RULE UDEV READS MUST HOLD EVERY LINE THIS BILLET SHIPS, WHOLE (#1719): /etc's file
// overrides /run's, which overrides the package's of the same name; a rule missing one line
// (an older release's) fails, naming it; a line commented out or edited is missing; a mask
// reads nothing; no rule at all fails; one that could not be read is could-not-tell.
func TestTheGuestDisksRuleMustHoldEveryShippedLine(t *testing.T) {
	t.Parallel()

	shipped := deploy.GuestDisksRules
	withoutRBD := strings.Replace(shipped, `KERNEL=="rbd*"`, `# KERNEL=="rbd*"`, 1)
	edited := strings.Replace(shipped, `ATTR{dm/name}=="billet-*"`, `ATTR{dm/name}=="other-*"`, 1)
	if withoutRBD == shipped || edited == shipped {
		t.Fatal("the shipped rule no longer has the lines this test edits")
	}

	for name, tc := range map[string]struct {
		etc, run, lib string
		fails         bool
		says          string
	}{
		"the package's rule":         {lib: shipped, says: "keeps guests' disks"},
		"the role's rule":            {etc: shipped, says: "keeps guests' disks"},
		"an older rule in /etc":      {etc: withoutRBD, lib: shipped, fails: true, says: `KERNEL=="rbd*"`},
		"an edited line in /run":     {run: edited, lib: shipped, fails: true, says: `KERNEL=="dm-*"`},
		"a rule masked":              {etc: "\x00mask", lib: shipped, fails: true, says: "a rollout alone"},
		"no rule":                    {fails: true, says: "no udev rule"},
		"a rule that cannot be read": {etc: "\x00dir", lib: shipped, says: "could not tell"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			paths := []string{filepath.Join(dir, "etc"), filepath.Join(dir, "run"), filepath.Join(dir, "lib")}
			for i, body := range []string{tc.etc, tc.run, tc.lib} {
				switch body {
				case "":
				case "\x00dir":
					if err := os.Mkdir(paths[i], 0o755); err != nil {
						t.Fatal(err)
					}
				case "\x00mask":
					if err := os.Symlink(os.DevNull, paths[i]); err != nil {
						t.Fatal(err)
					}
				default:
					if err := os.WriteFile(paths[i], []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}

			env, out := guestDisksEnv()
			err := checkGuestDisksRule(env, paths)
			if (err != nil) != tc.fails {
				t.Fatalf("the check answered %v, want a failure: %v", err, tc.fails)
			}
			said := out.String()
			if err != nil {
				said = err.Error()
			}
			if !strings.Contains(said, tc.says) {
				t.Fatalf("the check said %q, want %q", said, tc.says)
			}
		})
	}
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

// THE FIRECRACKER HOST'S CHECK ASKS ALL THREE, in its own body, after the network and before
// the root pool.
func TestTheFirecrackerCheckAsksAboutGuestDisks(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("preflight.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func checkFirecrackerHost(")
	end := strings.Index(body[start:], "\n}\n")
	if start < 0 || end < 0 {
		t.Fatal("checkFirecrackerHost not found")
	}
	fn := body[start : start+end]

	last := -1
	for _, call := range []string{"checkEgress(", "checkGuestDisksRule(env, guestDisksRulePaths)",
		"reportGuestNameableMounts(env, \"/etc/fstab\")", "reportHostLVMScans(env)", "checkRootPool("} {
		at := strings.Index(fn, call)
		if at < 0 {
			t.Fatalf("checkFirecrackerHost does not call %s", call)
		}
		if at < last {
			t.Fatalf("checkFirecrackerHost calls %s out of order", call)
		}
		last = at
	}
}

// BILLET STATUS SAYS, ON A FIRECRACKER NODE'S HOST, WHETHER ITS UDEV KEEPS GUESTS' DISKS,
// and nothing on another host.
func TestStatusSaysWhetherThisHostsUdevKeepsGuestsDisks(t *testing.T) {
	t.Parallel()

	env, out := guestDisksEnv()
	PrintGuestDisksRule(env, &config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}})
	PrintGuestDisksRule(env, &config.Config{})
	PrintGuestDisksRule(env, nil)
	if out.Len() != 0 {
		t.Fatalf("a host running no Firecracker node said %q", out.String())
	}

	env, out = guestDisksEnv()
	PrintGuestDisksRule(env, &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}})
	if !strings.HasPrefix(out.String(), "guest disks: ") {
		t.Fatalf("a Firecracker node's host said %q", out.String())
	}

	src, err := os.ReadFile("../../../cmd/billet/status.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "host.PrintGuestDisksRule(env, cfg)") {
		t.Fatal("billet status does not print the guest-disks line")
	}
}

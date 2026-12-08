package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/cli"
)

// guestDisksRuleLines are the lines of the shipped guest-disks rule that decide something:
// every one that is neither blank nor a comment, trimmed.
func guestDisksRuleLines(rule string) []string {
	var out []string
	for line := range strings.Lines(rule) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}

	return out
}

// checkGuestDisksRule fails a Firecracker node whose host's udev reads a guest-disks rule
// (the first of paths that exists, as udev reads a file name) lacking any line this billet
// ships, whole: without it the host's udev probes what guests write to billet's devices,
// links it under names a guest chose and hands it to LVM and md (#1719). A host a rollout
// alone upgraded keeps the rule it had, which a converge or the package replaces. A rule
// that could not be read is said as could-not-tell.
func checkGuestDisksRule(env cli.Env, paths []string) error {
	shipped := guestDisksRuleLines(deploy.GuestDisksRules)

	for _, path := range paths {
		body, err := os.ReadFile(path)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			fmt.Fprintf(env.Stdout, "disks    could not tell whether the host's udev keeps guests' disks from its "+
				"probe: %v\n", err)

			return nil
		}

		have := map[string]bool{}
		for _, line := range guestDisksRuleLines(string(body)) {
			have[line] = true
		}

		var missing []string
		for _, line := range shipped {
			if !have[line] {
				lead, _, _ := strings.Cut(line, ",")
				missing = append(missing, lead)
			}
		}

		if len(missing) > 0 {
			return fmt.Errorf("guest disks: %s, the rule the host's udev reads, lacks %d of this billet's lines "+
				"(%s), so the host's udev reads what guests write to those disks as its own (blkid's /dev/disk "+
				"links, LVM, md); install this release's package or converge the host role, which a rollout "+
				"alone does not do", path, len(missing), strings.Join(missing, "; "))
		}

		fmt.Fprintf(env.Stdout, "disks    %s keeps guests' disks from the host's udev\n", path)

		return nil
	}

	return fmt.Errorf("guest disks: no udev rule keeps guests' disks from the host's probe (%s), so the "+
		"host's udev reads what guests write as its own (blkid's /dev/disk links, LVM, md); install this "+
		"release's package or converge the host role, which a rollout alone does not do",
		strings.Join(paths, ", "))
}

// guestNameablePrefixes are the fstab sources a guest could name if the guest-disks rule
// were ever missing: a filesystem's or a partition table's UUID or label, which a guest
// writes into its own disk.
var guestNameablePrefixes = []string{
	"UUID=", "LABEL=", "PARTUUID=", "PARTLABEL=",
	"/dev/disk/by-uuid/", "/dev/disk/by-label/", "/dev/disk/by-partuuid/", "/dev/disk/by-partlabel/",
}

// reportGuestNameableMounts warns of each fstab entry mounted by a name a guest could take
// on a node whose guests write to block devices: the guest-disks rule keeps those names
// from guests' disks, and this line says what would be at stake without it. Never a failure.
func reportGuestNameableMounts(env cli.Env, fstab string) {
	body, err := os.ReadFile(fstab)
	if err != nil {
		fmt.Fprintf(env.Stdout, "disks    could not tell which mounts %s names by a guest-writable name: %v\n",
			fstab, err)

		return
	}

	var named []string
	for line := range strings.Lines(string(body)) {
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		for _, prefix := range guestNameablePrefixes {
			if strings.HasPrefix(fields[0], prefix) {
				named = append(named, fields[1]+" ("+fields[0]+")")

				break
			}
		}
	}

	if len(named) > 0 {
		fmt.Fprintf(env.Stdout, "disks    WARNING: %s mounts %s by a name a guest writes into its own disk; the "+
			"guest-disks rule keeps guests' disks from taking it, so it must stay installed (or mount these by "+
			"device path)\n", fstab, strings.Join(named, ", "))
	}
}

// reportHostLVMScans says that the host's LVM, asked directly, still reads guests' disks:
// the guest-disks rule keeps them from udev and so from LVM's activation at an event, but
// `pvs`, `vgs` or an unscoped `vgchange -ay` scan every device and would list or activate a
// volume group a guest wrote (#1719, #1760). Never a failure.
func reportHostLVMScans(env cli.Env) {
	fmt.Fprintf(env.Stdout, "disks    note: this host's LVM, asked directly, still reads guests' disks; name the "+
		"volume group in every vgchange -ay here, never an unscoped one (#1760)\n")
}

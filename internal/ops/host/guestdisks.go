package host

import (
	"fmt"
	"os"
	"strings"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// checkGuestDisksRule fails a Firecracker node whose host's udev reads a guest-disks rule
// (the first of paths that exists, as udev reads a file name) lacking any line this billet
// ships, whole: without it the host's udev probes what guests write to billet's devices,
// links it under names a guest chose and hands it to LVM and md (#1719). A host a rollout
// alone upgraded keeps the rule it had, which a converge or the package replaces. A rule
// that could not be read is said as could-not-tell.
func checkGuestDisksRule(env cli.Env, paths []string) error {
	path, missing, err := deploy.GuestDisksRuleInstalled(paths)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "disks    could not tell whether the host's udev keeps guests' disks from its "+
			"probe: %v\n", err)

		return nil
	case path == "":
		return fmt.Errorf("guest disks: no udev rule keeps guests' disks from the host's probe (%s), so the "+
			"host's udev reads what guests write as its own (blkid's /dev/disk links, LVM, md); install this "+
			"release's package or converge the host role, which a rollout alone does not do",
			strings.Join(paths, ", "))
	case len(missing) > 0:
		return fmt.Errorf("guest disks: %s, the rule the host's udev reads, lacks %d of this billet's lines "+
			"(%s), so the host's udev reads what guests write to those disks as its own (blkid's /dev/disk "+
			"links, LVM, md); install this release's package or converge the host role, which a rollout "+
			"alone does not do", path, len(missing), strings.Join(missing, "; "))
	}

	fmt.Fprintf(env.Stdout, "disks    %s keeps guests' disks from the host's udev\n", path)

	return nil
}

// PrintGuestDisksRule says, on a Firecracker node's host, whether the guest-disks rule the
// host's udev reads holds every line this billet ships: read from this host's own files,
// never from the ledger, as the guard's line is. A host running no Firecracker node prints
// nothing.
func PrintGuestDisksRule(env cli.Env, cfg *config.Config) {
	if cfg == nil || cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return
	}

	path, missing, err := deploy.GuestDisksRuleInstalled(guestDisksRulePaths)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "guest disks: could not tell whether this host's udev keeps them from its probe: %v\n", err)
	case path == "":
		fmt.Fprintf(env.Stdout, "guest disks: NO udev rule keeps them from this host's probe; converge the host "+
			"role or install the package (billet check says more)\n")
	case len(missing) > 0:
		fmt.Fprintf(env.Stdout, "guest disks: %s LACKS %d of this billet's lines; converge the host role or "+
			"install the package (billet check says more)\n", path, len(missing))
	default:
		fmt.Fprintf(env.Stdout, "guest disks: kept from this host's udev by %s\n", path)
	}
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

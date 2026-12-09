package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// guestDisksHost is where the guest-disks check reads this host: its rule files, its
// /dev/disk links, its block devices in sysfs and its fstab. A test names others.
type guestDisksHost struct {
	files    []deploy.GuestDisksRuleFile
	devDisk  string
	sysBlock string
	fstab    string
	// marks is where an EBS-attaching node marks its cache volumes; empty marks none.
	marks string
	// lvm is the host's LVM, whose devices file the check judges; nil judges none.
	lvm *lvmHost
}

func thisGuestDisksHost(env cli.Env) guestDisksHost {
	lvm := thisLVMHost(env)

	return guestDisksHost{files: deploy.GuestDisksRuleFiles(), devDisk: "/dev/disk", sysBlock: "/sys/class/block",
		fstab: "/etc/fstab", marks: ebss3.GuestVolumesDir, lvm: &lvm}
}

// checkGuestDisks judges what guests write to billet's disks against the host's storage
// tools (#1719): each guest-disks rule the host's udev reads must be the shipped one, whole
// and in order, and no /dev/disk link a guest's bytes name may lead to a guest's disk. A
// failure fails the check, except in the host-upgrade transaction's maintenance probe, where
// it is said and fails nothing: a rollout replaces the binary alone and cannot install the
// rule, so a candidate that refused a host without it would roll back every such host. A
// rule that could not be read is said as could-not-tell. It also warns of fstab entries by a
// name a guest could take, and judges LVM's devices file, which keeps LVM's own scans off
// guests' disks, failing on one that would hide a host PV or show a guest's (#1760).
func checkGuestDisks(ctx context.Context, env cli.Env, h guestDisksHost, maintenance bool) error {
	var errs []error

	// refused is whether a rule is installed nowhere or is not this billet's, and unread whether
	// one could not be read, either of which places this host no untrusted runner (#1761).
	refused, unread := false, false

	for _, file := range h.files {
		path, differences, err := deploy.JudgeGuestDisksRule(file)

		switch {
		case err != nil:
			unread = true
			fmt.Fprintf(env.Stdout, "disks    could not tell whether %s keeps guests' disks from the host's "+
				"probe: %v\n", file.Name, err)
		case path == "":
			refused = true
			errs = append(errs, fmt.Errorf("guest disks: %s is installed nowhere udev reads (%s), so the host's "+
				"udev reads what guests write to billet's disks as its own (blkid's /dev/disk links, LVM, md); %s",
				file.Name, strings.Join(file.Search, ", "), deploy.GuestDisksRemedy(path)))
		case len(differences) > 0:
			refused = true
			errs = append(errs, fmt.Errorf("guest disks: %s, the rule the host's udev reads, is not this billet's "+
				"(%s), so the host's udev may read what guests write to billet's disks as its own (blkid's "+
				"/dev/disk links, LVM, md); %s", path, strings.Join(differences, "; "), deploy.GuestDisksRemedy(path)))
		default:
			fmt.Fprintf(env.Stdout, "disks    %s keeps guests' disks from the host's udev\n", path)
		}
	}

	links, err := guestNamedLinks(h.devDisk, h.sysBlock, h.marks)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "disks    could not tell whether a /dev/disk link leads to a guest's disk: %v\n", err)
	case len(links) > 0:
		errs = append(errs, fmt.Errorf("guest disks: %s lead to guests' disks under names their bytes chose, made "+
			"before the host's udev read them under billet's rule; a converge of the host role drops them, as do "+
			"`udevadm control --reload` and, each for its class, `udevadm trigger --action=change "+
			"--subsystem-match=block` with `--sysname-match=dm-* --property-match=DM_NAME=billet-*`, "+
			"`--sysname-match=rbd*`, `--sysname-match=loop*` and `--property-match=PARTNAME=billet-thin-data`, then "+
			"`udevadm settle`; an md array or a volume group already assembled from one stays until it is stopped",
			strings.Join(links, ", ")))
	}

	reportGuestNameableMounts(env, h.fstab)

	if h.lvm != nil {
		if err := checkLVMDevices(ctx, env, *h.lvm); err != nil {
			errs = append(errs, err)
		}
	}

	// AND WHAT IT COSTS, said in the upgrade's probe too, where it fails nothing: the plane places
	// an untrusted tier's runner on a Firecracker host only while its node's newest registration
	// said these rules hold (#1761), so a host a rollout left without them takes none.
	switch {
	case refused:
		fmt.Fprintln(env.Stdout, "disks    THIS HOST TAKES NO UNTRUSTED WORK from a control plane and node at wire "+
			"106 or later: an untrusted tier's runner is placed on it only while its node says these rules hold, "+
			"which it says on its next poll once they are installed, with no restart")
	case unread:
		fmt.Fprintln(env.Stdout, "disks    this host may take no untrusted work: from wire 106 its node refuses it "+
			"while it cannot read these rules")
	}

	if failure := errors.Join(errs...); failure != nil {
		if maintenance {
			fmt.Fprintf(env.Stdout, "disks    NOT KEPT (said, not failed, in the upgrade's probe): %v\n", failure)

			return nil
		}

		return failure
	}

	return nil
}

// guestChosenLinkDirs are the /dev/disk directories whose names a disk's own bytes choose: a
// filesystem's or a partition table's UUID or label.
var guestChosenLinkDirs = []string{"by-uuid", "by-label", "by-partuuid", "by-partlabel"}

// guestNamedLinks lists each link in those directories that leads to a guest's disk, judged
// by where it leads, never by its name: a guest's table may name a partition as the pool's
// are named. A link or a device that could not be read is an error, never a host's disk.
func guestNamedLinks(devDisk, sysBlock, marks string) ([]string, error) {
	var out []string

	for _, dir := range guestChosenLinkDirs {
		entries, err := os.ReadDir(filepath.Join(devDisk, dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}

		for _, entry := range entries {
			target, err := os.Readlink(filepath.Join(devDisk, dir, entry.Name()))
			if err != nil {
				return nil, err
			}
			guest, err := guestDisk(sysBlock, marks, filepath.Base(target), dir == "by-uuid" || dir == "by-label")
			if err != nil {
				return nil, fmt.Errorf("/dev/disk/%s/%s: %w", dir, entry.Name(), err)
			}
			if guest {
				out = append(out, "/dev/disk/"+dir+"/"+entry.Name())
			}
		}
	}

	return out, nil
}

// guestDisk answers whether the block device name carries what a guest's bytes chose: an RBD
// device, a device-mapper device billet named, a loop over one, an EBS cache volume its node
// marked in marks, or a partition of any of them; and, where fromContent says the question is
// about something read from the device's blocks (a filesystem's UUID or label, an LVM PV's
// label), the pool's data partition, whose blocks are guests' at any offset (its partuuid and
// partlabel are the host drive's GPT's), and any device a device-mapper device billet named
// holds, whose blocks are that device's (measured 2026-12-09: a PV a guest wrote through a
// billet-* linear device was listed by pvs on the loop beneath it, once the scan was kept off
// the dm device).
func guestDisk(sysBlock, marks, name string, fromContent bool) (bool, error) {
	entry := filepath.Join(sysBlock, name)

	if fromContent {
		held, err := heldByBillet(sysBlock, entry)
		if err != nil || held {
			return held, err
		}
	}

	_, err := os.Stat(filepath.Join(entry, "partition"))

	switch {
	case err == nil:
		if fromContent {
			uevent, err := os.ReadFile(filepath.Join(entry, "uevent"))
			if err != nil {
				return false, err
			}
			if slicesContainsLine(string(uevent), "PARTNAME=billet-thin-data") {
				return true, nil
			}
		}

		// A PARTITION'S DISK IS THE DIRECTORY ITS SYSFS ENTRY RESOLVES INTO, resolved before
		// its parent is taken: a lexical ".." would name the class directory instead.
		resolved, err := filepath.EvalSymlinks(entry)
		if err != nil {
			return false, err
		}
		name = filepath.Base(filepath.Dir(resolved))
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}

	switch {
	case strings.HasPrefix(name, "rbd"):
		return true, nil
	case strings.HasPrefix(name, "dm-"):
		return billetDM(sysBlock, name)
	case strings.HasPrefix(name, "loop"):
		backing, err := os.ReadFile(filepath.Join(sysBlock, name, "loop", "backing_file"))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		dm := filepath.Base(strings.TrimSuffix(strings.TrimSpace(string(backing)), " (deleted)"))
		if !strings.HasPrefix(dm, "dm-") {
			return false, nil
		}

		return billetDM(sysBlock, dm)
	case strings.HasPrefix(name, "nvme"):
		serial, err := os.ReadFile(filepath.Join(sysBlock, name, "device", "serial"))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		trimmed := strings.ReplaceAll(strings.TrimSpace(string(serial)), " ", "")
		if !strings.HasPrefix(trimmed, "vol") || marks == "" {
			return false, nil
		}

		return markedVolume(marks, trimmed)
	}

	return false, nil
}

// markedVolume reports whether marks holds a mark named serial, read through the marks'
// own root so a serial, which the device reports, never names a file outside it.
func markedVolume(marks, serial string) (bool, error) {
	dir, err := os.OpenRoot(marks)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer dir.Close()

	_, err = dir.Lstat(serial)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

// heldByBillet reports whether a device-mapper device billet named holds the device whose sysfs
// entry is entry: a device none holds has an empty or no holders directory.
func heldByBillet(sysBlock, entry string) (bool, error) {
	holders, err := os.ReadDir(filepath.Join(entry, "holders"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	for _, holder := range holders {
		if !strings.HasPrefix(holder.Name(), "dm-") {
			continue
		}

		billets, err := billetDM(sysBlock, holder.Name())
		if err != nil || billets {
			return billets, err
		}
	}

	return false, nil
}

// billetDM reports whether the device-mapper device name is one billet made: named billet-*,
// and not an LVM logical volume, whose dm name is its volume group's and its own joined by a
// dash, so a host's volume group named billet holds billet-* devices of its own. LVM gives every
// LV a dm uuid beginning LVM-; billet's dmsetup creates name none.
func billetDM(sysBlock, name string) (bool, error) {
	dmName, err := os.ReadFile(filepath.Join(sysBlock, name, "dm", "name"))
	if err != nil {
		return false, err
	}
	if !strings.HasPrefix(strings.TrimSpace(string(dmName)), "billet-") {
		return false, nil
	}

	uuid, err := os.ReadFile(filepath.Join(sysBlock, name, "dm", "uuid"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	return !strings.HasPrefix(string(uuid), "LVM-"), nil
}

// slicesContainsLine reports whether text has line among its lines, each trimmed.
func slicesContainsLine(text, line string) bool {
	for l := range strings.Lines(text) {
		if strings.TrimSpace(l) == line {
			return true
		}
	}

	return false
}

// PrintGuestDisksRule says, on a Firecracker node's host, whether each guest-disks rule the
// host's udev reads is the shipped one: read from this host's own files, never from the
// ledger, as the guard's line is. A host running no Firecracker node prints nothing.
func PrintGuestDisksRule(env cli.Env, cfg *config.Config) {
	if runtime.GOOS != "linux" {
		return
	}

	printGuestDisksRule(env, cfg, deploy.GuestDisksRuleFiles())
}

func printGuestDisksRule(env cli.Env, cfg *config.Config, files []deploy.GuestDisksRuleFile) {
	if cfg == nil || cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return
	}

	for _, file := range files {
		path, differences, err := deploy.JudgeGuestDisksRule(file)

		switch {
		case err != nil:
			fmt.Fprintf(env.Stdout, "guest disks: could not tell whether %s keeps them from this host's probe: %v\n",
				file.Name, err)
		case path == "":
			fmt.Fprintf(env.Stdout, "guest disks: %s is NOT INSTALLED where udev reads it; %s\n", file.Name,
				deploy.GuestDisksRemedy(path))
		case len(differences) > 0:
			fmt.Fprintf(env.Stdout, "guest disks: %s is NOT this billet's (%s); %s\n", path,
				strings.Join(differences, "; "), deploy.GuestDisksRemedy(path))
		default:
			fmt.Fprintf(env.Stdout, "guest disks: kept from this host's udev by %s\n", path)
		}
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

package host

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/billet-dev/billet/internal/idlestopmark"
	"github.com/billet-dev/billet/internal/regularfile"
)

// The server's record of an idle stop, where and how the guard reads it, where the host role renders
// the mount unit of the volume that directory is, and how the guard stats it; a test points each at
// its own.
var (
	guardIdleStopDir   = idlestopmark.Dir
	guardIdleStopRead  = idlestopmark.Read
	guardIdleStopUnits = "/etc/systemd/system"
	guardIdleStopStat  = syscall.Stat
)

// reasonIdleStop is prepare's refusal of a guard while this host's browser deployment may be
// stopping it.
const reasonIdleStop = "idle-stop"

// errIdleStop is hold's refusal of the same.
var errIdleStop = errors.New("this host's browser deployment may be stopping it: the server records an idle stop")

// idleStopRefusal is why a converge may not begin on this host now, "" when it may, and whether
// that is could-not-tell (#2329): the server's record that an idle stop may be under way, written
// before its ledger records the stop and removed only once the ledger records none and a stop has
// had the time to land. Any record refuses, whatever boot it names: a reboot of the guest's own
// proves nothing of a stop EC2 was asked for, and a server that starts holds any record it finds for
// that time before it settles anything. One that cannot be read refuses as could-not-tell, and so
// does none where a volume belongs at the record's directory and is not proved there both before and
// after the read, since an empty mount point, or another volume, says nothing of its record. Nothing
// the record holds is quoted.
//
// ASKED ONLY ONCE THE GUARD IS PUBLISHED: the stop writes its record and then reads the claim its
// node reports, and the guard publishes its claim and then reads the record, so a converge and a
// stop are ordered by one of them seeing the other. Asked before the publication, both could pass.
func idleStopRefusal() (string, bool) {
	// THE VOLUME BEFORE THE READ AND AGAIN AFTER IT: one mounted in between would be proved of an
	// absence read beneath it.
	before, why := recordVolume()

	_, found, err := guardIdleStopRead(guardIdleStopDir)

	switch {
	case err != nil:
		return fmt.Sprintf("the server's record of an idle stop in %s could not be read (%v)", guardIdleStopDir, err),
			true
	case found:
		return fmt.Sprintf("the server records an idle stop in %s, which may yet stop this host", guardIdleStopDir),
			false
	}

	if why != "" {
		return why, true
	}

	after, why := recordVolume()

	switch {
	case why != "":
		return why, true
	case after != before:
		return fmt.Sprintf("what is mounted at %s changed as the server's record of an idle stop was read",
			guardIdleStopDir), true
	}

	return "", false
}

// volumeID is the directory the record is read in, by its device and inode; zero where no volume
// belongs there.
type volumeID struct{ dev, ino string }

// recordVolume identifies the volume that belongs at the record's directory, zero where none does, or
// says why it is not proved there: the host role renders a mount unit for it (its name systemd's
// escape of the path) and a server unit that requires that one.
func recordVolume() (volumeID, string) {
	name := mountUnit(guardIdleStopDir)
	unit := filepath.Join(guardIdleStopUnits, name)

	body, err := regularfile.ReadFile(unit, unitLimit, regularfile.Options{})
	if errors.Is(err, fs.ErrNotExist) {
		return volumeID{}, unitRequired(name)
	}

	if err != nil {
		return volumeID{}, fmt.Sprintf("the mount unit %s could not be read (%v)", unit, err)
	}

	unmounted := fmt.Sprintf("the volume %s names is not mounted at %s, so its record of an idle stop could not be "+
		"read; mount it (systemctl start %s)", unit, guardIdleStopDir, name)

	var here, parent, device syscall.Stat_t

	if err := guardIdleStopStat(guardIdleStopDir, &here); errors.Is(err, fs.ErrNotExist) {
		return volumeID{}, unmounted
	} else if err != nil {
		return volumeID{}, fmt.Sprintf("what is mounted at %s could not be read (%v)", guardIdleStopDir, err)
	}

	if err := guardIdleStopStat(filepath.Dir(guardIdleStopDir), &parent); err != nil {
		return volumeID{}, fmt.Sprintf("what is mounted at %s could not be read (%v)", guardIdleStopDir, err)
	}

	if here.Dev == parent.Dev {
		return volumeID{}, unmounted
	}

	// THE VERY DEVICE THE UNIT NAMES, where it is the role's shape: an ext4 filesystem's device is its
	// block device's. A unit of an operator's own may name a filesystem of which that is not so, and is
	// held to a mount point alone.
	what, kind := unitValue(body, "What"), unitValue(body, "Type")
	if kind == "ext4" && filepath.IsAbs(what) {
		if err := guardIdleStopStat(what, &device); err != nil {
			return volumeID{}, fmt.Sprintf("the volume %s names could not be read (%v), so what is mounted at %s is "+
				"not proved to be it", unit, err, guardIdleStopDir)
		}

		if here.Dev != device.Rdev {
			return volumeID{}, fmt.Sprintf("what is mounted at %s is not the volume %s names, whose record of an "+
				"idle stop could not be read", guardIdleStopDir, unit)
		}
	}

	return volumeID{dev: fmt.Sprint(here.Dev), ino: fmt.Sprint(here.Ino)}, ""
}

// unitLimit bounds a unit file the guard reads.
const unitLimit = 64 << 10

// unitRequired is why a missing mount unit name proves nothing, "" when it proves no volume belongs
// there: the installed server unit still requires it.
func unitRequired(name string) string {
	unit := filepath.Join(guardIdleStopUnits, serverUnit)

	body, err := regularfile.ReadFile(unit, unitLimit, regularfile.Options{})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return fmt.Sprintf("whether the server requires a volume at %s could not be read (%s: %v)", guardIdleStopDir,
			unit, err)
	}

	for line := range strings.Lines(string(body)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Requires="); ok && slices.Contains(strings.Fields(v), name) {
			return fmt.Sprintf("%s requires %s, which is not there, so whether its volume records an idle stop could "+
				"not be read", unit, name)
		}
	}

	return ""
}

// unitValue is the last value body gives key, "" where it gives none.
func unitValue(body []byte, key string) string {
	value := ""

	for line := range strings.Lines(string(body)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			value = strings.TrimSpace(v)
		}
	}

	return value
}

// mountUnit is the name of a mount unit at dir, as the host role writes it (ledger-mount-name.yml):
// the path without its outer slashes, each hyphen escaped and each slash a hyphen.
func mountUnit(dir string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.Trim(dir, "/"), "-", `\x2d`), "/", "-") + ".mount"
}

// idleStopNext is what an operator does about an idle stop that keeps a converge out.
const idleStopNext = "wait for the server to settle it (its log, loop=\"idle stop\", says when the host's record " +
	"is removed), or, with the server stopped and no stop of EC2's still to land (none was asked, or the host has " +
	"stopped and started since), remove " + idlestopmark.Dir + "/" + idlestopmark.FileName

// withdrawGuard removes the guard this invocation has just published, through the root's
// descriptor, when it may not begin after all.
func withdrawGuard(root *txLock) error {
	dir, shape, err := openGuardForMutation(root)
	if err != nil {
		return err
	}

	if dir == nil || shape.Kind != claimGuard {
		return fmt.Errorf("the guard just published is no longer the claim (%s); it is left", shape)
	}

	defer func() { _ = dir.Close() }()

	return removeGuardAt(root, dir)
}

// refuseUnderIdleStop withdraws a guard just published and answers why, when an idle stop may be
// stopping this host; nil when the converge may begin.
func refuseUnderIdleStop(root *txLock) error {
	why, unknown := idleStopRefusal()
	if why == "" {
		return nil
	}

	if err := withdrawGuard(root); err != nil {
		return fmt.Errorf("%s; and the guard just published could not be withdrawn: %w", why, err)
	}

	if unknown {
		return fmt.Errorf("could not tell whether an idle stop may stop this host: %s; no guard is held", why)
	}

	return fmt.Errorf("%w: %s; no guard is held. Next: %s", errIdleStop, why, idleStopNext)
}

// refuseKeptUnderIdleStop answers why a guard its holder already has may not be taken up again now,
// nil when it may: an acquisition interrupted between its publication and its check leaves a guard
// its holder's retry would otherwise take up unchecked. The guard is KEPT, since a stop that finds it
// undoes itself, and it may be a converge's under way.
func refuseKeptUnderIdleStop() error {
	why, unknown := idleStopRefusal()

	switch {
	case why == "":
		return nil
	case unknown:
		return fmt.Errorf("could not tell whether an idle stop may stop this host: %s; the guard is kept", why)
	}

	return fmt.Errorf("%w: %s; the guard is kept. Next: %s", errIdleStop, why, idleStopNext)
}

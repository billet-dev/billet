package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/idlestopmark"
)

// The server's record of an idle stop, where and how the guard reads it, where the host role renders
// the mount unit of the volume that directory is, and how the guard stats it; a test points each at
// its own.
var (
	guardIdleStopDir   = idlestopmark.Dir
	guardIdleStopRead  = idlestopmark.Read
	guardIdleStopUnits = "/etc/systemd/system"
	guardIdleStopStat  = syscall.Stat
	guardUptimeFile    = "/proc/uptime"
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
// does none where a volume belongs at the record's directory and nothing is mounted there before the
// read or after it, while a stop asked before this boot may yet land, since an empty mount point says
// nothing of its record. Nothing the record holds is quoted.
//
// ASKED ONLY ONCE THE GUARD IS PUBLISHED: the stop writes its record and then reads the claim its
// node reports, and the guard publishes its claim and then reads the record, so a converge and a
// stop are ordered by one of them seeing the other. Asked before the publication, both could pass.
func idleStopRefusal() (string, bool) {
	// THE VOLUME BEFORE THE READ AND AGAIN AFTER IT: one mounted in between would be proved of an
	// absence read beneath it.
	why := volumeUnmounted()

	_, found, err := guardIdleStopRead(guardIdleStopDir)

	switch {
	case err != nil:
		return fmt.Sprintf("the server's record of an idle stop in %s could not be read (%v)", guardIdleStopDir, err),
			true
	case found:
		return fmt.Sprintf("the server records an idle stop in %s, which may yet stop this host", guardIdleStopDir),
			false
	}

	if why == "" {
		why = volumeUnmounted()
	}

	return why, why != ""
}

// volumeUnmounted is why finding no record proves nothing, "" when it may: the host role renders a
// mount unit for the volume the record's directory is on (its name systemd's escape of the path), and
// nothing is mounted there. Which volume is mounted is the role's to prove (ledger-mount.yml), and a
// host with no such unit is asked nothing.
//
// ONLY WHILE A STOP ASKED BEFORE THIS BOOT MAY YET LAND: a server never runs without the volume it
// requires, so on a boot that never mounted it any stop was asked before, and lands within its time of
// the boot or not at all. Past that the converge goes on, since it is what mounts the volume: the role
// writes the unit before it starts it, so an adoption whose mount failed leaves this same host. A
// volume mounted this boot and unmounted by hand after a stop was asked passes too (#2413).
func volumeUnmounted() string {
	name := mountUnit(guardIdleStopDir)
	unit := filepath.Join(guardIdleStopUnits, name)

	switch _, err := os.Lstat(unit); {
	case errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return fmt.Sprintf("whether a volume belongs at %s could not be read (%s: %v)", guardIdleStopDir, unit, err)
	}

	var here, parent syscall.Stat_t

	err := guardIdleStopStat(guardIdleStopDir, &here)
	if err == nil {
		err = guardIdleStopStat(filepath.Dir(guardIdleStopDir), &parent)
	}

	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("whether a volume is mounted at %s could not be read (%v)", guardIdleStopDir, err)
	case err == nil && here.Dev != parent.Dev:
		return ""
	}

	switch up, err := uptime(); {
	case err != nil:
		return fmt.Sprintf("the volume %s names is not mounted at %s, and how long this host has been up could not "+
			"be read (%v), so an idle stop asked before its boot may yet stop it", unit, guardIdleStopDir, err)
	case up < idlestopmark.LandWithin:
		return fmt.Sprintf("the volume %s names is not mounted at %s, so its record of an idle stop could not be "+
			"read, and one asked before this boot may yet stop this host; run again once it has been up %s, or "+
			"mount it (systemctl start %s)", unit, guardIdleStopDir, idlestopmark.LandWithin, name)
	}

	return ""
}

// uptime is how long this host has been up, as the kernel says.
func uptime() (time.Duration, error) {
	body, err := os.ReadFile(guardUptimeFile)
	if err != nil {
		return 0, err
	}

	first, _, _ := strings.Cut(strings.TrimSpace(string(body)), " ")

	up, err := time.ParseDuration(first + "s")
	if err != nil || up < 0 {
		return 0, fmt.Errorf("%s is not an uptime", guardUptimeFile)
	}

	return up, nil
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

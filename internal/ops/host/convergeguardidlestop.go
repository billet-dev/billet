package host

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/idlestopmark"
)

// The server's record of an idle stop, where and how the guard reads it, and where the kernel says
// which boot this is and how long it has been up; a test points each at its own.
var (
	guardIdleStopDir  = idlestopmark.Dir
	guardIdleStopRead = idlestopmark.Read
	guardBootFile     = "/proc/sys/kernel/random/boot_id"
	guardUptimeFile   = "/proc/uptime"
)

// reasonIdleStop is prepare's refusal of a guard while this host's browser deployment may be
// stopping it.
const reasonIdleStop = "idle-stop"

// errIdleStop is hold's refusal of the same.
var errIdleStop = errors.New("this host's browser deployment may be stopping it: the server records an idle stop")

// idleStopRefusal is why a converge may not begin on this host now, "" when it may, and whether
// that is could-not-tell (#2329): the server's record that an idle stop may be under way, written
// before its ledger records the stop and removed only once the ledger records none and a stop has
// had the time to land. One that cannot be read refuses as could-not-tell. None is no stop: its
// directory is on the root disk and no volume's, so nothing hides it (#2413). Nothing the record holds
// is quoted.
//
// A RECORD OF AN EARLIER BOOT IS SPENT ONCE THIS ONE HAS OUTLIVED A LANDING, and admits the converge:
// no server asks EC2 for a stop while a record is there, so that stop was asked before this boot and
// has landed or never will. The converge may be what lets the server settle it, as on a host whose state
// volume did not mount and whose server cannot start. Until then it refuses, since a reboot of the
// guest's own proves nothing of a stop EC2 was asked for; and a record of this boot always refuses.
//
// ASKED ONLY ONCE THE GUARD IS PUBLISHED: the stop writes its record and then reads the claim its
// node reports, and the guard publishes its claim and then reads the record, so a converge and a
// stop are ordered by one of them seeing the other. Asked before the publication, both could pass.
func idleStopRefusal() (string, bool) {
	m, found, err := guardIdleStopRead(guardIdleStopDir)

	switch {
	case err != nil:
		return fmt.Sprintf("the server's record of an idle stop in %s could not be read (%v)", guardIdleStopDir, err),
			true
	case !found:
		return "", false
	}

	recorded := fmt.Sprintf("the server records an idle stop in %s, which may yet stop this host", guardIdleStopDir)

	boot, err := os.ReadFile(guardBootFile)
	if err != nil {
		return fmt.Sprintf("%s: which boot this is could not be read (%v)", recorded, err), true
	}

	if this := strings.TrimSpace(string(boot)); !idlestopmark.IsBoot(this) {
		return recorded + ": which boot this is could not be read (" + guardBootFile + " holds no boot id)", true
	} else if m.BootID == this {
		return recorded, false
	}

	switch up, err := uptime(); {
	case err != nil:
		return fmt.Sprintf("%s: it may have been asked before this boot, and how long this host has been up could not be read (%v)",
			recorded, err), true
	case up < idlestopmark.LandWithin:
		return fmt.Sprintf("%s: it may have been asked before this boot; run again once this host has been up %s", recorded,
			idlestopmark.LandWithin), false
	}

	return "", false
}

// uptimeShape is the kernel's uptime: seconds and hundredths, and no other form a duration takes.
var uptimeShape = regexp.MustCompile(`^\d+\.\d{2}$`)

// uptime is how long this host has been up, as the kernel says.
func uptime() (time.Duration, error) {
	body, err := os.ReadFile(guardUptimeFile)
	if err != nil {
		return 0, err
	}

	first, _, _ := strings.Cut(strings.TrimSpace(string(body)), " ")

	up, err := time.ParseDuration(first + "s")
	if err != nil || !uptimeShape.MatchString(first) {
		return 0, fmt.Errorf("%s is not an uptime", guardUptimeFile)
	}

	return up, nil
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

// admitNext is what a guard with no id needs before anything acts under it.
const admitNext = "its holder runs `billet converge-guard prepare --validate --holder H --json` first"

// publishUnadmitted publishes a guard that has yet to read the idle stop's record: WITHOUT ITS ID,
// token or preparation window, so an acquisition that ends here leaves a guard nobody can name
// (#2406). A run that names its guard is not asked about an idle stop, and this one never was.
func publishUnadmitted(root *txLock, record guardRecord) error {
	record.ID, record.Token, record.Preparing = "", "", false

	return publishGuard(root, record)
}

// admitGuard gives the guard this invocation has just published its whole record, durably, once no
// idle stop keeps it out. One it could not is kept, with no id unless only its flushes failed, and its
// holder's next prepare is asked and finishes it, the temporary a failed write leaves removed first.
func admitGuard(root *txLock, record guardRecord) error {
	dir, shape, err := openGuardForMutation(root)
	if err != nil {
		return err
	}

	if dir == nil || shape.Kind != claimGuard {
		return fmt.Errorf("the guard just published is no longer the claim (%s); it is left", shape)
	}

	defer func() { _ = dir.Close() }()

	if err := rewriteGuardRecord(root, dir, record); err != nil {
		return fmt.Errorf("the guard is held, and could not be given its id durably: %w; its holder "+
			"finishes it with `billet converge-guard prepare --validate --holder H --json`, or, where that answers "+
			"preparing and this run's token was lost, gives it up with `billet converge-guard release --holder H` "+
			"and begins again", err)
	}

	return nil
}

// carriesTransaction says a guard holds a transaction whose pointer names a recovery directory with a
// journal this billet reads, by the takeover's own judgement; anything less is no evidence.
func carriesTransaction(root *txLock, pointer bool, target string) bool {
	if !pointer {
		return false
	}

	_, err := validateRecoveryUnder(root.dir, target)

	return err == nil
}

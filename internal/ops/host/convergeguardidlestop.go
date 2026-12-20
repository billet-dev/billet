package host

import (
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/idlestopmark"
)

// The server's record of an idle stop, where and how the guard reads it; a test points each at its
// own.
var (
	guardIdleStopDir  = idlestopmark.Dir
	guardIdleStopRead = idlestopmark.Read
)

// reasonIdleStop is prepare's refusal of a guard while this host's browser deployment may be
// stopping it.
const reasonIdleStop = "idle-stop"

// errIdleStop is hold's refusal of the same.
var errIdleStop = errors.New("this host's browser deployment may be stopping it: the server records an idle stop")

// idleStopRefusal is why a converge may not begin on this host now, "" when it may, and whether
// that is could-not-tell (#2329): the server's record that an idle stop may be under way, written
// before its ledger records the stop and removed only once the ledger records none. Any record
// refuses, whatever boot it names: a reboot of the guest's own proves nothing of a stop EC2 was asked
// for, and the server's first pass after a boot settles a stop by its ledger and removes the record,
// as that pass does by the same rule. One that cannot be read refuses as could-not-tell. Nothing the
// record holds is quoted.
//
// ASKED ONLY ONCE THE GUARD IS PUBLISHED: the stop writes its record and then reads the claim its
// node reports, and the guard publishes its claim and then reads the record, so a converge and a
// stop are ordered by one of them seeing the other. Asked before the publication, both could pass.
func idleStopRefusal() (string, bool) {
	_, found, err := guardIdleStopRead(guardIdleStopDir)

	switch {
	case err != nil:
		return fmt.Sprintf("the server's record of an idle stop in %s could not be read (%v)", guardIdleStopDir, err),
			true
	case !found:
		return "", false
	}

	return fmt.Sprintf("the server records an idle stop in %s, which may yet stop this host", guardIdleStopDir), false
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

package host

import (
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/idlestopmark"
)

// The server's record of an idle stop, where and how the guard reads it, and this boot's id; a test
// points each at its own.
var (
	guardIdleStopDir  = idlestopmark.Dir
	guardIdleStopRead = idlestopmark.Read
	guardIdleStopBoot = idlestopmark.BootID
)

// reasonIdleStop is prepare's refusal of a guard while this host's browser deployment may be
// stopping it.
const reasonIdleStop = "idle-stop"

// errIdleStop is hold's refusal of the same.
var errIdleStop = errors.New("this host's browser deployment may be stopping it (an idle stop is recorded on this boot)")

// idleStopRefusal is why a converge may not begin on this host now, "" when it may (#2329): the
// server's record that an idle stop may be under way, written before its ledger records the stop
// and removed only once it no longer does, on this boot, which is the one a stop EC2 was asked for
// can land on. A record of another boot is the stop of a host that has since started again. One that
// cannot be read, or a boot that cannot, is could-not-tell, and refuses.
//
// ASKED ONLY ONCE THE GUARD IS PUBLISHED: the stop writes its record and then reads the claim its
// node reports, and the guard publishes its claim and then reads the record, so a converge and a
// stop are ordered by one of them seeing the other. Asked before the publication, both could pass.
func idleStopRefusal() (string, bool) {
	mark, found, err := guardIdleStopRead(guardIdleStopDir)

	switch {
	case err != nil:
		return fmt.Sprintf("the server's record of an idle stop in %s could not be read (%v)", guardIdleStopDir, err),
			true
	case !found:
		return "", false
	}

	boot, err := guardIdleStopBoot()
	if err != nil {
		return fmt.Sprintf("an idle stop is recorded in %s, and this boot's id could not be read to tell whether "+
			"it is this boot's (%v)", guardIdleStopDir, err), true
	}

	if mark.BootID != boot {
		return "", false
	}

	return fmt.Sprintf("an idle stop of %s began at %s on this boot and may yet stop the host; it is settled by "+
		"the server once the stop ends, or once it is up a few minutes after a stop that did not land",
		mark.Instance, mark.BeganAt), false
}

// idleStopNext is what an operator does about an idle stop that keeps a converge out.
const idleStopNext = "wait for the server to settle it (its log, loop=\"idle stop\", says when the stop " +
	"ends), or, with the server stopped and no stop asked of EC2, remove " + idlestopmark.Dir + "/" +
	idlestopmark.FileName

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

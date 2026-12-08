// Package guestmicrovm is billet's agent in a Lambda MicroVM's guest (ADR-057, #1583):
// the proof that the MicroVM a session is about to run in is a fork of its own, made by
// its restore from the image's snapshot, before anything of the session's is made.
//
// A MicroVM starts from a snapshot taken after its image's `/ready` hook answered, so
// everything alive at the capture (this agent among it) runs again, the same, in every
// MicroVM. ADR-042's rule holds here as on a Firecracker node: nothing of a session is
// made, and no browser starts, until the fork it runs on is proved its own. The proof
// counts from a look the agent takes at `/ready`, the last point a guest can count from,
// and reads two things the guest cannot write: Amazon's system generation counter
// (/dev/sysgenid's page, which a restore adds one to, measured 2026-12-08), and the
// kernel's own log, where a restore's reseed of the random number generator is one
// record of the kernel's facility (measured: exactly one, before `/run`). A record a
// process writes to /dev/kmsg, root's included, is never the kernel's facility
// (internal/kmsg); the counter's page is mapped read-only, and whether Amazon's driver
// offers a process any way to move the counter was not measured, which is why the proof
// requires the kernel's reseed beside it and never the counter alone.
//
// EVERY FAILURE REFUSES. A value missing or unreadable, a log with a gap since the look,
// a count other than one, a snapshot other than the look's: each is could-not-tell or no,
// never yes, and what the kernel has not delivered yet is waited for within a bound.
//
// A LEAF: the standard library, x/sys/unix and kmsg.
package guestmicrovm

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/kmsg"
)

// The refusals of a proof. Each is a refusal: no session starts on it.
var (
	// ErrCouldNotTell is a proof something it reads could not be read whole: the counter,
	// the kernel's log, a gap or an overrun in it since the look, the CPU's model.
	ErrCouldNotTell = errors.New("guestmicrovm: could not tell whether this MicroVM is a fork of its own")
	// ErrNoFork is a proof that found no fork of its own within its bound: the counter as
	// at the look, or no reseed logged since it.
	ErrNoFork = errors.New("guestmicrovm: no fork of this MicroVM's own was found since the look")
	// ErrNotOneFork is a proof that found other than exactly one fork since the look: the
	// counter moved by more than one, or more than one reseed was logged.
	ErrNotOneFork = errors.New("guestmicrovm: other than one fork was found since the look")
	// ErrOtherSnapshot is a proof whose kernel's log up to the look is not the look's: the
	// MicroVM was not restored from the snapshot the look was taken in.
	ErrOtherSnapshot = errors.New("guestmicrovm: this MicroVM is not of the snapshot its look was taken in")
)

// Source is what a proof reads, each a read of the kernel's own state: the system
// generation counter, the kernel's log, and the CPU's model.
type Source struct {
	Generation func() (uint32, error)
	Log        func() (kmsg.Log, error)
	CPU        func() (string, error)
}

// Look is what a proof counts from: the counter, the kernel's log's last record, and the
// snapshot as the records up to it and the CPU's model name it.
type Look struct {
	Generation uint32
	Seq        uint64
	Snapshot   string
}

// Proof is a fork proved this MicroVM's own: the counter it read, the one reseed the
// kernel logged since the look (which the node compares across MicroVMs of one snapshot:
// two restores never log theirs at one microsecond), and the snapshot it is of.
type Proof struct {
	Generation uint32
	Fork       kmsg.Record
	Snapshot   string
}

// TakeLook takes the look a proof counts from. A look that cannot be taken whole is an
// error: the caller answers its hook with an error, so no snapshot is taken from it.
func TakeLook(src Source) (Look, error) {
	gen, err := src.Generation()
	if err != nil {
		return Look{}, fmt.Errorf("%w: the generation counter: %w", ErrCouldNotTell, err)
	}

	// A COUNTER READ AS ZERO IS NONE READ: the lineage a MicroVM starts from is itself a
	// restore (1 at every look measured), and a zero is what a missing page reads.
	if gen == 0 {
		return Look{}, fmt.Errorf("%w: the generation counter reads 0", ErrCouldNotTell)
	}

	log, err := src.Log()
	if err != nil {
		return Look{}, fmt.Errorf("%w: the kernel's log: %w", ErrCouldNotTell, err)
	}

	// A LOG READ WHOLE, from its first record: the snapshot is named by every record of
	// the kernel's own up to the look.
	if !log.Read || log.Lost || log.First != 0 {
		return Look{}, fmt.Errorf("%w: the kernel's log was not read whole", ErrCouldNotTell)
	}

	cpu, err := src.CPU()
	if err != nil || cpu == "" {
		return Look{}, fmt.Errorf("%w: the CPU's model: %w", ErrCouldNotTell, errors.Join(err, errEmpty(cpu)))
	}

	return Look{Generation: gen, Seq: log.Last, Snapshot: snapshot(log.Records, log.Last, cpu)}, nil
}

func errEmpty(s string) error {
	if s == "" {
		return errors.New("empty")
	}

	return nil
}

// snapshot names the snapshot a MicroVM runs from: its CPU's model, the look's last
// record, and the kernel's own records up to it, each by its sequence number, its time
// and its message. Two MicroVMs of one snapshot share every record up to its look; two
// snapshots of CPU generations do not (their boots logged apart, measured 2026-12-08).
// Two image versions on one CPU generation may share it (their boot ids did): the node
// names a snapshot by its image version beside it.
func snapshot(records []kmsg.Record, seq uint64, cpu string) string {
	h := sha256.New()

	var n [8]byte

	field := func(b []byte) {
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}

	field([]byte(cpu))

	binary.BigEndian.PutUint64(n[:], seq)
	h.Write(n[:])

	for _, r := range records {
		if r.Seq > seq {
			break
		}

		binary.BigEndian.PutUint64(n[:], r.Seq)
		h.Write(n[:])
		binary.BigEndian.PutUint64(n[:], r.Micros)
		h.Write(n[:])
		field([]byte(r.Message))
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Prove proves this MicroVM is a fork of its own since look: the counter exactly one
// past the look's, the kernel's log held whole since the look with exactly one reseed
// of the kernel's in it, and the log up to the look the look's snapshot. What the kernel
// has not delivered yet (the counter as at the look, no reseed logged) is read again
// every poll, until wait has passed.
func Prove(ctx context.Context, src Source, look Look, wait, poll time.Duration) (Proof, error) {
	deadline := time.Now().Add(wait)

	for {
		p, again, err := proveOnce(src, look)
		if !again {
			return p, err
		}

		if !time.Now().Before(deadline) {
			return Proof{}, err
		}

		t := time.NewTimer(poll)

		select {
		case <-ctx.Done():
			t.Stop()

			return Proof{}, fmt.Errorf("%w: %w", ErrCouldNotTell, ctx.Err())
		case <-t.C:
		}
	}
}

// proveOnce is one read of the proof: its answer, and whether it is one the kernel may
// still change (worth reading again).
func proveOnce(src Source, look Look) (Proof, bool, error) {
	gen, err := src.Generation()
	if err != nil {
		return Proof{}, false, fmt.Errorf("%w: the generation counter: %w", ErrCouldNotTell, err)
	}

	if gen == 0 {
		return Proof{}, false, fmt.Errorf("%w: the generation counter reads 0", ErrCouldNotTell)
	}

	// THE COUNTER, AS A RESTORE MOVES IT: one past the look, counted past 32 bits so a
	// look at the counter's last value never makes a zero one past it. As at the look is
	// no fork yet, which a moment may change; anything else is not one fork, which none
	// does.
	forked := uint64(gen) == uint64(look.Generation)+1

	if gen != look.Generation && !forked {
		return Proof{}, false, fmt.Errorf("%w: the generation counter reads %d, and %d at the look", ErrNotOneFork,
			gen, look.Generation)
	}

	log, err := src.Log()
	if err != nil {
		return Proof{}, false, fmt.Errorf("%w: the kernel's log: %w", ErrCouldNotTell, err)
	}

	// EVERY RECORD SINCE THE LOOK, AND THE LOOK'S OWN: a gap or an overrun is a reseed
	// that may have been lost, or a second one, and the records up to the look name the
	// snapshot.
	if !log.Read || log.Lost || log.First != 0 {
		return Proof{}, false, fmt.Errorf("%w: the kernel's log was not read whole since the look", ErrCouldNotTell)
	}

	cpu, err := src.CPU()
	if err != nil || cpu == "" {
		return Proof{}, false, fmt.Errorf("%w: the CPU's model: %w", ErrCouldNotTell, errors.Join(err, errEmpty(cpu)))
	}

	if snapshot(log.Records, look.Seq, cpu) != look.Snapshot {
		return Proof{}, false, ErrOtherSnapshot
	}

	var forks []kmsg.Record

	for _, r := range log.Records {
		if r.Seq > look.Seq && r.Message == kmsg.ForkReseed {
			forks = append(forks, r)
		}
	}

	switch {
	case len(forks) > 1:
		return Proof{}, false, fmt.Errorf("%w: the kernel logged %d reseeds since the look", ErrNotOneFork, len(forks))
	case !forked:
		// THE COUNTER AS AT THE LOOK, a reseed logged or not: it may not have moved yet.
		return Proof{}, true, fmt.Errorf("%w: the generation counter is as at the look", ErrNoFork)
	case len(forks) == 0:
		// A FORK SEEN BEFORE THE RESEED: the counter moved, and the kernel has not
		// logged its reseed, which nothing may be drawn before.
		return Proof{}, true, fmt.Errorf("%w: the kernel logged no reseed since the look", ErrNoFork)
	}

	return Proof{Generation: gen, Fork: forks[0], Snapshot: look.Snapshot}, false, nil
}

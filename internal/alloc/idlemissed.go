package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// The kinds of thing a host that stops when idle misses (#2256).
const (
	// IdleMissedWake is a scheduled wake whose start kept failing.
	IdleMissedWake = "wake"
	// IdleMissedKeepAlive is keep-alive slots overdue when a control plane began.
	IdleMissedKeepAlive = "keep_alive"
)

// IdleMissedKept is how long what was missed is kept and shown.
const IdleMissedKept = 30 * 24 * time.Hour

// idleAlertRule is the rule an idle deployment's notices are owed under: no rule of
// server.alerts names what it misses, so every destination is told.
const idleAlertRule = "idle-stop"

// IdleMissed is one thing a host that stops when idle missed.
type IdleMissed struct {
	Kind string
	// Ref names it among its kind: a wake by its schedule's name, late slots by the moment
	// they were counted up to.
	Ref string
	// Missed is how many.
	Missed int64
	// DueAt is when the wake, or the earliest slot, was due; zero for a wake whose record did
	// not say.
	DueAt time.Time
	// ErrorCode is the code AWS gave for a wake's failure, "" where it gave none billet repeats.
	ErrorCode string
	FoundAt   time.Time
}

// IdleMissedReport is what a deployment's host missed lately, the newest first, and how the last
// reads of its dead-letter queue went: when it was last read to its end, and when a read after that
// failed, each zero for none.
type IdleMissedReport struct {
	Missed                 []IdleMissed
	QueueRead, QueueFailed time.Time
}

// RecordFailedWake records that the wake scheduled as schedule could not start the host, and owes
// each of notices, in one transaction. It answers false, owing nothing, for one already recorded.
//
// NOTHING IS OWED WHILE AN IDLE STOP IS RECORDED (ErrIdleStopUnderWay): its last look at what is
// owed may be past, and a notice written behind it would wait for the next wake.
func (a *Allocator) RecordFailedWake(ctx context.Context, schedule string, due time.Time, code string,
	notices []AlertNotice,
) (bool, error) {
	var recorded bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		recorded, err = a.recordMissedTx(ctx, state.WriteQueries(tx), IdleMissed{Kind: IdleMissedWake, Ref: schedule,
			Missed: 1, DueAt: due, ErrorCode: code}, notices)

		return err
	})

	return recorded, err
}

// RecordLateKeepAlives counts the keep-alive slots that were overdue when this control plane began:
// due after the last KeepAlivesServed and at or before upto, and either still waiting or fired
// lateAfter or more after they were due, by this process or by one that ended before it counted
// them. One still waiting that was refused for room within lateAfter of when it was due is not among
// them: a control plane was up for it. A slot the deployment's cap held as a stop began is counted from
// when the cap had room (IdleStopPlan.HeldRoom), not from when it was due. It records them with the
// notices they are told in and moves the count on, in one transaction, so a slot is counted once however
// many starts find it waiting, and again only where a later stop left it held past its room. A deployment that never served any while this was kept counts none: what
// came due before is not known to have been missed. It refuses with ErrIdleStopUnderWay as
// RecordFailedWake does.
func (a *Allocator) RecordLateKeepAlives(ctx context.Context, upto time.Time, lateAfter time.Duration,
	notices func(late IdleMissed) ([]AlertNotice, error),
) (IdleMissed, error) {
	var late IdleMissed

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		late = IdleMissed{Kind: IdleMissedKeepAlive, Ref: ts(upto)}
		q := state.WriteQueries(tx)

		if err := noIdleStopTx(ctx, q); err != nil {
			return err
		}

		reads, err := q.ReadIdleMissedReads(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read how far keep-alive slots were counted: %w", err)
		}

		if reads.SlotsThrough == "" {
			return slotsThroughTx(ctx, q, upto)
		}

		// THE CAP HAD ROOM BEFORE THIS CONTROL PLANE BEGAN, by more than a wake on time leaves: what a stop
		// left held for it is late too.
		room := endedStamp(reads.HeldRoom)
		held := reads.HeldRoom != "" && !upto.Before(room)

		after := reads.SlotsThrough
		if held {
			after = ""
		}

		waiting, err := q.ListWaitingKeepAliveSlots(ctx, ledgerdb.ListWaitingKeepAliveSlotsParams{
			After: after, Upto: ts(upto)})
		if err != nil {
			return fmt.Errorf("alloc: list the keep-alive slots waiting: %w", err)
		}

		for _, w := range waiting {
			slot, refused := parseStamp(w.Slot), endedStamp(w.RefusedAt)
			if slot.IsZero() {
				return fmt.Errorf("%w: when a keep-alive slot was due", ErrIdleUnreadable)
			}

			// TRIED ON TIME, AND REFUSED FOR ROOM, by a control plane that was up for it (#2535). A
			// refusal from before the slot is the one it is a retry of, or has no time that can be read.
			if w.Slot > reads.SlotsThrough && !refused.IsZero() && !refused.Before(slot) && refused.Sub(slot) < lateAfter {
				continue
			}

			late.Missed++

			if late.DueAt.IsZero() {
				late.DueAt = slot
			}
		}

		fired, err := q.ListFiredKeepAliveSlots(ctx, ledgerdb.ListFiredKeepAliveSlotsParams{
			After: reads.SlotsThrough, Upto: ts(upto)})
		if err != nil {
			return fmt.Errorf("alloc: list the keep-alive slots fired: %w", err)
		}

		for _, r := range fired {
			slot, firedAt := parseStamp(r.Slot), parseStamp(r.CreatedAt)
			if slot.IsZero() || firedAt.IsZero() {
				return fmt.Errorf("%w: when a keep-alive slot fired", ErrIdleUnreadable)
			}

			if firedAt.Sub(slot) < lateAfter {
				continue
			}

			late.Missed++

			if late.DueAt.IsZero() || slot.Before(late.DueAt) {
				late.DueAt = slot
			}
		}

		if held {
			ran, err := q.ListHeldKeepAliveSlotsFired(ctx, ledgerdb.ListHeldKeepAliveSlotsFiredParams{
				Through: reads.SlotsThrough, Since: ts(room.Add(lateAfter))})
			if err != nil {
				return fmt.Errorf("alloc: list the held keep-alive slots fired: %w", err)
			}

			for _, r := range ran {
				slot := parseStamp(r.Slot)
				if slot.IsZero() {
					return fmt.Errorf("%w: when a keep-alive slot fired", ErrIdleUnreadable)
				}

				late.Missed++

				if late.DueAt.IsZero() || slot.Before(late.DueAt) {
					late.DueAt = slot
				}
			}
		}

		if late.Missed > 0 {
			owed, err := notices(late)
			if err != nil {
				return err
			}

			if _, err := a.recordMissedTx(ctx, q, late, owed); err != nil {
				return err
			}
		}

		return slotsThroughTx(ctx, q, upto)
	})

	return late, err
}

// KeepAlivesServed records that this control plane runs, so a slot due by now is its to fire and
// is not counted as overdue at a later start, whatever it then waits for (the deployment's window,
// room). It refuses with ErrIdleStopUnderWay while a stop is recorded, whose own word on the slots it
// leaves held (servedToStopTx) this would clear.
func (a *Allocator) KeepAlivesServed(ctx context.Context) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := noIdleStopTx(ctx, q); err != nil {
			return err
		}

		return slotsThroughTx(ctx, q, a.now())
	})
}

// servedLately is how recent KeepAlivesServed's last word is where a control plane that has counted what it
// found late is running, which writes it every five minutes.
const servedLately = 10 * time.Minute

// servedToStopTx records the slots due by now as a running control plane's, for a stop it is beginning: one
// held back since KeepAlivesServed last said so (by the window's cap, which lets the host stop) is not
// one the stop missed (#2535) unless the host is not up again by room, when the cap has room for it, zero
// for none held. NOTHING WHERE THAT WAS LONG AGO, or never: what was found late may be uncounted yet, and
// this would hide it.
func servedToStopTx(ctx context.Context, q state.WriteOps, now, room time.Time) error {
	reads, err := q.ReadIdleMissedReads(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("alloc: read how far keep-alive slots were counted: %w", err)
	}

	if now.Sub(endedStamp(reads.SlotsThrough)) > servedLately {
		return nil
	}

	if err := slotsThroughTx(ctx, q, now); err != nil || room.IsZero() {
		return err
	}

	if err := q.HoldIdleSlots(ctx, ts(room)); err != nil {
		return fmt.Errorf("alloc: record the keep-alive slots a stop leaves held: %w", err)
	}

	return nil
}

func slotsThroughTx(ctx context.Context, q state.WriteOps, through time.Time) error {
	if err := q.WriteIdleSlotsThrough(ctx, ts(through)); err != nil {
		return fmt.Errorf("alloc: record how far keep-alive slots were counted: %w", err)
	}

	return nil
}

// noIdleStopTx refuses with ErrIdleStopUnderWay while an idle stop is recorded.
func noIdleStopTx(ctx context.Context, q state.WriteOps) error {
	switch _, err := q.ReadIdleStop(ctx); {
	case err == nil:
		return ErrIdleStopUnderWay
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("alloc: read the idle stop: %w", err)
	}

	return nil
}

// recordMissedTx records m, owes notices of it, and forgets what was found long ago. It answers
// false, owing nothing, for one already recorded.
func (a *Allocator) recordMissedTx(ctx context.Context, q state.WriteOps, m IdleMissed, notices []AlertNotice,
) (bool, error) {
	if err := noIdleStopTx(ctx, q); err != nil {
		return false, err
	}

	now := a.now()

	due := ""
	if !m.DueAt.IsZero() {
		due = ts(m.DueAt)
	}

	n, err := q.InsertIdleMissed(ctx, ledgerdb.InsertIdleMissedParams{Kind: m.Kind, Ref: m.Ref, Missed: m.Missed,
		DueAt: due, ErrorCode: m.ErrorCode, FoundAt: ts(now)})
	if err != nil {
		return false, fmt.Errorf("alloc: record what the idle stop missed: %w", err)
	}

	if n == 0 {
		return false, nil
	}

	for _, notice := range notices {
		id, err := newLeaseID()
		if err != nil {
			return false, err
		}

		// ITS REF WHERE A JOB'S NOTICE HAS ITS LEASE, which tells one notice from the next: no job
		// has it, so nobody reading by a repository is shown it.
		if err := q.InsertAlertNotice(ctx, ledgerdb.InsertAlertNoticeParams{ID: id, RuleName: idleAlertRule,
			Destination: notice.Destination, LeaseID: m.Ref, AlertCondition: m.Kind, Payload: string(notice.Payload),
			NextAt: ts(now), CreatedAt: ts(now)}); err != nil {
			return false, fmt.Errorf("alloc: owe %s a notice of what the idle stop missed: %w", notice.Destination, err)
		}
	}

	if err := q.PruneIdleMissed(ctx, ts(now.Add(-IdleMissedKept))); err != nil {
		return false, fmt.Errorf("alloc: forget what the idle stop missed long ago: %w", err)
	}

	return true, nil
}

// RecordWakeQueueRead records a read of the dead-letter queue: to its end, or failed.
func (a *Allocator) RecordWakeQueueRead(ctx context.Context, read bool) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q, at := state.WriteQueries(tx), ts(a.now())

		write := q.WriteIdleQueueFailed
		if read {
			write = q.WriteIdleQueueRead
		}

		if err := write(ctx, at); err != nil {
			return fmt.Errorf("alloc: record a read of the dead-letter queue: %w", err)
		}

		return nil
	})
}

// IdleMissedReport reads what the host missed within IdleMissedKept.
func (a *Allocator) IdleMissedReport(ctx context.Context) (IdleMissedReport, error) {
	var out IdleMissedReport

	err := a.db.View(ctx, func(tx querier) error {
		out = IdleMissedReport{}
		q := state.ReadQueries(tx)

		rows, err := q.ListIdleMissed(ctx, ts(a.now().Add(-IdleMissedKept)))
		if err != nil {
			return fmt.Errorf("alloc: list what the idle stop missed: %w", err)
		}

		for _, r := range rows {
			out.Missed = append(out.Missed, IdleMissed{Kind: r.Kind, Ref: r.Ref, Missed: r.Missed,
				DueAt: parseStamp(r.DueAt), ErrorCode: r.ErrorCode, FoundAt: parseStamp(r.FoundAt)})
		}

		reads, err := q.ReadIdleMissedReads(ctx)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read how the dead-letter queue's reads went: %w", err)
		}

		out.QueueRead, out.QueueFailed = parseStamp(reads.QueueReadAt), parseStamp(reads.QueueFailedAt)

		return nil
	})

	return out, err
}

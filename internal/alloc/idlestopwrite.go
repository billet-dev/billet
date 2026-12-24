package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// The phases of an idle stop (#2256), in the order it passes them.
const (
	// IdleStopCordoned is a stop that cordoned its node and asked nothing outside the ledger.
	IdleStopCordoned = "cordoned"
	// IdleStopWakeWritten is a stop whose wake was written and read back.
	IdleStopWakeWritten = "wake_written"
	// IdleStopStopAsked is a stop that asked EC2 to stop its instance.
	IdleStopStopAsked = "stop_asked"
)

// IdleStopActor is the actor an idle stop's cordon is recorded under.
const IdleStopActor = "billet idle stop"

var (
	// ErrIdleStopUnderWay is a stop begun while another is recorded.
	ErrIdleStopUnderWay = errors.New("alloc: an idle stop is already recorded")
	// ErrIdleStopRefused is a stop the ledger will not begin: its node is cordoned already,
	// is not a host it holds, or this process holds no controller claim.
	ErrIdleStopRefused = errors.New("alloc: the idle stop cannot begin")
	// ErrIdleStopGone is a stop that is not the one recorded, or not in the phase asked:
	// another's, or one already undone.
	ErrIdleStopGone = errors.New("alloc: the idle stop is not the one recorded")
	// ErrIdleStopHoldsCordon is an operator's resume of a host whose idle stop EC2 was asked for:
	// its cordon stays until the stop lands, or its controller sees it did not and lifts it.
	ErrIdleStopHoldsCordon = errors.New("alloc: an idle stop EC2 was asked for holds this host's cordon " +
		"until its host has stopped, or its controller has seen it did not")
)

// IdleStop is an idle stop as the ledger records it: what it did, so what follows it undoes
// exactly that.
type IdleStop struct {
	Phase string
	// Node is the host it cordoned, and CordonedAt the cordon it took, the only one it lifts.
	Node, CordonedAt string
	// Schedule is the wake's name and Group its schedule group ("" for Scheduler's default), the
	// only schedule it deletes, and WakeAt its time.
	Schedule, Group string
	WakeAt          time.Time
	// Instance is the EC2 instance it stops, and BootID the boot it was begun on.
	Instance, BootID string
	// Epoch is the controller claim it was begun under.
	Epoch int64
	// BeganAt names this stop among every other.
	BeganAt string
}

// IdleStopPlan is what an idle stop will do, recorded before it does any of it.
type IdleStopPlan struct {
	Node, Schedule, Group, Instance, BootID string
	WakeAt                                  time.Time
	// HeldRoom is when the deployment's cap on keep-alive sessions has room for the slots due already,
	// zero where it holds none: a host back later than that missed them.
	HeldRoom time.Time
}

// BeginIdleStop records an idle stop and takes its cordon of its node, in one transaction, so
// no cordon is ever taken that a later start cannot prove its own. A node already cordoned,
// by an operator or another stop, refuses it and writes nothing.
func (a *Allocator) BeginIdleStop(ctx context.Context, plan IdleStopPlan) (IdleStop, error) {
	if strings.TrimSpace(plan.Node) == "" || plan.Schedule == "" || plan.Instance == "" || plan.BootID == "" ||
		plan.WakeAt.IsZero() {
		return IdleStop{}, fmt.Errorf("%w: an idle stop names its node, schedule, instance, boot and wake", ErrIdleStopRefused)
	}

	var out IdleStop

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		out = IdleStop{}
		q := state.WriteQueries(tx)

		epoch := a.db.ClaimedEpoch()
		if epoch <= 0 {
			return fmt.Errorf("%w: this process holds no controller claim", ErrIdleStopRefused)
		}

		switch _, err := q.ReadIdleStop(ctx); {
		case err == nil:
			return ErrIdleStopUnderWay
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the idle stop: %w", err)
		}

		row, err := q.ReadNodeCordon(ctx, plan.Node)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s is not a host this deployment registered", ErrIdleStopRefused, plan.Node)
		case err != nil:
			return fmt.Errorf("alloc: read node %s: %w", plan.Node, err)
		case row.DecommissionedAt != "":
			return fmt.Errorf("%w: %s is decommissioned", ErrIdleStopRefused, plan.Node)
		case row.CordonedAt != "":
			return fmt.Errorf("%w: %s is cordoned already", ErrIdleStopRefused, plan.Node)
		}

		at := a.now().UTC().Format(time.RFC3339Nano)

		stands, err := q.CordonNode(ctx, ledgerdb.CordonNodeParams{CordonedAt: at, CordonActor: IdleStopActor, Name: plan.Node})

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s was decommissioned as it was cordoned", ErrIdleStopRefused, plan.Node)
		case err != nil:
			return fmt.Errorf("alloc: cordon node %s: %w", plan.Node, err)
		case stands.CordonedAt != at || stands.CordonActor != IdleStopActor:
			// A CORDON THAT STOOD WHEN THE WRITE RAN IS ANOTHER'S: the transaction rolls back, so
			// this stop takes nothing.
			return fmt.Errorf("%w: %s was cordoned by another as it was read", ErrIdleStopRefused, plan.Node)
		}

		wake := plan.WakeAt.UTC().Format(timestampFormat)

		if err := q.InsertIdleStop(ctx, ledgerdb.InsertIdleStopParams{
			Node: plan.Node, CordonedAt: at, Schedule: plan.Schedule, ScheduleGroup: plan.Group, WakeAt: wake,
			Instance: plan.Instance, BootID: plan.BootID, ControllerEpoch: epoch, BeganAt: at,
		}); err != nil {
			return fmt.Errorf("alloc: record the idle stop: %w", err)
		}

		if err := servedToStopTx(ctx, q, a.now(), plan.HeldRoom); err != nil {
			return err
		}

		out = IdleStop{
			Phase: IdleStopCordoned, Node: plan.Node, CordonedAt: at, Schedule: plan.Schedule, Group: plan.Group,
			WakeAt: plan.WakeAt.UTC(), Instance: plan.Instance, BootID: plan.BootID, Epoch: epoch, BeganAt: at,
		}

		return nil
	})

	return out, err
}

// AdvanceIdleStop moves s to its next phase, to, answering it as recorded, and only while its own
// cordon stands: a stop whose cordon an operator lifted, or replaced with theirs, goes no further.
func (a *Allocator) AdvanceIdleStop(ctx context.Context, s IdleStop, to string) (IdleStop, error) {
	if !validIdleStopStep(s.Phase, to) {
		return s, fmt.Errorf("%w: an idle stop does not move from %q to %q", ErrIdleStopGone, s.Phase, to)
	}

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		switch own, err := ownCordon(ctx, q, s); {
		case err != nil:
			return err
		case !own:
			return fmt.Errorf("%w: its cordon of %s was lifted or replaced", ErrIdleStopGone, s.Node)
		}

		n, err := q.AdvanceIdleStop(ctx, ledgerdb.AdvanceIdleStopParams{
			ToPhase: to, BeganAt: s.BeganAt, FromPhase: s.Phase,
		})
		if err != nil {
			return fmt.Errorf("alloc: advance the idle stop: %w", err)
		}

		if n == 0 {
			return fmt.Errorf("%w: begun at %s in phase %s", ErrIdleStopGone, s.BeganAt, s.Phase)
		}

		return nil
	})
	if err != nil {
		return s, err
	}

	s.Phase = to

	return s, nil
}

// ownCordon says the cordon s took still stands: its node cordoned at its time, under the idle
// stop's actor.
func ownCordon(ctx context.Context, q state.WriteOps, s IdleStop) (bool, error) {
	row, err := q.ReadNodeCordon(ctx, s.Node)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("alloc: read node %s's cordon: %w", s.Node, err)
	}

	return row.CordonedAt == s.CordonedAt && row.CordonActor == IdleStopActor, nil
}

// idleStopHolds refuses to lift node's cordon, which reads row, while it is an idle stop's that
// EC2 was asked for.
func idleStopHolds(ctx context.Context, q state.WriteOps, node string, row ledgerdb.ReadNodeCordonRow) error {
	st, err := q.ReadIdleStop(ctx)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("alloc: read the idle stop: %w", err)
	case st.Node == node && st.Phase == IdleStopStopAsked && row.CordonedAt == st.CordonedAt &&
		row.CordonActor == IdleStopActor:
		return ErrIdleStopHoldsCordon
	}

	return nil
}

// validIdleStopStep says from may move to to: each phase to the next, and no other way.
func validIdleStopStep(from, to string) bool {
	return (from == IdleStopCordoned && to == IdleStopWakeWritten) ||
		(from == IdleStopWakeWritten && to == IdleStopStopAsked)
}

// EndIdleStop forgets s and lifts the cordon it took, in one transaction, answering whether that
// cordon stood: one an operator lifted, or replaced by their own since, is not lifted. A stop
// that is not the one recorded ends nothing.
func (a *Allocator) EndIdleStop(ctx context.Context, s IdleStop) (bool, error) {
	var lifted bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		lifted = false
		q := state.WriteQueries(tx)

		n, err := q.DeleteIdleStop(ctx, s.BeganAt)
		if err != nil {
			return fmt.Errorf("alloc: forget the idle stop: %w", err)
		}

		if n == 0 {
			return fmt.Errorf("%w: begun at %s", ErrIdleStopGone, s.BeganAt)
		}

		// ITS OWN CORDON ALONE, by its time and its actor: an operator's, taken after this one was
		// lifted by hand, is theirs, whatever its time.
		own, err := ownCordon(ctx, q, s)
		if err != nil || !own {
			return err
		}

		cleared, err := q.UncordonNode(ctx, ledgerdb.UncordonNodeParams{Name: s.Node, CordonedAt: s.CordonedAt})
		if err != nil {
			return fmt.Errorf("alloc: lift the idle stop's cordon of %s: %w", s.Node, err)
		}

		lifted = cleared > 0

		return nil
	})

	return lifted, err
}

// RecordedIdleStop answers the idle stop the ledger records, false for none.
func (a *Allocator) RecordedIdleStop(ctx context.Context) (IdleStop, bool, error) {
	var (
		out   IdleStop
		found bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		out, found = IdleStop{}, false

		row, err := state.ReadQueries(tx).ReadIdleStop(ctx)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read the idle stop: %w", err)
		}

		wake, err := time.Parse(timestampFormat, row.WakeAt)
		if err != nil {
			return fmt.Errorf("%w: the idle stop's wake is %q", ErrIdleUnreadable, row.WakeAt)
		}

		out = IdleStop{
			Phase: row.Phase, Node: row.Node, CordonedAt: row.CordonedAt, Schedule: row.Schedule,
			Group: row.ScheduleGroup, WakeAt: wake,
			Instance: row.Instance, BootID: row.BootID, Epoch: row.ControllerEpoch, BeganAt: row.BeganAt,
		}
		found = true

		return nil
	})

	return out, found, err
}

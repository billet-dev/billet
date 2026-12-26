package alloc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
)

// missedOf reads what a records its host missed, failing the test on a read that fails.
func missedOf(t *testing.T, a *Allocator) IdleMissedReport {
	t.Helper()

	r, err := a.IdleMissedReport(t.Context())
	if err != nil {
		t.Fatalf("IdleMissedReport: %v", err)
	}

	return r
}

// owedTo is what destination is owed now.
func owedTo(t *testing.T, a *Allocator, destination string) []DueAlertNotice {
	t.Helper()

	due, err := a.DueAlertNotices(t.Context(), destination, a.now(), 100)
	if err != nil {
		t.Fatalf("DueAlertNotices: %v", err)
	}

	return due
}

// A FAILED WAKE IS RECORDED AND TOLD ONCE (#2256): its message read twice, by this process or the
// next, records nothing more and owes nobody a second notice; one whose time is not known is
// recorded without one; and both are forgotten after IdleMissedKept.
func TestAFailedWakeIsRecordedAndToldOnce(t *testing.T) {
	t.Parallel()

	clock := &keepAliveClock{now: idleWriteNow}
	a := idleStopAllocator(t, true, clock)
	due := idleWriteNow.Add(-time.Hour)
	notices := []AlertNotice{{Destination: "oncall", Payload: []byte(`{"n":1}`)}, {Destination: "pager", Payload: []byte(`{}`)}}

	for i, want := range []bool{true, false} {
		recorded, err := a.RecordFailedWake(t.Context(), "dev-wake-1", due, "UnauthorizedOperation", notices)
		if err != nil || recorded != want {
			t.Fatalf("recording %d answered %t, %v", i, recorded, err)
		}
	}

	owed := owedTo(t, a, "oncall")
	if len(owed) != 1 || owed[0].LeaseID != "dev-wake-1" || string(owed[0].Payload) != `{"n":1}` {
		t.Errorf("oncall is owed %+v, not one notice of the wake", owed)
	}

	if n := len(owedTo(t, a, "pager")); n != 1 {
		t.Errorf("pager is owed %d notices, not 1", n)
	}

	clock.advance(time.Minute)

	if _, err := a.RecordFailedWake(t.Context(), "dev-wake-2", time.Time{}, "", nil); err != nil {
		t.Fatalf("RecordFailedWake: %v", err)
	}

	got := missedOf(t, a).Missed
	if len(got) != 2 || got[0].Ref != "dev-wake-2" || !got[0].DueAt.IsZero() || got[1].Ref != "dev-wake-1" ||
		!got[1].DueAt.Equal(due) || got[1].ErrorCode != "UnauthorizedOperation" || got[1].Kind != IdleMissedWake ||
		got[1].Missed != 1 {
		t.Errorf("recorded %+v", got)
	}

	clock.advance(IdleMissedKept)

	if got := missedOf(t, a).Missed; len(got) != 1 || got[0].Ref != "dev-wake-2" {
		t.Errorf("after they were kept their time, %+v is still shown", got)
	}

	if _, err := a.RecordFailedWake(t.Context(), "dev-wake-3", time.Time{}, "", nil); err != nil {
		t.Fatalf("RecordFailedWake: %v", err)
	}

	var rows int
	if err := a.db.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM idle_missed`).Scan(&rows); err != nil {
		t.Fatal(err)
	}

	if rows != 2 {
		t.Errorf("%d rows are kept, not the 2 found within the time they are kept", rows)
	}
}

// A QUEUE THAT COULD NOT BE READ IS SAID APART FROM ONE READ TO ITS END, each by when.
func TestTheQueuesReadsAreRecorded(t *testing.T) {
	t.Parallel()

	clock := &keepAliveClock{now: idleWriteNow}
	a := idleStopAllocator(t, true, clock)

	if r := missedOf(t, a); !r.QueueRead.IsZero() || !r.QueueFailed.IsZero() {
		t.Errorf("a queue never read reads as %+v", r)
	}

	if err := a.RecordWakeQueueRead(t.Context(), true); err != nil {
		t.Fatalf("RecordWakeQueueRead: %v", err)
	}

	clock.advance(time.Hour)

	if err := a.RecordWakeQueueRead(t.Context(), false); err != nil {
		t.Fatalf("RecordWakeQueueRead: %v", err)
	}

	if r := missedOf(t, a); !r.QueueRead.Equal(idleWriteNow) || !r.QueueFailed.Equal(idleWriteNow.Add(time.Hour)) {
		t.Errorf("the reads are recorded as %+v", r)
	}

	// READ AGAIN, which the failure before it says nothing of.
	if err := a.RecordWakeQueueRead(t.Context(), true); err != nil {
		t.Fatalf("RecordWakeQueueRead: %v", err)
	}

	if r := missedOf(t, a); !r.QueueRead.Equal(idleWriteNow.Add(time.Hour)) || !r.QueueFailed.IsZero() {
		t.Errorf("read again, the reads are recorded as %+v", r)
	}
}

// NOTHING IS OWED WHILE AN IDLE STOP IS RECORDED (#2256): its last look at what is owed may be past,
// so a wake and overdue slots are refused whole, and recorded once the stop is ended.
func TestNothingMissedIsRecordedDuringAStop(t *testing.T) {
	t.Parallel()

	a := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})
	notices := []AlertNotice{{Destination: "oncall", Payload: []byte(`{}`)}}

	st, err := a.BeginIdleStop(t.Context(), idlePlan)
	if err != nil {
		t.Fatalf("BeginIdleStop: %v", err)
	}

	if _, err := a.RecordFailedWake(t.Context(), "dev-wake-1", time.Time{}, "", notices); !errors.Is(err, ErrIdleStopUnderWay) {
		t.Errorf("a wake recorded during a stop answered %v", err)
	}

	if m, owed := missedOf(t, a).Missed, owedTo(t, a, "oncall"); len(m) != 0 || len(owed) != 0 {
		t.Errorf("recorded %+v and owed %+v", m, owed)
	}

	if _, err := a.EndIdleStop(t.Context(), st); err != nil {
		t.Fatalf("EndIdleStop: %v", err)
	}

	if recorded, err := a.RecordFailedWake(t.Context(), "dev-wake-1", time.Time{}, "", notices); err != nil || !recorded {
		t.Errorf("once the stop ended, answered %t, %v", recorded, err)
	}
}

// A SLOT OVERDUE WHEN THE CONTROL PLANE BEGAN IS COUNTED ONCE (#2256): one still waiting, one due at
// the bound itself, and one fired late before it was counted, whichever process fired it, are
// counted and told; a paused one, one due
// before the control plane last ran, one after the bound, and one fired on
// time are not; and a second start that finds the first still waiting counts it no more.
func TestASlotOverdueAtAStartIsCountedOnce(t *testing.T) {
	f := newKeepAliveFixture(t)
	ctx := t.Context()

	// HELD BY A RUNNING CONTROL PLANE: due and waiting when it last said it ran.
	held := f.set(t, f.readyContext(t, "held"))
	f.clock.advance(time.Minute)

	onTime := f.set(t, f.readyContext(t, "on-time"))
	if _, _, err := f.a.FireKeepAlive(ctx, f.fireOf(t, onTime, time.Minute, 100)); err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	// SAID BY WHAT IT WROTE, so the slot fired on time is judged by when it fired alone.
	served := held.NextAt.Add(time.Second)
	if _, err := f.a.RecordLateKeepAlives(ctx, served, time.Minute, nil); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}

	if m := missedOf(t, f.a).Missed; len(m) != 0 {
		t.Fatalf("the first count of a deployment recorded %+v", m)
	}

	f.clock.advance(time.Minute)
	fired := f.set(t, f.readyContext(t, "fired"))
	f.clock.advance(time.Minute)
	waiting := f.set(t, f.readyContext(t, "waiting"))
	paused := f.set(t, f.readyContext(t, "paused"))
	pauseKeepAlive(t, f, paused.ContextID)
	f.clock.advance(time.Minute)
	atBound := f.set(t, f.readyContext(t, "at-bound"))
	upto := atBound.NextAt
	f.clock.advance(time.Minute)
	f.set(t, f.readyContext(t, "after"))

	f.clock.advance(time.Hour)

	if _, _, err := f.a.FireKeepAlive(ctx, f.fireOf(t, fired, time.Minute, 100)); err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	told := func(late IdleMissed) ([]AlertNotice, error) {
		if late.Missed != 3 || !late.DueAt.Equal(fired.NextAt) {
			t.Errorf("told of %+v, want the 3 slots from %s", late, fired.NextAt)
		}

		return []AlertNotice{{Destination: "oncall", Payload: []byte(`{}`)}}, nil
	}

	// A NOTICE THAT CANNOT BE WRITTEN RECORDS NOTHING, so the next pass counts them again.
	boom := errors.New("boom")
	if _, err := f.a.RecordLateKeepAlives(ctx, upto, time.Minute, func(IdleMissed) ([]AlertNotice, error) {
		return nil, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("a notice that cannot be written answered %v", err)
	}

	if _, err := f.a.RecordLateKeepAlives(ctx, upto, time.Minute, told); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}

	if m := missedOf(t, f.a).Missed; len(m) != 1 || m[0].Kind != IdleMissedKeepAlive || m[0].Missed != 3 ||
		!m[0].DueAt.Equal(fired.NextAt) {
		t.Errorf("recorded %+v", m)
	}

	if n := len(owedTo(t, f.a, "oncall")); n != 1 {
		t.Errorf("oncall is owed %d notices, not 1", n)
	}

	never := func(late IdleMissed) ([]AlertNotice, error) {
		t.Errorf("told again of %+v", late)

		return nil, nil
	}

	// STILL WAITING, and counted already.
	if k := keepAliveOf(t, f, waiting.ContextID); !k.NextAt.Equal(waiting.NextAt) {
		t.Fatalf("the slot left waiting moved to %s", k.NextAt)
	}

	if _, err := f.a.RecordLateKeepAlives(ctx, upto.Add(time.Second), time.Minute, never); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}

	// NOR UP TO A MOMENT ALREADY COUNTED.
	if late, err := f.a.RecordLateKeepAlives(ctx, upto, time.Minute, never); err != nil || late.Missed != 0 {
		t.Fatalf("counting to the same moment again answered %+v, %v", late, err)
	}

	// NOR AFTER THE CLOCK STEPPED BACK, which moves the count nowhere.
	f.clock.advance(-24 * time.Hour)

	if err := f.a.KeepAlivesServed(ctx); err != nil {
		t.Fatalf("KeepAlivesServed: %v", err)
	}

	f.clock.advance(24 * time.Hour)

	if _, err := f.a.RecordLateKeepAlives(ctx, upto.Add(2*time.Second), time.Minute, never); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}

	// AND ONE DUE WHILE THE CONTROL PLANE RUNS IS ITS TO FIRE, however long it then waits.
	if err := f.a.KeepAlivesServed(ctx); err != nil {
		t.Fatalf("KeepAlivesServed: %v", err)
	}

	f.clock.advance(time.Hour)

	if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now(), time.Minute, never); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}
}

// A LEDGER THAT REFUSES ANY PART OF A FINDING RECORDS NONE OF IT (#2256): a wake answered as recorded
// has its message deleted, and slots passed over are never counted again, so whichever table cannot be
// read or written, both are errors, nothing is owed, and each is found once when it can.
func TestAFindingTheLedgerRefusesIsFoundAgain(t *testing.T) {
	f := newKeepAliveFixture(t)
	ctx := t.Context()

	if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now().Add(-time.Hour), time.Minute, nil); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}

	f.set(t, f.readyContext(t, "waiting"))
	f.clock.advance(time.Hour)

	upto := f.clock.Now()
	owed := []AlertNotice{{Destination: "oncall", Payload: []byte(`{}`)}}
	notices := func(IdleMissed) ([]AlertNotice, error) { return owed, nil }

	for table, both := range map[string]bool{"idle_missed": true, "idle_stop": true, "alert_outbox": true,
		"idle_missed_reads": false, "browser_keepalive_schedules": false, "browser_keepalive_runs": false} {
		execRaw(t, f.a, `ALTER TABLE `+table+` RENAME TO out_of_reach`)

		if _, err := f.a.RecordLateKeepAlives(ctx, upto, time.Minute, notices); err == nil {
			t.Errorf("with %s out of reach, slots were counted", table)
		}

		if both {
			if recorded, err := f.a.RecordFailedWake(ctx, "dev-wake-1", time.Time{}, "", owed); err == nil || recorded {
				t.Errorf("with %s out of reach, a wake was answered %t, %v", table, recorded, err)
			}
		}

		execRaw(t, f.a, `ALTER TABLE out_of_reach RENAME TO `+table)

		if m, n := missedOf(t, f.a).Missed, owedTo(t, f.a, "oncall"); len(m) != 0 || len(n) != 0 {
			t.Fatalf("with %s out of reach, recorded %+v and owed %+v", table, m, n)
		}
	}

	// HOW FAR SLOTS WERE COUNTED, UNREAD, IS NOT NEVER COUNTED, which would pass them all over: here only
	// the read fails, and the mark could still be written.
	execRaw(t, f.a, `ALTER TABLE idle_missed_reads RENAME COLUMN queue_failed_at TO out_of_reach`)

	if _, err := f.a.RecordLateKeepAlives(ctx, upto, time.Minute, notices); err == nil {
		t.Error("with how far slots were counted unread, slots were counted")
	}

	execRaw(t, f.a, `ALTER TABLE idle_missed_reads RENAME COLUMN out_of_reach TO queue_failed_at`)

	for range 2 {
		if _, err := f.a.RecordLateKeepAlives(ctx, upto, time.Minute, notices); err != nil {
			t.Fatalf("RecordLateKeepAlives: %v", err)
		}

		if _, err := f.a.RecordFailedWake(ctx, "dev-wake-1", time.Time{}, "", owed); err != nil {
			t.Fatalf("RecordFailedWake: %v", err)
		}
	}

	if m, n := missedOf(t, f.a).Missed, owedTo(t, f.a, "oncall"); len(m) != 2 || len(n) != 2 {
		t.Errorf("recorded %+v and owed %+v, not each once", m, n)
	}
}

// A SLOT AN EARLIER PROCESS FIRED LATE AND NEVER COUNTED is counted by the next, from the lateness
// that counts and once; and a firing whose time cannot be read is an error, never one on time.
func TestASlotFiredLateBeforeThisStartIsCounted(t *testing.T) {
	f := newKeepAliveFixture(t)
	ctx := t.Context()

	if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now().Add(-time.Hour), 5*time.Minute, nil); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}

	k := f.set(t, f.readyContext(t, "fired"))
	f.clock.advance(k.NextAt.Add(5 * time.Minute).Sub(f.clock.Now()))

	if _, _, err := f.a.FireKeepAlive(ctx, f.fireOf(t, k, 100*time.Hour, 100)); err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	firedAt := f.clock.Now()
	f.clock.advance(time.Hour)

	told := 0
	notices := func(IdleMissed) ([]AlertNotice, error) {
		told++

		return []AlertNotice{{Destination: "oncall", Payload: []byte(`{}`)}}, nil
	}

	setFiredAt(t, f, k.ContextID, "yesterday")

	if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now(), 5*time.Minute, notices); !errors.Is(err, ErrIdleUnreadable) {
		t.Errorf("a firing with no time answered %v", err)
	}

	setFiredAt(t, f, k.ContextID, ts(firedAt))

	// NOR WHILE A STOP IS RECORDED, after which it is counted whole.
	execRaw(t, f.a, `INSERT INTO idle_stop (id, phase, node, cordoned_at, schedule, schedule_group, wake_at, instance,
		boot_id, controller_epoch, began_at) VALUES (1, 'cordoned', 'n', 'x', 's', '', 'x', 'i', 'b', 1, 'x')`)

	if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now(), 5*time.Minute, notices); !errors.Is(err, ErrIdleStopUnderWay) {
		t.Errorf("a count during a stop answered %v", err)
	}

	if m, owed := missedOf(t, f.a).Missed, owedTo(t, f.a, "oncall"); len(m) != 0 || len(owed) != 0 {
		t.Errorf("a count during a stop recorded %+v and owed %+v", m, owed)
	}

	execRaw(t, f.a, `DELETE FROM idle_stop`)

	told = 0

	for range 2 {
		if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now(), 5*time.Minute, notices); err != nil {
			t.Fatalf("RecordLateKeepAlives: %v", err)
		}

		f.clock.advance(time.Minute)
	}

	if m := missedOf(t, f.a).Missed; told != 1 || len(m) != 1 || m[0].Missed != 1 || !m[0].DueAt.Equal(k.NextAt) {
		t.Errorf("told %d times and recorded %+v", told, m)
	}
}

func setFiredAt(t *testing.T, f keepAliveFixture, contextID, at string) {
	t.Helper()
	execRaw(t, f.a, `UPDATE browser_keepalive_runs SET created_at = $1 WHERE context_id = $2`, at, contextID)
}

func execRaw(t *testing.T, a *Allocator, query string, args ...any) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)

		return err
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// pauseKeepAlive pauses contextID's keep-alive, as a run no asking again changes does.
func pauseKeepAlive(t *testing.T, f keepAliveFixture, contextID string) {
	t.Helper()
	execRaw(t, f.a, `UPDATE browser_keepalive_schedules SET paused_reason = 'not_offered' WHERE context_id = $1`, contextID)
}

// A SLOT A CONTROL PLANE TRIED ON TIME IS NOT ONE IT MISSED (#2535): refused for room within the bound of
// when it was due, it waits. One first tried later than that was missed, as is the retry of one refused
// before it was due, and one whose refusal has no time that can be read.
func TestASlotRefusedOnTimeIsNotMissed(t *testing.T) {
	const bound = 5 * time.Minute

	f := newKeepAliveFixture(t)
	ctx := t.Context()

	if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now().Add(-time.Hour), bound, nil); err != nil {
		t.Fatalf("RecordLateKeepAlives: %v", err)
	}

	noNotices := func(IdleMissed) ([]AlertNotice, error) { return nil, nil }
	slots := map[string]browser.KeepAlive{}

	for _, name := range []string{"on-time", "another slot's", "late", "retry", "unreadable"} {
		slots[name] = f.set(t, f.readyContext(t, name))
		f.clock.advance(time.Second)
	}

	refusedAt := func(name string, after time.Duration) {
		t.Helper()

		at := slots[name].NextAt.Add(after)
		execRaw(t, f.a, `UPDATE browser_keepalive_schedules SET refused_slot = next_at, refused_at = $1 WHERE context_id = $2`,
			ts(at), slots[name].ContextID)
	}

	refusedAt("on-time", bound-time.Second)
	refusedAt("another slot's", 0)
	refusedAt("late", bound)
	refusedAt("retry", -time.Second)
	refusedAt("unreadable", 0)
	execRaw(t, f.a, `UPDATE browser_keepalive_schedules SET refused_slot = $1 WHERE context_id = $2`,
		ts(slots["on-time"].NextAt), slots["another slot's"].ContextID)
	execRaw(t, f.a, `UPDATE browser_keepalive_schedules SET refused_at = 'soon' WHERE context_id = $1`,
		slots["unreadable"].ContextID)
	f.clock.advance(time.Hour)

	if late, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now(), bound, noNotices); err != nil || late.Missed != 4 ||
		!late.DueAt.Equal(slots["another slot's"].NextAt) {
		t.Errorf("counted %+v, %v; want all but the slot refused on time, the earliest first", late, err)
	}
}

// A STOP'S HELD SLOTS ARE NOT ONES IT MISSED (#2535): beginning one accounts for what was due while its
// control plane ran, where that control plane said so lately, and for nothing where it did not.
func TestAStopAccountsForTheSlotsDueBeforeIt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		since time.Duration
		moved bool
	}{
		"said lately":   {servedLately, true},
		"said long ago": {servedLately + time.Second, false},
	} {
		clock := &keepAliveClock{now: idleWriteNow}
		a := idleStopAllocator(t, true, clock)

		if err := a.KeepAlivesServed(t.Context()); err != nil {
			t.Fatalf("KeepAlivesServed: %v", err)
		}

		clock.advance(c.since)

		plan := idlePlan
		plan.HeldRoom = clock.Now().Add(time.Hour)

		if _, err := a.BeginIdleStop(t.Context(), plan); err != nil {
			t.Fatalf("BeginIdleStop: %v", err)
		}

		// WHAT READ NO STOP JUST BEFORE IT CLEARS NOTHING OF IT.
		if err := a.KeepAlivesServed(t.Context()); !errors.Is(err, ErrIdleStopUnderWay) {
			t.Errorf("%s: served during a stop answered %v", name, err)
		}

		if _, err := a.RecordLateKeepAlives(t.Context(), clock.Now(), time.Minute, nil); !errors.Is(err, ErrIdleStopUnderWay) {
			t.Errorf("%s: a count during a stop answered %v", name, err)
		}

		want, wantRoom := idleWriteNow, ""
		if c.moved {
			want, wantRoom = clock.Now(), ts(plan.HeldRoom)
		}

		var through, room string
		if err := a.db.Reader().QueryRowContext(t.Context(), `SELECT slots_through, held_room FROM idle_missed_reads`).Scan(&through, &room); err != nil {
			t.Fatal(err)
		}

		if through != ts(want) || room != wantRoom {
			t.Errorf("%s: the slots are accounted for through %s and held until %q, want %s and %q", name, through, room,
				ts(want), wantRoom)
		}
	}

	// ONE THAT NEVER COUNTED ANY still has it to do.
	a := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})
	if _, err := a.BeginIdleStop(t.Context(), idlePlan); err != nil {
		t.Fatalf("BeginIdleStop: %v", err)
	}

	var rows int
	if err := a.db.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM idle_missed_reads WHERE slots_through <> ''`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("a stop of a deployment that counted nothing accounted for slots: %d rows, %v", rows, err)
	}
}

// A SLOT A STOP LEFT HELD BY THE CAP IS MISSED WHERE THE HOST CAME BACK TOO LATE FOR IT (#2535): counted
// from when the cap had room, still waiting or fired since, refused before the stop or not; and never where
// the wake was on time, or once a control plane has run since.
func TestASlotAStopLeftHeldIsMissedOnlyPastItsRoom(t *testing.T) {
	const bound = 5 * time.Minute

	told := func(IdleMissed) ([]AlertNotice, error) { return nil, nil }

	for name, c := range map[string]struct {
		back, missed int
		ran          bool
	}{
		"back before there was room": {back: -1},
		"back as there was":          {back: 0, missed: 2},
		"a control plane ran since":  {back: 60, ran: true},
	} {
		f := newKeepAliveFixture(t)
		ctx := t.Context()

		if _, err := f.a.RecordLateKeepAlives(ctx, f.clock.Now().Add(-time.Hour), bound, nil); err != nil {
			t.Fatalf("RecordLateKeepAlives: %v", err)
		}

		waits, fires := f.set(t, f.readyContext(t, "waits")), f.set(t, f.readyContext(t, "fires"))
		if err := f.a.RefuseKeepAliveSlot(ctx, waits.ContextID, waits.NextAt); err != nil {
			t.Fatalf("RefuseKeepAliveSlot: %v", err)
		}

		if err := f.a.KeepAlivesServed(ctx); err != nil {
			t.Fatalf("KeepAlivesServed: %v", err)
		}

		f.clock.advance(time.Minute)

		stopped := f.clock.Now()
		room := stopped.Add(time.Hour)

		if err := f.a.db.Tx(ctx, func(tx *sql.Tx) error {
			return servedToStopTx(ctx, state.WriteQueries(tx), stopped, room)
		}); err != nil {
			t.Fatalf("servedToStopTx: %v", err)
		}

		// BEGAN SO MANY MINUTES PAST THE BOUND AFTER THERE WAS ROOM, and one slot fired before the count.
		upto := room.Add(time.Duration(c.back) * time.Minute)
		f.clock.advance(upto.Add(bound).Sub(f.clock.Now()))

		if c.ran {
			if err := f.a.KeepAlivesServed(ctx); err != nil {
				t.Fatalf("KeepAlivesServed: %v", err)
			}
		}

		if _, _, err := f.a.FireKeepAlive(ctx, f.fireOf(t, fires, time.Minute, 100)); err != nil {
			t.Fatalf("FireKeepAlive: %v", err)
		}

		late, err := f.a.RecordLateKeepAlives(ctx, upto, bound, told)
		if err != nil || late.Missed != int64(c.missed) || (c.missed > 0 && !late.DueAt.Equal(waits.NextAt)) {
			t.Errorf("%s: counted %+v, %v; want %d", name, late, err, c.missed)
		}

		// AND ONCE.
		if again, err := f.a.RecordLateKeepAlives(ctx, upto.Add(time.Hour), bound, told); err != nil || again.Missed != 0 {
			t.Errorf("%s: counted again %+v, %v", name, again, err)
		}
	}
}

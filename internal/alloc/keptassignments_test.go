package alloc

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// smallSet and largeSet are two scale sets of one target, which kept assignments are
// keyed by.
var (
	smallSet = KeptSet{Target: "acme", ScaleSetID: 7}
	largeSet = KeptSet{Target: "acme", ScaleSetID: 8}
)

// A KEPT ASSIGNMENT IS RECORDED ONCE, KEEPS ITS FIRST RECEIPT, AND ENDS ONLY BY ITS JOB
// ID ON ITS SCALE SET: a redelivered message carries the same assignments again, and its
// five minutes must not restart; a start on another scale set names no job of this one.
func TestAKeptAssignmentKeepsItsFirstReceiptAndEndsByItsJobID(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB), tier("large", 8, 32*config.GiB)})
	first := time.Date(2026, 12, 2, 2, 5, 30, 123456789, time.UTC)
	later := first.Add(4 * time.Minute)

	kept := []KeptAssignment{
		{JobID: "c4c8102e-dad1-51db-9fb9-16a53854de10", RunID: 46792319453, RequestID: -7, ReceivedAt: first.Add(time.Second)},
		{JobID: "75c016c2-defc-56fa-a440-42e68ae328d3", RunID: 46792325346, RequestID: -3, ReceivedAt: first},
	}
	if _, err := a.KeepAssignments(t.Context(), smallSet, kept); err != nil {
		t.Fatalf("KeepAssignments: %v", err)
	}

	// THE SAME ASSIGNMENTS AGAIN, LATER, as a redelivery brings them.
	redelivered := []KeptAssignment{kept[0], kept[1]}
	redelivered[0].ReceivedAt, redelivered[1].ReceivedAt = later, later
	if _, err := a.KeepAssignments(t.Context(), smallSet, redelivered); err != nil {
		t.Fatalf("KeepAssignments (redelivered): %v", err)
	}

	got, err := a.KeptAssignments(t.Context(), smallSet)
	if err != nil {
		t.Fatalf("KeptAssignments: %v", err)
	}
	want := []KeptAssignment{kept[1], kept[0]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kept assignments = %+v; want the first receipts, oldest first: %+v", got, want)
	}

	if other, err := a.KeptAssignments(t.Context(), largeSet); err != nil || len(other) != 0 {
		t.Fatalf("another scale set's kept assignments = %+v, %v; want none", other, err)
	}

	// ANOTHER SCALE SET'S START ENDS NOTHING HERE, and a job id never kept is no error.
	if ended, err := a.EndKeptAssignments(t.Context(), largeSet, []KeptEnd{{JobID: kept[0].JobID}}); err != nil || ended != 0 {
		t.Fatalf("EndKeptAssignments on another scale set = %d, %v; want 0, nil", ended, err)
	}

	ended, err := a.EndKeptAssignments(t.Context(), smallSet, []KeptEnd{{JobID: kept[0].JobID}, {JobID: "never-kept"}})
	if err != nil || ended != 1 {
		t.Fatalf("EndKeptAssignments = %d, %v; want 1, nil", ended, err)
	}

	got, err = a.KeptAssignments(t.Context(), smallSet)
	if err != nil || !reflect.DeepEqual(got, []KeptAssignment{kept[1]}) {
		t.Fatalf("after one ended, kept assignments = %+v, %v; want only %+v", got, err, kept[1])
	}

	if gone, err := a.db.ForgetKeptAssignments(t.Context(), smallSet.Target, smallSet.ScaleSetID); err != nil || gone != 1 {
		t.Fatalf("ForgetKeptAssignments = %d, %v; want 1, nil", gone, err)
	}

	if got, err := a.KeptAssignments(t.Context(), smallSet); err != nil || len(got) != 0 {
		t.Fatalf("after the scale set was forgotten, kept assignments = %+v, %v; want none", got, err)
	}
}

// ONE STATEMENT CARRIES A WHOLE MESSAGE'S ASSIGNMENTS, as many as one message has been
// measured to carry and more, each whole: a record cut at the wrong width would shift
// every field after the first.
func TestAMessagesKeptAssignmentsAreWrittenWhole(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB)})
	at := time.Date(2026, 12, 2, 2, 5, 0, 0, time.UTC)

	var kept []KeptAssignment
	var ids []KeptEnd
	for i := range 45 {
		id := strings.Repeat("j", 1+i%keptJobIDWidth) + "-" + string(rune('a'+i%26))
		if len(id) > keptJobIDWidth {
			id = id[:keptJobIDWidth]
		}
		kept = append(kept, KeptAssignment{JobID: id, RunID: int64(1000 + i), RequestID: int64(-1 - i),
			ReceivedAt: at.Add(time.Duration(i) * time.Millisecond)})
		ids = append(ids, KeptEnd{JobID: id, RunID: int64(1000 + i)})
	}

	if _, err := a.KeepAssignments(t.Context(), smallSet, kept); err != nil {
		t.Fatalf("KeepAssignments: %v", err)
	}

	got, err := a.KeptAssignments(t.Context(), smallSet)
	if err != nil {
		t.Fatalf("KeptAssignments: %v", err)
	}
	if !reflect.DeepEqual(got, kept) {
		t.Fatalf("read back %d kept assignments differing from the %d written:\n got %+v\nwant %+v",
			len(got), len(kept), got, kept)
	}

	if ended, err := a.EndKeptAssignments(t.Context(), smallSet, ids); err != nil || ended != int64(len(ids)) {
		t.Fatalf("EndKeptAssignments = %d, %v; want %d, nil", ended, err, len(ids))
	}
}

// WHAT A RECORD CANNOT CARRY WHOLE IS REFUSED, never cut: a job id cut to fit would end
// another job's assignment, and an identity that is not a direct assignment's is a
// caller's mistake.
func TestAKeptAssignmentARecordCannotCarryIsRefused(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB)})
	at := time.Date(2026, 12, 2, 2, 5, 0, 0, time.UTC)

	for name, k := range map[string]KeptAssignment{
		"no job id":       {RequestID: -1, ReceivedAt: at},
		"a long job id":   {JobID: strings.Repeat("x", keptJobIDWidth+1), RequestID: -1, ReceivedAt: at},
		"a spaced job id": {JobID: "a b", RequestID: -1, ReceivedAt: at},
		"a non-ASCII id":  {JobID: "jöb", RequestID: -1, ReceivedAt: at},
		"an offer's id":   {JobID: "j", RequestID: 5, ReceivedAt: at},
		"no identity":     {JobID: "j", ReceivedAt: at},
		"no receipt":      {JobID: "j", RequestID: -1},
		"a negative run":  {JobID: "j", RunID: -1, RequestID: -1, ReceivedAt: at},
	} {
		if _, err := a.KeepAssignments(t.Context(), smallSet, []KeptAssignment{k}); err == nil {
			t.Errorf("KeepAssignments with %s was accepted", name)
		}
	}

	if got, err := a.KeptAssignments(t.Context(), smallSet); err != nil || len(got) != 0 {
		t.Fatalf("after only refusals, kept assignments = %+v, %v; want none", got, err)
	}
}

// A JOB ID OF THE WHOLE WIDTH IS CARRIED WHOLE, the record after it intact; an empty
// batch writes nothing and is no error.
func TestAJobIDOfTheWholeWidthIsCarriedWhole(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB)})
	at := time.Date(2026, 12, 2, 2, 5, 0, 0, time.UTC)

	if _, err := a.KeepAssignments(t.Context(), smallSet, nil); err != nil {
		t.Fatalf("an empty batch: %v", err)
	}

	if ended, err := a.EndKeptAssignments(t.Context(), smallSet, nil); err != nil || ended != 0 {
		t.Fatalf("ending an empty batch = %d, %v", ended, err)
	}

	kept := []KeptAssignment{
		{JobID: strings.Repeat("w", keptJobIDWidth), RunID: 1, RequestID: -9223372036854775807, ReceivedAt: at},
		{JobID: "after", RunID: 9223372036854775807, RequestID: -2, ReceivedAt: at.Add(time.Nanosecond)},
	}
	if _, err := a.KeepAssignments(t.Context(), smallSet, kept); err != nil {
		t.Fatalf("KeepAssignments: %v", err)
	}

	got, err := a.KeptAssignments(t.Context(), smallSet)
	if err != nil || !reflect.DeepEqual(got, kept) {
		t.Fatalf("read back %+v, %v; want %+v", got, err, kept)
	}
}

// AN END NAMING ANOTHER RUN ENDS NOTHING, in the statement itself, whatever its job id:
// a listener that could not read its rows asks for every id a message names. An end
// naming no run, or the same one, ends the row.
// TWO SPELLINGS OF ONE TARGET ARE ONE SCALE SET'S, as GitHub reads a path in any case:
// kept under one, a row is read, ended and forgotten under another (Codex review,
// 2026-12-02).
func TestATargetsSpellingsKeyOneScaleSet(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB)})
	at := time.Date(2026, 12, 2, 2, 5, 0, 0, time.UTC)

	if _, err := a.KeepAssignments(t.Context(), KeptSet{Target: "Acme/Widgets", ScaleSetID: 7}, []KeptAssignment{
		{JobID: "a", RunID: 1, RequestID: -1, ReceivedAt: at},
		{JobID: "b", RunID: 2, RequestID: -2, ReceivedAt: at},
	}); err != nil {
		t.Fatalf("KeepAssignments: %v", err)
	}

	if got, err := a.KeptAssignments(t.Context(), KeptSet{Target: "ACME/widgets", ScaleSetID: 7}); err != nil ||
		len(got) != 2 {
		t.Fatalf("read under another spelling: %+v, %v; want both rows", got, err)
	}

	if ended, err := a.EndKeptAssignments(t.Context(), KeptSet{Target: "ACME/WIDGETS", ScaleSetID: 7},
		[]KeptEnd{{JobID: "a"}}); err != nil || ended != 1 {
		t.Fatalf("end under another spelling: %d, %v; want 1", ended, err)
	}

	if forgot, err := a.db.ForgetKeptAssignments(t.Context(), "aCmE/wIdGeTs", 7); err != nil || forgot != 1 {
		t.Fatalf("forget under another spelling: %d, %v; want 1", forgot, err)
	}
}

func TestAnEndOfAnotherRunEndsNoKeptAssignment(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB)})
	at := time.Date(2026, 12, 2, 2, 5, 0, 0, time.UTC)

	// A JOB OF ITS OWN EACH CASE: an ended row's tombstone refuses its job id being kept again (#1201).
	for _, c := range []struct {
		end   KeptEnd
		ended int64
	}{
		{KeptEnd{JobID: "j99", RunID: 99}, 0},
		{KeptEnd{JobID: "j10", RunID: 10}, 1},
		{KeptEnd{JobID: "j0"}, 1},
	} {
		if _, err := a.KeepAssignments(t.Context(), smallSet, []KeptAssignment{
			{JobID: c.end.JobID, RunID: 10, RequestID: -1, ReceivedAt: at},
		}); err != nil {
			t.Fatalf("KeepAssignments: %v", err)
		}

		if ended, err := a.EndKeptAssignments(t.Context(), smallSet, []KeptEnd{c.end}); err != nil || ended != c.ended {
			t.Fatalf("ending run 10's row with %+v ended %d, %v; want %d", c.end, ended, err, c.ended)
		}
	}
}

// AN ENDED KEPT ASSIGNMENT REFUSES ITS REDELIVERY UNTIL ITS TOMBSTONE OUTLIVES IT (#1201): a message whose
// acknowledgement failed brings the assignment again after a start or a runnerless cancellation ended it,
// and keeping it again would hold a row no message ends. Ending it again changes nothing; once
// KeptTombstoneLife has passed, the next end prunes it, and only then may its job id be kept again.
func TestAnEndedKeptAssignmentRefusesItsRedeliveryUntilItsTombstoneOutlivesIt(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB)}, WithClock(clock.Now))
	job := KeptAssignment{JobID: "c4c8102e-dad1-51db-9fb9-16a53854de10", RunID: 46792319453, RequestID: -7,
		ReceivedAt: clock.Now()}
	other := KeptAssignment{JobID: "75c016c2-defc-56fa-a440-42e68ae328d3", RunID: 46792325346, RequestID: -3,
		ReceivedAt: clock.Now()}

	recorded, err := a.KeepAssignments(t.Context(), smallSet, []KeptAssignment{job})
	if err != nil || !reflect.DeepEqual(recorded, []string{job.JobID}) {
		t.Fatalf("KeepAssignments = %v, %v; want the job recorded", recorded, err)
	}

	if ended, err := a.EndKeptAssignments(t.Context(), smallSet, []KeptEnd{{JobID: job.JobID, RunID: job.RunID}}); err != nil || ended != 1 {
		t.Fatalf("EndKeptAssignments = %d, %v; want the row ended", ended, err)
	}

	// THE REDELIVERY, beside a job never kept, which is recorded.
	clock.advance(time.Minute)

	redelivered := job
	redelivered.ReceivedAt = clock.Now()

	recorded, err = a.KeepAssignments(t.Context(), smallSet, []KeptAssignment{redelivered, other})
	if err != nil || !reflect.DeepEqual(recorded, []string{other.JobID}) {
		t.Fatalf("a redelivery beside a new assignment: KeepAssignments = %v, %v; want only the new one", recorded, err)
	}

	rows, err := a.KeptAssignments(t.Context(), smallSet)
	if err != nil || len(rows) != 1 || rows[0].JobID != other.JobID {
		t.Fatalf("the live rows are %+v (%v), want only the new assignment", rows, err)
	}

	if ended, err := a.EndKeptAssignments(t.Context(), smallSet, []KeptEnd{{JobID: job.JobID}}); err != nil || ended != 0 {
		t.Fatalf("ending an ended row again: %d, %v; want nothing", ended, err)
	}

	// JUST BEFORE ITS LIFE ENDS, the tombstone still refuses the job.
	clock.advance(KeptTombstoneLife - 2*time.Minute)

	if _, err := a.EndKeptAssignments(t.Context(), smallSet, []KeptEnd{{JobID: other.JobID}}); err != nil {
		t.Fatalf("EndKeptAssignments: %v", err)
	}

	if recorded, err := a.KeepAssignments(t.Context(), smallSet, []KeptAssignment{redelivered}); err != nil || len(recorded) != 0 {
		t.Fatalf("a redelivery within the tombstone's life: KeepAssignments = %v, %v; want it refused", recorded, err)
	}

	// PAST IT, the next end prunes it, and the job id may be kept again.
	clock.advance(2 * time.Minute)

	if _, err := a.EndKeptAssignments(t.Context(), smallSet, []KeptEnd{{JobID: other.JobID}}); err != nil {
		t.Fatalf("EndKeptAssignments: %v", err)
	}

	if recorded, err := a.KeepAssignments(t.Context(), smallSet, []KeptAssignment{redelivered}); err != nil ||
		!reflect.DeepEqual(recorded, []string{job.JobID}) {
		t.Fatalf("a job id past its tombstone's life: KeepAssignments = %v, %v; want it recorded", recorded, err)
	}

	// A SCALE SET'S DELETION FORGETS ITS TOMBSTONES TOO, counting only the live rows it ended: the
	// job kept again is live, and the other's row is a tombstone.
	if gone, err := a.db.ForgetKeptAssignments(t.Context(), smallSet.Target, smallSet.ScaleSetID); err != nil || gone != 1 {
		t.Fatalf("ForgetKeptAssignments = %d, %v; want the one live row", gone, err)
	}

	if recorded, err := a.KeepAssignments(t.Context(), smallSet, []KeptAssignment{other}); err != nil ||
		!reflect.DeepEqual(recorded, []string{other.JobID}) {
		t.Fatalf("after the scale set was forgotten: KeepAssignments = %v, %v; want the tombstone gone too", recorded, err)
	}
}

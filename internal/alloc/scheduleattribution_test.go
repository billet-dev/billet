package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
)

// connectorHand is a connector's token, not its person's own hand.
var connectorHand = schedule.Attribution{Client: "billet-client.eyJuIjoiQ2xhdWRlIn0", OwnHand: false}

// A SCHEDULE RECORDS THE GRANT THAT MADE IT AND THE ONE THAT LAST CHANGED IT (#1656): a create both,
// an edit its own and never the maker's, a firing neither, each read back from the ledger.
func TestAScheduleRecordsWhoMadeAndLastChangedIt(t *testing.T) {
	t.Parallel()

	a, clock, g, made := scheduled(t)

	// MADE THROUGH BILLET'S COMMAND LINE, ITS OWNER'S OWN HAND, as scheduled() made it.
	if got, err := a.Schedule(t.Context(), made.ID); err != nil || got.MadeBy != cliHand || got.ChangedBy != cliHand {
		t.Fatalf("a schedule made through billet's command line reads made by %+v, changed by %+v (%v)", got.MadeBy,
			got.ChangedBy, err)
	}

	req := scheduleRequest("weekly")
	req.By = connectorHand

	s, err := a.CreateSchedule(t.Context(), req, quotas())
	if err != nil {
		t.Fatal(err)
	}

	read := func(id string) schedule.Schedule {
		t.Helper()

		got, err := a.Schedule(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	if got := read(s.ID); got.MadeBy != connectorHand || got.ChangedBy != connectorHand {
		t.Fatalf("made by %+v, changed by %+v; want the connector's for both", got.MadeBy, got.ChangedBy)
	}

	edited, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.Prompt = "Fix the other flaky test."

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := read(s.ID); got.MadeBy != connectorHand || got.ChangedBy != cliHand {
		t.Fatalf("after an edit by billet's command line: made by %+v, changed by %+v", got.MadeBy, got.ChangedBy)
	}

	// A FIRING IS NO CHANGE of its schedule's.
	clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

	if _, fired, err := a.FireSlot(t.Context(), s.ID, homed(t, a, g)); err != nil || !fired {
		t.Fatalf("FireSlot: fired %t (%v)", fired, err)
	}

	if got := read(s.ID); got.Epoch == edited.Epoch || got.MadeBy != connectorHand || got.ChangedBy != cliHand {
		t.Errorf("after a firing (epoch %d, was %d): made by %+v, changed by %+v; want them as the edit left them",
			got.Epoch, edited.Epoch, got.MadeBy, got.ChangedBy)
	}
}

// A SCHEDULE IS MADE AND CHANGED ONLY BY A GRANT BILLET RECORDS (#1656), and no edit rewrites either
// record: a create or an edit naming no grant, or one billet would not record, is refused with
// nothing written.
func TestAScheduleIsMadeAndChangedOnlyByARecordedGrant(t *testing.T) {
	t.Parallel()

	a, _, _, s := scheduled(t)

	for name, by := range map[string]schedule.Attribution{
		"no grant":      {},
		"not printable": {Client: "billet cli", OwnHand: true},
		"too long":      {Client: strings.Repeat("a", schedule.MaxAttributionClient+1), OwnHand: true},
	} {
		req := scheduleRequest("refused")
		req.By = by

		if _, err := a.CreateSchedule(t.Context(), req, quotas()); err == nil {
			t.Errorf("%s: a create was recorded", name)
		}

		if _, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, by, func(s *schedule.Schedule) error {
			s.Prompt = "Refused."

			return nil
		}); err == nil {
			t.Errorf("%s: an edit was recorded", name)
		}
	}

	held, err := a.SchedulesOf(t.Context(), s.OwnerID, true, 10)
	if err != nil || len(held) != 1 || held[0].Prompt != s.Prompt || held[0].Epoch != s.Epoch {
		t.Fatalf("the owner holds %+v (%v); want the one schedule as it was", held, err)
	}

	for name, rewrite := range map[string]func(*schedule.Schedule){
		"its maker":         func(s *schedule.Schedule) { s.MadeBy = connectorHand },
		"its last changer":  func(s *schedule.Schedule) { s.ChangedBy = connectorHand },
		"its maker, erased": func(s *schedule.Schedule) { s.MadeBy = schedule.Attribution{} },
	} {
		if _, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, cliHand, func(s *schedule.Schedule) error {
			rewrite(s)

			return nil
		}); !errors.Is(err, ErrScheduleRefused) {
			t.Errorf("an edit rewriting %s answered %v, want refused", name, err)
		}
	}
}

// A SCHEDULE WRITTEN BEFORE BILLET RECORDED ITS GRANTS READS AS NO RECORD (#1656), whatever its
// own_hand column holds: could-not-tell, never a grant that was not its owner's own hand.
func TestAScheduleWithNoRecordedGrantReadsAsNone(t *testing.T) {
	t.Parallel()

	a, _, _, s := scheduled(t)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_schedules SET made_by_client = '', made_own_hand = 1,
			changed_by_client = '', changed_own_hand = 0 WHERE id = $1`, s.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	got, err := a.Schedule(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.MadeBy.Recorded() || got.MadeBy.OwnHand || got.ChangedBy.Recorded() {
		t.Fatalf("an unrecorded schedule reads made by %+v, changed by %+v; want no record", got.MadeBy,
			got.ChangedBy)
	}

	// AN EDIT OF IT RECORDS ITS OWN GRANT, the maker staying unrecorded.
	if _, err := a.EditSchedule(t.Context(), s.ID, got.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.Prompt = "Fix it."

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if after, err := a.Schedule(t.Context(), s.ID); err != nil || after.MadeBy.Recorded() || after.ChangedBy != cliHand {
		t.Errorf("after an edit: made by %+v, changed by %+v (%v)", after.MadeBy, after.ChangedBy, err)
	}
}

// A TASK REQUEST RECORDS THE GRANT THAT DECIDED IT (#1656): a confirm that rides its first launch,
// a discard and a delivery's settlement each, read back; a request decided by no recorded grant
// reads as none, never as one that was not its owner's own hand.
func TestATaskRequestRecordsTheGrantThatDecidedIt(t *testing.T) {
	t.Parallel()

	a, golden := newTaskAllocator(t, TaskWireVersion)

	decided := func(id string) workspace.TaskRequest {
		t.Helper()

		got, err := a.TaskRequest(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	ask := func(name string) workspace.TaskRequest {
		t.Helper()

		ws, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, name, nil))
		if err != nil {
			t.Fatal(err)
		}

		req, err := a.RecordTaskRequest(t.Context(), anAsk(ws.ID))
		if err != nil {
			t.Fatal(err)
		}

		return req
	}

	rode := ask("rode")
	if err := a.RideTaskRequest(t.Context(), rode.ID, "octocat", "billet-cli", true); err != nil {
		t.Fatal(err)
	}

	if got := decided(rode.ID); got.DecidedBy != "octocat" || got.DecidedByClient != "billet-cli" || !got.DecidedOwnHand {
		t.Errorf("a ridden confirm reads decided by %q through %q, own hand %t", got.DecidedBy, got.DecidedByClient,
			got.DecidedOwnHand)
	}

	discarded := ask("discarded")
	if err := a.DecideTaskRequest(t.Context(), discarded.ID, TaskDecision{From: workspace.TaskWaiting,
		To: workspace.TaskDiscarded, By: "octocat", Client: "billet-client.eyJuIjoiQ2xhdWRlIn0"}); err != nil {
		t.Fatal(err)
	}

	if got := decided(discarded.ID); got.DecidedByClient != "billet-client.eyJuIjoiQ2xhdWRlIn0" || got.DecidedOwnHand {
		t.Errorf("a discard by a connector reads through %q, own hand %t", got.DecidedByClient, got.DecidedOwnHand)
	}

	// A SETTLEMENT CARRIES ITS CONFIRM'S GRANT, and one of none, none.
	delivered := ask("delivered")
	for _, d := range []TaskDecision{
		{From: workspace.TaskWaiting, To: workspace.TaskDelivering, By: "octocat", Client: "session", OwnHand: true},
		{From: workspace.TaskDelivering, To: workspace.TaskUnknown, By: "octocat", OwnHand: true},
	} {
		if err := a.DecideTaskRequest(t.Context(), delivered.ID, d); err != nil {
			t.Fatal(err)
		}

		got := decided(delivered.ID)
		if got.DecidedByClient != d.Client || got.DecidedOwnHand != (d.Client != "") {
			t.Errorf("%s: reads through %q, own hand %t; want %q, %t", d.To, got.DecidedByClient,
				got.DecidedOwnHand, d.Client, d.Client != "")
		}
	}
}

// AN EDIT THAT CHANGES NOTHING WRITES NOTHING (#1656): a grant asking for what already stands (a
// pause of a paused schedule, an empty change) leaves the record of the last grant that changed
// something, and the schedule's epoch, as they were.
func TestAnEditThatChangesNothingKeepsItsLastChanger(t *testing.T) {
	t.Parallel()

	a, clock, _, s := scheduled(t)

	if _, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.PausedAt = time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	paused, err := a.Schedule(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}

	// LATER, so a no-op that was written would move its update time.
	clock.set(time.Date(2026, 12, 3, 8, 30, 0, 0, time.UTC))

	for name, edit := range map[string]func(*schedule.Schedule){
		"an empty change":         func(*schedule.Schedule) {},
		"a pause of a paused one": func(s *schedule.Schedule) { s.PausedAt = paused.PausedAt },
		"its own prompt, again":   func(s *schedule.Schedule) { s.Prompt = paused.Prompt },
		// A FRACTION OF A SECOND, which the ledger does not hold.
		"its time limit and half a second": func(s *schedule.Schedule) {
			s.TimeLimit = paused.TimeLimit + 500*time.Millisecond
		},
	} {
		got, err := a.EditSchedule(t.Context(), s.ID, paused.Epoch, connectorHand, func(s *schedule.Schedule) error {
			edit(s)

			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		read, err := a.Schedule(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}

		if got.Epoch != paused.Epoch || read.Epoch != paused.Epoch || read.ChangedBy != cliHand ||
			!read.UpdatedAt.Equal(paused.UpdatedAt) {
			t.Errorf("%s: answered epoch %d, reads epoch %d changed by %+v at %v; want epoch %d, %+v at %v", name,
				got.Epoch, read.Epoch, read.ChangedBy, read.UpdatedAt, paused.Epoch, cliHand, paused.UpdatedAt)
		}
	}
}

// A CREATE ANSWERS THE TIME LIMIT THE LEDGER HOLDS (#1656): whole seconds, a fraction dropped, as
// what it returns and as what it reads back.
func TestACreateAnswersTheTimeLimitItHolds(t *testing.T) {
	t.Parallel()

	a, _, _, _ := scheduled(t)

	req := scheduleRequest("fractional")
	req.TimeLimit = time.Hour + 500*time.Millisecond

	s, err := a.CreateSchedule(t.Context(), req, quotas())
	if err != nil {
		t.Fatal(err)
	}

	read, err := a.Schedule(t.Context(), s.ID)
	if err != nil || s.TimeLimit != time.Hour || read.TimeLimit != time.Hour {
		t.Errorf("a create of 1h and half a second answered %v and reads %v (%v); want 1h for both", s.TimeLimit,
			read.TimeLimit, err)
	}
}

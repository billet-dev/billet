package rollout

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/state"
)

// watched is a finished rollout, its control plane and one host moved at noon, whose
// ledger holds the jobs a test puts in it.
type watched struct {
	t    *testing.T
	db   *state.DB
	s    *Store
	at   time.Time
	jobs int
	r    *Rollout
}

var noon = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func newWatched(t *testing.T) *watched {
	t.Helper()

	w := &watched{t: t, at: noon.Add(-time.Minute)}
	w.db, w.s = open(t)
	w.s.now = func() time.Time { return w.at }

	r, err := w.s.Start(t.Context(), StartRequest{Channel: "stable", TargetVersion: targetVersion,
		TargetDigest: targetDigest, PriorVersion: "v0.3.26", Policy: DefaultPolicy(), CreatedBy: "automatic",
		Nodes: []string{"epyc-1", "epyc-2"}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	r.ControllerPhase = PhaseCommitted
	w.r = r
	w.exec(`INSERT INTO release_watermark (id, release, recorded_at) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET release = excluded.release, recorded_at = excluded.recorded_at`,
		targetVersion, ts(noon))
	w.runs("epyc-1", "firecracker")
	w.exec(`UPDATE rollouts SET controller_phase = 'committed' WHERE id = $1`, r.ID)
	w.exec(`UPDATE rollout_nodes SET phase = 'committed', updated_at = $1 WHERE node = 'epyc-1'`, ts(noon))

	return w
}

func (w *watched) exec(query string, args ...any) {
	w.t.Helper()

	if err := w.db.Tx(w.t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(w.t.Context(), query, args...)

		return err
	}); err != nil {
		w.t.Fatalf("exec: %v", err)
	}
}

// runs registers a host over one backend.
func (w *watched) runs(host, provider string) {
	w.t.Helper()

	w.exec(`INSERT INTO nodes (name, provider, last_seen_at) VALUES ($1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET provider = excluded.provider`, host, provider, ts(noon))
}

// The outcomes a test gives its jobs.
const (
	ran       = `started_at = $1, finished_at = $1`
	red       = `started_at = $1, finished_at = $1, result = 'failed', result_at = $1`
	missed    = `launched_at = $1, finished_at = $1, failure_reason = 'billet:launch-failed'`
	refused   = `finished_at = $1, failure_reason = 'billet:launch-failed'`
	stranded  = `launched_at = $1, finished_at = $1, failure_reason = 'billet:launch-failed', stranded = 'stranded', stranded_at = $1`
	lost      = `started_at = $1, finished_at = $1, disruption = 'guest-absent', disrupted_at = $1`
	forgotten = `started_at = $1, disruption = 'node-forgotten', disrupted_at = $1`
	reclaimed = `started_at = $1, finished_at = $1, disruption = 'reclaimed', disrupted_at = $1`
	cancelled = `finished_at = $1`
	queued    = `finished_at = $2`
)

// add puts n jobs in the ledger, queued at at and known what became of a second later.
func (w *watched) add(n int, at time.Time, node, provider, became string) {
	w.t.Helper()

	for range n {
		w.jobs++
		id := fmt.Sprintf("j%d", w.jobs)
		w.exec(`INSERT INTO job_history (lease_id, tier, node, chosen_provider, queued_at)
			VALUES ($1, 'linux', $2, $3, $4)`, id, node, provider, watchStamp(at))

		if became != queued {
			w.exec(`UPDATE job_history SET `+became+` WHERE lease_id = $2`, watchStamp(at.Add(time.Second)), id)
		}
	}
}

// look is the steps as the ledger holds them at at.
func (w *watched) look(at time.Time) []WatchStep {
	w.t.Helper()

	w.at = at

	steps, err := w.s.Watch(w.t.Context(), w.r, nil)
	if err != nil || len(steps) != 2 || steps[0].Host != "" || steps[1].Host != "epyc-1" {
		w.t.Fatalf("Watch = %+v, %v, want the control plane and epyc-1", steps, err)
	}

	return steps
}

// A LAUNCH GITHUB REGISTERED NO RUNNER FOR counts, and is counted apart.
func TestALaunchThatRegisteredNothingIsCountedApart(t *testing.T) {
	t.Parallel()

	w := newWatched(t)
	w.add(2, noon.Add(watchSettle), "epyc-1", "firecracker", missed)
	w.add(3, noon.Add(watchSettle), "epyc-1", "firecracker", `registered_at = $1, `+missed)

	for _, step := range w.look(noon.Add(watchSettle + 2*time.Minute)) {
		if step.LaunchFailed != 5 || step.Unregistered != 2 || step.Verdict != WatchHolds {
			t.Errorf("the step is %+v, want 5 failed launches, 2 of them unregistered, and a hold", step)
		}
	}
}

func TestAReleaseIsJudgedByItsOwnFailures(t *testing.T) {
	t.Parallel()

	settled := noon.Add(watchSettle)

	for _, tc := range []struct {
		name string
		put  func(w *watched)
		at   time.Duration
		// controller and host are the verdicts; jobs and bad what the host's step counts.
		controller, host WatchVerdict
		jobs, bad        int
	}{
		{name: "enough good jobs", put: func(w *watched) { w.add(50, settled, "epyc-1", "firecracker", ran) },
			at: watchLeast, controller: WatchGoesOn, host: WatchGoesOn, jobs: 50},
		{name: "enough jobs too soon", put: func(w *watched) { w.add(50, settled, "epyc-1", "firecracker", ran) },
			at: watchLeast - time.Minute, controller: WatchWaiting, host: WatchWaiting, jobs: 50},
		{name: "one job short", put: func(w *watched) { w.add(49, settled, "epyc-1", "firecracker", ran) },
			at: watchLeast, controller: WatchWaiting, host: WatchWaiting, jobs: 49},
		{name: "red jobs are the code's", put: func(w *watched) { w.add(50, settled, "epyc-1", "firecracker", red) },
			at: watchLeast, controller: WatchGoesOn, host: WatchGoesOn, jobs: 50},
		{name: "five failed launches hold at once", put: func(w *watched) { w.add(5, settled, "epyc-1", "firecracker", missed) },
			at: 2 * time.Minute, controller: WatchHolds, host: WatchHolds, jobs: 5, bad: 5},
		{name: "four do not", put: func(w *watched) { w.add(4, settled, "epyc-1", "firecracker", missed) },
			at: 2 * time.Minute, controller: WatchWaiting, host: WatchWaiting, jobs: 4, bad: 4},
		{name: "a launch GitHub's offer outlived counts too", put: func(w *watched) {
			w.add(5, settled, "epyc-1", "firecracker", stranded)
		}, at: 2 * time.Minute, controller: WatchHolds, host: WatchHolds, jobs: 5, bad: 5},
		{name: "five lost jobs hold", put: func(w *watched) { w.add(5, settled, "epyc-1", "firecracker", lost) },
			at: 2 * time.Minute, controller: WatchHolds, host: WatchHolds, jobs: 5, bad: 5},
		{name: "five jobs of a host not heard from say nothing yet", put: func(w *watched) {
			w.add(5, settled, "epyc-1", "firecracker", forgotten)
		}, at: 2 * time.Minute, controller: WatchWaiting, host: WatchWaiting, jobs: 5},
		{name: "nor where they succeeded", put: func(w *watched) {
			w.add(5, settled, "epyc-1", "firecracker", forgotten+`, result = 'succeeded'`)
		}, at: 2 * time.Minute, controller: WatchWaiting, host: WatchWaiting, jobs: 5},
		{name: "and hold where they did not", put: func(w *watched) {
			w.add(5, settled, "epyc-1", "firecracker", forgotten+`, result = 'failed'`)
		}, at: 2 * time.Minute, controller: WatchHolds, host: WatchHolds, jobs: 5, bad: 5},
		{name: "a reclaimed machine is not billet's", put: func(w *watched) { w.add(50, settled, "epyc-1", "ec2", reclaimed) },
			at: watchLeast, controller: WatchGoesOn, host: WatchGoesOn, jobs: 50},
		{name: "failures before it settled", put: func(w *watched) {
			w.add(9, settled.Add(-time.Second), "epyc-1", "firecracker", missed)
		}, at: 2 * time.Minute, controller: WatchWaiting, host: WatchWaiting},
		{name: "launches cancelled or refused before they began", put: func(w *watched) {
			w.add(9, settled, "epyc-1", "firecracker", refused)
		}, at: watchMost, controller: WatchTooFew, host: WatchTooFew},
		{name: "another host's failures are not this one's", put: func(w *watched) {
			w.add(5, settled, "epyc-2", "firecracker", missed)
		}, at: 2 * time.Minute, controller: WatchHolds, host: WatchWaiting},
		{name: "under the share", put: func(w *watched) {
			w.add(251, settled, "epyc-1", "firecracker", ran)
			w.add(5, settled, "epyc-1", "firecracker", missed)
		}, at: watchLeast, controller: WatchGoesOn, host: WatchGoesOn, jobs: 256, bad: 5},
		{name: "at the share", put: func(w *watched) {
			w.add(245, settled, "epyc-1", "firecracker", ran)
			w.add(5, settled, "epyc-1", "firecracker", missed)
		}, at: watchLeast, controller: WatchHolds, host: WatchHolds, jobs: 250, bad: 5},
		{name: "jobs with no outcome are not counted", put: func(w *watched) {
			w.add(50, settled, "epyc-1", "firecracker", queued)
			w.add(50, settled, "epyc-1", "firecracker", cancelled)
		}, at: watchLeast, controller: WatchWaiting, host: WatchWaiting},
		{name: "four quiet hours", put: func(w *watched) { w.add(3, settled, "epyc-1", "firecracker", ran) },
			at: watchMost, controller: WatchTooFew, host: WatchTooFew, jobs: 3},
		{name: "four quiet hours and a failure", put: func(w *watched) {
			w.add(3, settled, "epyc-1", "firecracker", ran)
			w.add(1, settled, "epyc-1", "firecracker", missed)
		}, at: watchMost, controller: WatchHolds, host: WatchHolds, jobs: 4, bad: 1},
		{name: "a Mac needs fewer", put: func(w *watched) {
			// STILL RUNNING, so no job's row says what it runs on yet.
			w.runs("epyc-1", "tart")
			w.add(20, settled, "epyc-1", "", ran)
		},
			at: watchLeast, controller: WatchWaiting, host: WatchGoesOn, jobs: 20},
		{name: "a failure after it passed changes nothing", put: func(w *watched) {
			w.add(50, settled, "epyc-1", "firecracker", ran)
			w.add(9, settled.Add(time.Hour), "epyc-1", "firecracker", missed)
		}, at: 2 * time.Hour, controller: WatchGoesOn, host: WatchGoesOn, jobs: 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			w := newWatched(t)
			tc.put(w)
			steps := w.look(settled.Add(tc.at))

			if steps[0].Verdict != tc.controller || steps[1].Verdict != tc.host {
				t.Errorf("the control plane is judged %s and the host %s, want %s and %s", steps[0].Verdict,
					steps[1].Verdict, tc.controller, tc.host)
			}

			if h := steps[1]; h.Jobs != tc.jobs || h.LaunchFailed+h.Lost != tc.bad {
				t.Errorf("the host's step counts %d jobs and %d failures, want %d and %d", h.Jobs,
					h.LaunchFailed+h.Lost, tc.jobs, tc.bad)
			}
		})
	}
}

// WHAT IS USUAL is the middle day of the seven before, so one terrible day hides nothing,
// and the release's own jobs are never part of it.
func TestAReleaseIsComparedWithTheDaysBeforeIt(t *testing.T) {
	t.Parallel()

	settled := noon.Add(watchSettle)

	for _, tc := range []struct {
		name string
		// bad is how many of each earlier day's 100 launches failed.
		bad  []int
		want WatchVerdict
		days int
	}{
		{"nothing before", nil, WatchHolds, 0},
		{"clean days", []int{0, 0, 0, 0, 0, 0, 0}, WatchHolds, 7},
		{"one terrible day", []int{0, 0, 80, 0, 0, 0, 0}, WatchHolds, 7},
		{"always this bad", []int{2, 2, 2, 2, 2, 2, 2}, WatchGoesOn, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			w := newWatched(t)

			for day, bad := range tc.bad {
				at := noon.Add(-time.Duration(day)*24*time.Hour - time.Hour)
				w.add(100-bad, at, "epyc-1", "firecracker", ran)
				w.add(bad, at, "epyc-1", "firecracker", missed)

				// AND A MAC'S WORSE DAYS ARE NOT A LINUX HOST'S.
				w.add(25, at, "mac-1", "tart", missed)
			}

			// 5 of 60 is 8%: over the 2% floor and under five times a usual 2%.
			w.add(55, settled, "epyc-1", "firecracker", ran)
			w.add(5, settled, "epyc-1", "firecracker", missed)

			step := w.look(settled.Add(watchLeast))[1]
			if step.Verdict != tc.want || step.UsualDays != tc.days {
				t.Errorf("judged %s against %.3f over %d days, want %s over %d", step.Verdict, step.Usual,
					step.UsualDays, tc.want, tc.days)
			}
		})
	}
}

// A LATER RELEASE TOOK THE MARK, so when this one's control plane moved is not known, and
// that is said rather than judged.
func TestAControlPlaneWhoseMoveIsNotRecordedIsUnknown(t *testing.T) {
	t.Parallel()

	w := newWatched(t)
	w.exec(`UPDATE release_watermark SET release = $1`, newerVersion)

	if got := w.look(noon.Add(watchMost + time.Hour))[0]; got.Verdict != WatchUnknown || !got.From.IsZero() {
		t.Errorf("the control plane's step is %+v, want unknown", got)
	}
}

// THE SAME VERSION SERVED BEFORE THIS ROLLOUT, so its mark is of other bytes or another
// rollout, and this one's control plane is not judged by the jobs that ran then.
func TestAMarkFromBeforeTheRolloutIsNotItsStep(t *testing.T) {
	t.Parallel()

	w := newWatched(t)
	w.exec(`UPDATE release_watermark SET recorded_at = $1`, ts(noon.Add(-time.Hour)))

	if got := w.look(noon.Add(watchMost + time.Hour))[0]; got.Verdict != WatchUnknown || !got.From.IsZero() {
		t.Errorf("the control plane's step is %+v, want unknown", got)
	}
}

// A STEP ALREADY DECIDED is not read again.
func TestADecidedStepIsNotJudgedAgain(t *testing.T) {
	t.Parallel()

	w := newWatched(t)
	w.add(5, noon.Add(watchSettle), "epyc-1", "firecracker", missed)
	w.at = noon.Add(watchSettle + 2*time.Minute)

	steps, err := w.s.Watch(t.Context(), w.r, func(host string) bool { return host == "" })
	if err != nil || len(steps) != 2 || steps[0].Verdict != WatchUnknown || steps[1].Verdict != WatchHolds {
		t.Errorf("Watch = %+v, %v, want the host alone judged", steps, err)
	}
}

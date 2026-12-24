package browser

import (
	"testing"
	"time"
)

// A TIMEOUT ASKS ONLY OF A SESSION THAT MAY STILL BE ASKED, AND SAYS WHICH: a start not
// proved by its bound, a deadline passed, an idle running session; never one already
// asked or ended, and never an idle timeout of one still starting.
func TestATimeoutAsksForTheReleaseItIsFor(t *testing.T) {
	t.Parallel()

	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	base := Session{State: StateRunning, CreatedAt: created, LastActivity: created.Add(time.Minute),
		IdleTimeout: 5 * time.Minute, Deadline: created.Add(time.Hour), StartBy: created.Add(2 * time.Minute)}

	cases := []struct {
		name string
		edit func(*Session)
		at   time.Duration
		want ReleaseReason
	}{
		{"running and active", func(*Session) {}, 3 * time.Minute, ""},
		{"idle from its last activity", func(*Session) {}, 6 * time.Minute, ReleaseIdleTimeout},
		{"idle from its creation when it had none", func(s *Session) { s.LastActivity = time.Time{} },
			5 * time.Minute, ReleaseIdleTimeout},
		// FROM ITS LAST ACTIVITY, NOT ITS CREATION: five minutes after creation, but only
		// four and a half after it was last used.
		{"active a minute in, five and a half minutes after creation", func(*Session) {}, 5*time.Minute + 30*time.Second,
			""},
		// AND NOT FROM THE ZERO TIME when it had none.
		{"no activity yet, four minutes in", func(s *Session) { s.LastActivity = time.Time{} }, 4 * time.Minute, ""},
		{"past its deadline", func(s *Session) { s.LastActivity = created.Add(59 * time.Minute) }, time.Hour,
			ReleaseAbsoluteTimeout},
		{"starting past its bound", func(s *Session) { s.State = StateStarting }, 2 * time.Minute,
			ReleaseFailedStart},
		{"starting is never idle", func(s *Session) { s.State, s.StartBy = StateStarting, created.Add(time.Hour) },
			10 * time.Minute, ""},
		{"already asked", func(s *Session) { s.Request = RequestRelease }, 2 * time.Hour, ""},
		{"releasing", func(s *Session) { s.State = StateReleasing }, 2 * time.Hour, ""},
		{"ended", func(s *Session) { s.State = StateReleased }, 2 * time.Hour, ""},
	}

	for _, tc := range cases {
		s := base
		tc.edit(&s)

		got, due := s.Due(created.Add(tc.at), NodeContact{Live: true, Since: created.Add(-time.Hour)})
		if got != tc.want || due != (tc.want != "") {
			t.Errorf("%s: Due = %q, %t; want %q", tc.name, got, due, tc.want)
		}
	}
}

// A SESSION IS NEVER IDLE WHILE ITS NODE IS AWAY (#2318), idles whole from its node's return and
// no longer, and its deadline and its start's bound run on whatever its node does.
func TestANodesAbsenceHoldsOnlyTheIdleTimeout(t *testing.T) {
	t.Parallel()

	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	back := func(at time.Duration) NodeContact { return NodeContact{Live: true, Since: created.Add(at)} }
	base := Session{State: StateRunning, CreatedAt: created, LastActivity: created.Add(10 * time.Minute),
		IdleTimeout: 5 * time.Minute, Deadline: created.Add(time.Hour), StartBy: created.Add(2 * time.Minute)}
	starting := base
	starting.State = StateStarting

	for name, tc := range map[string]struct {
		s    Session
		node NodeContact
		at   time.Duration
		want ReleaseReason
	}{
		"away, long unused":           {base, NodeContact{Since: created}, 50 * time.Minute, ""},
		"never known":                 {base, NodeContact{}, 50 * time.Minute, ""},
		"away, past its deadline":     {base, NodeContact{Since: created}, time.Hour, ReleaseAbsoluteTimeout},
		"away, start never proved":    {starting, NodeContact{}, 2 * time.Minute, ReleaseFailedStart},
		"back, within its timeout":    {base, back(30 * time.Minute), 34 * time.Minute, ""},
		"back, a whole timeout ago":   {base, back(30 * time.Minute), 35 * time.Minute, ReleaseIdleTimeout},
		"back, past its deadline":     {base, back(58 * time.Minute), time.Hour, ReleaseAbsoluteTimeout},
		"used since its node is back": {base, back(8 * time.Minute), 14 * time.Minute, ""},
	} {
		if got, due := tc.s.Due(created.Add(tc.at), tc.node); got != tc.want || due != (tc.want != "") {
			t.Errorf("%s: Due = %q, %t; want %q", name, got, due, tc.want)
		}
	}
}

// THE VOCABULARIES ARE CLOSED, and the zero request is none.
func TestTheVocabulariesAreClosed(t *testing.T) {
	t.Parallel()

	for _, s := range []State{StateStarting, StateRunning, StateReleasing, StateReleased, StateFailed} {
		if !s.Valid() {
			t.Errorf("state %q is not valid", s)
		}
	}

	if State("suspended").Valid() || Request("suspend").Valid() || ReleaseReason("").Valid() {
		t.Error("a word outside the vocabulary is valid")
	}

	if !RequestNone.Valid() || StateRunning.Terminal() || !StateFailed.Terminal() {
		t.Error("the zero request or the terminal states are wrong")
	}
}

// A RUN'S ANSWERED SIGN-IN IS THE PROBE'S OWN WORD (#2111): each literal the API's document reads is the
// SignIn it stands for, and a probed one is one of them.
func TestARunsSignInIsTheProbesWord(t *testing.T) {
	t.Parallel()

	for run, probe := range map[RunSignIn]SignIn{
		RunSignedIn: SignInSignedIn, RunSignedOut: SignInSignedOut, RunUnknown: SignInUnknown,
	} {
		if string(run) != string(probe) || !run.Probed() {
			t.Errorf("the run's sign-in %q is not the probe's %q, or is not probed", run, probe)
		}
	}
}

// A SAVE HAS ITS TIMEOUT FROM ITS RELEASE OR FROM ITS NODE'S RETURN SINCE, and never past
// MaxSaveHold from the release (#2557).
func TestASaveIsHeldForItsNode(t *testing.T) {
	t.Parallel()

	released := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		timeout time.Duration
		node    NodeContact
		want    time.Duration
	}{
		"a node there all along":      {10 * time.Minute, NodeContact{Live: true, Since: released.Add(-time.Hour)}, 10 * time.Minute},
		"a node back since":           {10 * time.Minute, NodeContact{Live: true, Since: released.Add(20 * time.Minute)}, 30 * time.Minute},
		"a node back near the last":   {10 * time.Minute, NodeContact{Live: true, Since: released.Add(55 * time.Minute)}, MaxSaveHold},
		"a node away":                 {10 * time.Minute, NodeContact{Since: released.Add(-time.Hour)}, MaxSaveHold},
		"a node away, a longer save":  {2 * time.Hour, NodeContact{}, 2 * time.Hour},
		"a node there, a longer save": {2 * time.Hour, NodeContact{Live: true}, 2 * time.Hour},
		"a node back, a longer save":  {2 * time.Hour, NodeContact{Live: true, Since: released.Add(time.Hour)}, 2 * time.Hour},
	} {
		if got := SaveBy(released, tc.timeout, tc.node).Sub(released); got != tc.want {
			t.Errorf("%s: a save is held %s from its release, want %s", name, got, tc.want)
		}
	}
}

//go:build linux

package guestbrowser

import (
	"testing"
	"time"
)

// A REAL START IS SAID WHOLE (BILLET_TEST_CHROME): its steps add up to the time its caller waited,
// Chrome's own among them took some, each with the counters this kernel answers, in both modes.
func TestRealChromeSaysWhereItsStartWent(t *testing.T) {
	r := newRealEngine(t)

	for _, mode := range []Mode{ModeHeadful, ModeHeadless} {
		id := desktopIdentity().Chosen()
		id.Mode = mode

		began := time.Now()

		started, err := r.Start(t.Context(), id, true, nil, false, nil)
		took := time.Since(began).Milliseconds()

		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}

		steps, err := r.Steps(started.Launch)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}

		var sum int64

		steps.Each(func(name string, s StartStep) {
			sum += s.Millis

			if s.MajorFaults == nil || s.ReadKiB == nil {
				t.Errorf("%s: %s says no counter: %+v", mode, name, s)

				return
			}

			t.Logf("%s: %s took %d ms, %d major faults, %d KiB read", mode, name, s.Millis, *s.MajorFaults, *s.ReadKiB)
		})

		// EACH STEP LOSES UNDER A MILLISECOND to its rounding, and little runs after the last.
		if sum > took || took-sum > 250 {
			t.Errorf("%s: the steps add up to %d ms of the %d the start took", mode, sum, took)
		}

		if steps.Answer.Millis == 0 || steps.Page.Millis == 0 {
			t.Errorf("%s: Chrome's own steps took no time: %+v", mode, steps)
		}

		if _, err := r.Stop(t.Context(), started.Launch, false); err != nil {
			t.Fatalf("%s: the stop: %v", mode, err)
		}
	}
}

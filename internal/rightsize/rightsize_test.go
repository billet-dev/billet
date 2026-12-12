package rightsize

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// A RUN SAYS SOMETHING OF ITS SHAPE ONLY WHEN IT RAN TO A RESULT OF ITS OWN: a failed run does,
// since being killed for memory is how a job fails; a canceled run was stopped by somebody, a run
// with no result never finished, and one billet disrupted was ended by billet.
func TestOnlyARunThatRanToItsOwnResultCounts(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	run := func(result, disruption string) *alloc.JobFact {
		return &alloc.JobFact{Result: result, Disruption: disruption, StartedAt: at, ResultAt: at.Add(time.Minute)}
	}
	for name, tc := range map[string]struct {
		f    *alloc.JobFact
		want bool
	}{
		"succeeded": {run("succeeded", ""), true},
		"failed":    {run("failed", ""), true},
		// THE LEDGER'S OWN WORD, never the constant compared against it.
		"canceled":  {run("canceled", ""), false},
		"no result": {run("", ""), false},
		"disrupted": {run("failed", "spot"), false},
	} {
		if got := rightsizeRunCounts(tc.f); got != tc.want {
			t.Errorf("%s: counts %t, want %t", name, got, tc.want)
		}
	}
}

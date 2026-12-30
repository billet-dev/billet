package launchd

import (
	"testing"

	"github.com/billet-dev/billet/deploy"
)

// launchd KEEPS SHOWING THE LAST RUN'S STATUS once the next one runs, so it is read only
// while nothing runs, and only for a service that was not loaded before.
func TestEndedWithReadsAStatusOnlyWhileNothingRuns(t *testing.T) {
	const refused = "last exit code = 76: EX_PROTOCOL"

	for name, c := range map[string]struct {
		prints []reply
		after  string
		want   bool
		err    bool
	}{
		"refused": {prints: []reply{{out: printOut("state = spawn scheduled", "runs = 1", refused)}}, want: true},
		"running again, then refused": {prints: []reply{
			{out: printOut("state = running", "pid = 42", "runs = 2", refused)},
			{out: printOut("state = spawn scheduled", "runs = 2", refused)},
		}, want: true},
		"running again":             {prints: []reply{{out: printOut("state = running", "pid = 42", "runs = 2", refused)}}},
		"running, its pid not said": {prints: []reply{{out: printOut("state = running", "runs = 2", refused)}}},
		"a pid that is no process":  {prints: []reply{{out: printOut("state = spawn scheduled", "pid = 0", "runs = 1", refused)}}},
		"stopped for good":          {prints: []reply{{out: printOut("state = not running", "runs = 1", refused)}}, want: true},
		"another status":            {prints: []reply{{out: printOut("state = spawn scheduled", "runs = 1", "last exit code = 1")}}},
		"killed": {prints: []reply{{out: printOut("state = spawn scheduled", "runs = 1",
			"last terminating signal = Killed: 9")}}},
		"not run yet": {prints: []reply{{out: printOut("state = spawn scheduled", "runs = 0", "last exit code = (never exited)")}}},
		"loaded before": {prints: []reply{{out: printOut("state = spawn scheduled", "runs = 2", refused)}},
			after: "1", err: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{t: t, ticks: 5, replies: map[string][]reply{"print": c.prints}}

			got, err := f.converger(t).EndedWith(t.Context(), deploy.NodeAgentLabel, c.after, 76)
			if got != c.want || (err != nil) != c.err {
				t.Errorf("it answered %v and %v, want %v and an error %v", got, err, c.want, c.err)
			}
		})
	}
}

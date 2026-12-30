package lifeops

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/billet-dev/billet/deploy"
)

// THE STATUS IS THIS START'S AND A MAIN PROCESS'S OWN, in the values systemd 255 was
// measured to give (2026-12-29); anything else is no, and an unread answer is an error.
func TestEndedWithTakesOnlyTheAskedStartsOwnStatus(t *testing.T) {
	const refused = 76

	type end struct {
		pid, started, code, status string
		fails                      bool
	}

	exited := end{"0", "200", "1", "76", false}

	for name, c := range map[string]struct {
		ends []end
		want bool
		err  bool
	}{
		"refused":                         {ends: []end{exited}, want: true},
		"refused again after its restart": {ends: []end{{"9", "200", "0", "0", false}, {"0", "300", "1", "76", false}}, want: true},
		"an earlier start's":              {ends: []end{{"0", "100", "1", "76", false}}},
		"one before that":                 {ends: []end{{"0", "99", "1", "76", false}}},
		"no start with its status":        {ends: []end{{"0", "0", "1", "76", false}}},
		"an unreadable start":             {ends: []end{{"0", "soon", "1", "76", false}}, err: true},
		"another status":                  {ends: []end{{"0", "200", "1", "1", false}}},
		"killed by that number":           {ends: []end{{"0", "200", "2", "76", false}}},
		"never started":                   {ends: []end{{"0", "0", "0", "0", false}}},
		"still running":                   {ends: []end{{"9", "200", "0", "0", false}}},
		"systemd does not answer":         {ends: []end{{fails: true}}, err: true},
		"an answer without its status":    {ends: []end{{"0", "200", "1", "", false}}, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			c2, _ := newHost(t).converger(t, &answers{})

			asked := 0
			c2.inspector.run = func(context.Context, string, []string) ([]byte, error) {
				e := c.ends[min(asked, len(c.ends)-1)]
				asked++

				if e.fails {
					return nil, errors.New("no answer")
				}

				return fmt.Appendf(nil, "MainPID=%s\nExecMainStartTimestampMonotonic=%s\nExecMainCode=%s\nExecMainStatus=%s\n",
					e.pid, e.started, e.code, e.status), nil
			}

			got, err := c2.EndedWith(t.Context(), deploy.ServerUnitName, "100", refused)
			if got != c.want || (err != nil) != c.err {
				t.Errorf("it answered %v and %v, want %v and an error %v", got, err, c.want, c.err)
			}
		})
	}
}

// AND LASTSTART NAMES THE ONE BEFORE, in the same words.
func TestLastStartIsWhenTheMainProcessBegan(t *testing.T) {
	c, _ := newHost(t).converger(t, &answers{reply: map[string]string{deploy.ServerUnitName: "MainPID=0\n" +
		"ExecMainStartTimestampMonotonic=100\nExecMainCode=1\nExecMainStatus=76\n"}})

	if got, err := c.LastStart(t.Context(), deploy.ServerUnitName); err != nil || got != "100" {
		t.Errorf("it answered %q and %v, want 100", got, err)
	}
}

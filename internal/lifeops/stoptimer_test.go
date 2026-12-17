package lifeops

import (
	"errors"
	"strings"
	"testing"
)

// A TIMER IS STOPPED AND PROVED DISARMED (#2222): StopTimer stops it by name and asks systemd
// its ActiveState after, accepting inactive or failed (a failed timer schedules nothing), and
// refuses one still active, an empty answer, or a show that failed, saying what it saw.
func TestStopTimerProvesTheTimerDisarmed(t *testing.T) {
	t.Parallel()

	const timer = "billet-upgrade.timer"

	for _, c := range []struct {
		name  string
		state string
		fail  bool
		ok    bool
	}{
		{"inactive", "ActiveState=inactive\n", false, true},
		{"failed", "ActiveState=failed\n", false, true},
		{"still active", "ActiveState=active\n", false, false},
		{"empty", "ActiveState=\n", false, false},
		{"unreadable", "", true, false},
	} {
		h := newHost(t)
		a := &answers{reply: map[string]string{timer: c.state}}

		if c.fail {
			a.fail = errors.New("systemctl could not be run")
		}

		err := NewConverger(h.inspector(a)).StopTimer(t.Context(), timer)

		if (err == nil) != c.ok {
			t.Errorf("%s: StopTimer answered %v, want ok %t", c.name, err, c.ok)
		}

		if c.fail {
			continue
		}

		if len(a.calls) < 2 || strings.Join(a.calls[0], " ") != "stop -- "+timer ||
			strings.Join(a.calls[1], " ") != "show --property=ActiveState --value -- "+timer {
			t.Errorf("%s: StopTimer asked %v, want a stop of the timer by name and then its ActiveState", c.name,
				a.calls)
		}

		if !c.ok && err != nil && !strings.Contains(err.Error(), timer) {
			t.Errorf("%s: the refusal did not name the timer: %v", c.name, err)
		}
	}
}

package lifeops

import (
	"errors"
	"strings"
	"testing"
)

// A TIMER IS STOPPED AND PROVED DISARMED (#2222): StopTimer reads what its stop would carry to,
// stops it by name and asks systemd its ActiveState after, accepting inactive or failed (a failed
// timer schedules nothing), and refuses one still active, an empty answer, a show that failed, or
// a timer whose stop would carry to another unit, saying what it saw.
func TestStopTimerProvesTheTimerDisarmed(t *testing.T) {
	t.Parallel()

	const timer = "billet-upgrade.timer"

	quiet := "ConsistsOf=\nBoundBy=\nPropagatesStopTo=\n"

	for _, c := range []struct {
		name     string
		state    string
		fail     bool
		failShow bool
		stopped  bool
		ok       bool
		says     string
	}{
		{"inactive", quiet + "ActiveState=inactive\n", false, false, true, true, ""},
		{"failed", quiet + "ActiveState=failed\n", false, false, true, true, ""},
		{"still active", quiet + "ActiveState=active\n", false, false, true, false, "rather than inactive"},
		{"empty", quiet + "ActiveState=\n", false, false, true, false, "rather than inactive"},
		{"a service part of it", "ConsistsOf=billet-server.service\nBoundBy=\nPropagatesStopTo=\nActiveState=active\n",
			false, false, false, false, "would carry to billet-server.service"},
		{"a stop it propagates", "ConsistsOf=\nBoundBy=\nPropagatesStopTo=billet-node.service\nActiveState=active\n",
			false, false, false, false, "would carry to billet-node.service"},
		{"unreadable", "", true, false, false, false, ""},
		{"show fails", quiet, false, true, false, false, "read what stopping"},
	} {
		h := newHost(t)
		a := &answers{reply: map[string]string{timer: c.state}, failShow: c.failShow}

		if c.fail {
			a.fail = errors.New("systemctl could not be run")
		}

		err := NewConverger(h.inspector(a)).StopTimer(t.Context(), timer)

		if (err == nil) != c.ok {
			t.Errorf("%s: StopTimer answered %v, want ok %t", c.name, err, c.ok)
		}

		if c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: StopTimer answered %v, want it to say %q", c.name, err, c.says)
		}

		var stops int

		for _, call := range a.calls {
			if strings.Join(call, " ") == "stop -- "+timer {
				stops++
			}
		}

		if c.stopped != (stops == 1) {
			t.Errorf("%s: StopTimer stopped the timer %d times, want stopped %t (calls %v)", c.name, stops, c.stopped,
				a.calls)
		}
	}
}

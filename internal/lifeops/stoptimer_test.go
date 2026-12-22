package lifeops

import (
	"errors"
	"strings"
	"testing"
)

// A TIMER IS STOPPED AND PROVED DISARMED (#2222): StopTimer reads every way its stop could
// reach beyond it, stops it by name once and asks systemd its ActiveState after, accepting
// inactive or failed (a failed timer schedules nothing), and refuses one still active, an empty
// answer, a show that failed, a reply missing a property, or a timer whose stop would reach
// another unit or run an action, stopping nothing then and saying what it saw.
func TestStopTimerProvesTheTimerDisarmed(t *testing.T) {
	t.Parallel()

	const timer = "billet-upgrade.timer"

	quiet := func(over string) string {
		fields := map[string]string{
			"ConsistsOf": "", "BoundBy": "", "RequiredBy": "", "RequisiteOf": "", "PropagatesStopTo": "",
			"OnSuccess": "", "SuccessAction": "none", "Wants": "", "Requires": "sysinit.target", "BindsTo": "",
			"Requisite": "",
		}

		if k, v, ok := strings.Cut(over, "="); ok {
			if v == "REMOVE" {
				delete(fields, k)
			} else {
				fields[k] = v
			}
		}

		var b strings.Builder
		for _, k := range []string{
			"ConsistsOf", "BoundBy", "RequiredBy", "RequisiteOf", "PropagatesStopTo", "OnSuccess", "SuccessAction",
			"Wants", "Requires", "BindsTo", "Requisite",
		} {
			if v, ok := fields[k]; ok {
				b.WriteString(k + "=" + v + "\n")
			}
		}

		return b.String()
	}

	for _, c := range []struct {
		name     string
		state    string
		fail     bool
		failShow bool
		stopped  bool
		says     string
	}{
		{"inactive", quiet("") + "ActiveState=inactive\n", false, false, true, ""},
		{"failed", quiet("") + "ActiveState=failed\n", false, false, true, ""},
		{"still active", quiet("") + "ActiveState=active\n", false, false, true, "rather than inactive"},
		{"empty", quiet("") + "ActiveState=\n", false, false, true, "rather than inactive"},
		{"a service part of it", quiet("ConsistsOf=billet-server.service") + "ActiveState=active\n", false, false, false,
			"would reach billet-server.service"},
		{"a service requiring it", quiet("RequiredBy=billet-node.service") + "ActiveState=active\n", false, false, false,
			"would reach billet-node.service"},
		{"a stop it propagates", quiet("PropagatesStopTo=billet-node.service") + "ActiveState=active\n", false, false,
			false, "would reach billet-node.service"},
		{"a unit it starts on success", quiet("OnSuccess=reboot.target") + "ActiveState=active\n", false, false, false,
			"would reach reboot.target"},
		{"an action on success", quiet("SuccessAction=reboot") + "ActiveState=active\n", false, false, false,
			"SuccessAction=reboot"},
		{"a property unsaid", quiet("RequiredBy=REMOVE") + "ActiveState=active\n", false, false, false,
			"did not say its RequiredBy"},
		{"a requisite of another", quiet("RequisiteOf=billet-server.service") + "ActiveState=active\n", false, false,
			false, "would reach billet-server.service"},
		{"a helper stopped when unneeded", quiet("Wants=billet-helper.service") + "ActiveState=active\n", false, false,
			false, "billet-helper.service, which it pulls in (Wants), stops when unneeded"},
		{"a helper kept", quiet("Wants=billet-kept.service") + "ActiveState=inactive\n", false, false, true, ""},
		{"unreadable", "", true, false, false, ""},
		{"show fails", quiet(""), false, true, false, "read what stopping"},
	} {
		h := newHost(t)
		a := &answers{reply: map[string]string{
			timer:                   c.state,
			"sysinit.target":        "StopWhenUnneeded=no\n",
			"billet-helper.service": "StopWhenUnneeded=yes\n",
			"billet-kept.service":   "StopWhenUnneeded=no\n",
		}, failShow: c.failShow}

		if c.fail {
			a.fail = errors.New("systemctl could not be run")
		}

		err := NewConverger(h.inspector(a)).StopTimer(t.Context(), timer)

		ok := c.stopped && c.says == ""
		if (err == nil) != ok {
			t.Errorf("%s: StopTimer answered %v, want ok %t", c.name, err, ok)
		}

		if c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: StopTimer answered %v, want it to say %q", c.name, err, c.says)
		}

		var stops []int

		for i, call := range a.calls {
			if strings.Join(call, " ") == "stop -- "+timer {
				stops = append(stops, i)
			}
		}

		want := 0
		if c.stopped {
			want = 1
		}

		if len(stops) != want {
			t.Errorf("%s: StopTimer stopped the timer %d times, want %d (calls %v)", c.name, len(stops), want, a.calls)
		}

		// THE REACH IS READ BEFORE THE STOP, never after it.
		if c.stopped && (len(a.calls) == 0 || a.calls[0][0] != "show" || stops[0] == 0) {
			t.Errorf("%s: StopTimer did not read its reach before the stop (calls %v)", c.name, a.calls)
		}
	}
}

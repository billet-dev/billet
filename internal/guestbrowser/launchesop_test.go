package guestbrowser

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// AN ENGINE SAYS HOW IT ENDS ITS LAUNCHES (#2156): in leaves or by its sweep, as it decided when it
// began to serve; an engine older than the question refuses it, which is ErrEngineTooOld; and a
// mode outside the closed set, or a reply that carries anything else, is ErrUnknown, quoted
// nowhere.
func TestAnEngineSaysHowItEndsItsLaunches(t *testing.T) {
	t.Parallel()

	for _, mode := range []LaunchMode{LaunchesInLeaves, LaunchesSwept} {
		got, err := LaunchesOn(t.Context(), answering(t, &fakeBrowsers{mode: mode}))
		if err != nil || got != mode {
			t.Errorf("an engine of %s answered %q, %v", mode, got, err)
		}
	}

	// AN ENGINE WHOSE MODE IS NONE OF THE SET says it could not tell, never a mode.
	if _, err := LaunchesOn(t.Context(), answering(t, &fakeBrowsers{mode: "partly"})); !errors.Is(err, ErrInternal) {
		t.Errorf("an engine of no mode answered %v; want ErrInternal", err)
	}

	if _, err := LaunchesOn(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n")); !errors.Is(
		err, ErrEngineTooOld) {
		t.Errorf("an engine that cannot read the request answered %v; want ErrEngineTooOld", err)
	}

	for name, line := range map[string]string{
		"another mode":      `{"ok":true,"launches":"hello"}`,
		"no mode":           `{"ok":true}`,
		"a state besides":   `{"ok":true,"state":"idle","launches":"cgroup"}`,
		"a launch besides":  `{"ok":true,"launch":"` + testLaunch + `","launches":"cgroup"}`,
		"a mode not a word": `{"ok":true,"launches":1}`,
	} {
		_, err := LaunchesOn(t.Context(), replyFrom(t, line+"\n"))
		if !errors.Is(err, ErrUnknown) || strings.Contains(err.Error(), "hello") {
			t.Errorf("%s: answered %v; want ErrUnknown quoting nothing", name, err)
		}
	}
}

// THE QUESTION CARRIES NOTHING ELSE (#2156): a launches request naming a launch, an identity or a
// save is refused as a request the engine does not take.
func TestALaunchesRequestCarriesNothingElse(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]controlRequest{
		"a launch":    {Op: opLaunches, Launch: testLaunch},
		"a save":      {Op: opLaunches, Save: true},
		"an identity": {Op: opLaunches, Identity: json.RawMessage(`{}`)},
		"hosts":       {Op: opLaunches, Hosts: []string{"a.example.com"}},
	} {
		if reply := answerLaunches(req, &fakeBrowsers{mode: LaunchesInLeaves}); reply.OK || reply.Error != CodeRequestInvalid {
			t.Errorf("%s: answered %+v; want request_invalid", name, reply)
		}
	}

	if reply := answerLaunches(controlRequest{Op: opLaunches}, &fakeBrowsers{mode: LaunchesInLeaves}); !reply.OK ||
		reply.Launches != LaunchesInLeaves {
		t.Errorf("the request alone answered %+v; want the leaves' mode", reply)
	}
}

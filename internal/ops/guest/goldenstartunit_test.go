package guest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/guestgolden"
)

// A WORKSPACE'S START.ARGV RUNS AS A UNIT OF ITS OWN, KEPT ONCE IT ENDS WHERE ITS START WATCHES IT
// (#518): a watched unit is not let go by systemd, so its result can be read, and is stopped with
// every process of it; an unwatched one (a stackless start, a setup's) is let go as it ends. The
// program's words are never expanded.
func TestAStartArgvRunsAsAUnitOfItsOwn(t *testing.T) {
	t.Parallel()

	for _, watch := range []bool{true, false} {
		var calls [][]string

		run := func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))

			return nil, nil
		}

		unit, err := startArgv(t.Context(), run, []string{"./scripts/stack", "up"}, "/work/acme/web", "dev", watch)
		if err != nil || unit == nil {
			t.Fatalf("watch %t: startArgv = %v, %v", watch, unit, err)
		}

		if len(calls) != 1 || calls[0][0] != "/usr/bin/systemd-run" {
			t.Fatalf("watch %t: the start ran %q, want systemd-run alone", watch, calls)
		}

		args := calls[0]
		tail := args[slices.Index(args, "--"):]

		if !slices.Equal(tail, []string{"--", "/usr/bin/env", "--", "./scripts/stack", "up"}) ||
			!slices.Contains(args, "--expand-environment=no") || !slices.Contains(args, "--uid=dev") {
			t.Errorf("watch %t: the start ran %q", watch, args)
		}

		if collected := slices.Contains(args, "--collect"); collected == watch {
			t.Errorf("watch %t: the unit is let go as it ends: %t", watch, collected)
		}

		if watch && (!slices.Contains(args, "--property=KillMode=control-group") ||
			!slices.Contains(args, "--property=TimeoutStopSec=10s")) {
			t.Errorf("a watched start's stop does not end every process of it within its bound: %q", args)
		}

		// THE UNIT ANSWERED IS THE ONE STARTED.
		su, ok := unit.(*startUnit)
		if !ok || !slices.Contains(args, "--unit="+su.name) || !strings.HasPrefix(su.name, "billet-golden-start-") {
			t.Errorf("watch %t: the start answered unit %+v, not the one it ran in %q", watch, unit, args)
		}
	}

	// A RUN THAT FAILED LETS GO OF A WATCHED UNIT IT MAY HAVE MADE.
	var failed [][]string

	refusing := func(_ context.Context, name string, args ...string) ([]byte, error) {
		failed = append(failed, append([]string{name}, args...))

		if name == "/usr/bin/systemd-run" {
			return nil, errors.New("exit status 1")
		}

		return nil, nil
	}

	if unit, err := startArgv(t.Context(), refusing, []string{"./scripts/stack", "up"}, "/work/acme/web", "dev", true); err == nil ||
		unit != nil {
		t.Errorf("a failed run answered %v, %v", unit, err)
	}

	if len(failed) != 2 || !slices.Equal(failed[1][:2], []string{"/usr/bin/systemctl", "reset-failed"}) ||
		!slices.Contains(failed[0], "--unit="+failed[1][2]) {
		t.Errorf("a failed run asked %q, want its own unit let go", failed)
	}

	if _, err := startArgv(t.Context(), nil, []string{"-x"}, "/work/acme/web", "runner", true); err == nil {
		t.Error("an option was started as a program")
	}
}

// A START'S UNIT IS SAID ENDED AS SYSTEMD SAYS IT, AND NEVER WHERE IT CANNOT TELL (#518): inactive
// or failed with its result and how its main process ended, or let go; running otherwise; and a
// read that fails, or says nothing, is never an end.
func TestAStartsUnitIsSaidEndedAsSystemdSaysIt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		show  string
		err   error
		ended bool
		end   guestgolden.UnitEnd
		fails bool
	}{
		"failed": {show: "LoadState=loaded\nActiveState=failed\nResult=exit-code\nExecMainCode=1\nExecMainStatus=1\n",
			ended: true, end: guestgolden.UnitEnd{Result: "exit-code", Exit: "status 1"}},
		"killed": {show: "LoadState=loaded\nActiveState=failed\nResult=signal\nExecMainCode=2\nExecMainStatus=9\n",
			ended: true, end: guestgolden.UnitEnd{Result: "signal", Exit: "signal 9"}},
		"exited": {show: "LoadState=loaded\nActiveState=inactive\nResult=success\nExecMainCode=1\nExecMainStatus=0\n",
			ended: true, end: guestgolden.UnitEnd{Result: "success", Exit: "status 0"}},
		"let go":   {show: "LoadState=not-found\nActiveState=inactive\nResult=success\n", ended: true},
		"running":  {show: "LoadState=loaded\nActiveState=active\nResult=success\nExecMainCode=0\n"},
		"stopping": {show: "LoadState=loaded\nActiveState=deactivating\nResult=success\n"},
		"unread":   {err: errors.New("systemctl"), fails: true},
		"silent":   {show: "", fails: true},
	} {
		run := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "/usr/bin/systemctl" || args[0] != "show" || args[len(args)-1] != "billet-golden-start-x.service" {
				t.Errorf("%s: asked %s %q", name, name, args)
			}

			return []byte(c.show), c.err
		}

		u := &startUnit{run: run, name: "billet-golden-start-x.service"}

		end, ended, err := u.Ended(t.Context())
		if (err != nil) != c.fails || ended != c.ended || end != c.end {
			t.Errorf("%s: Ended = %+v, %t, %v; want %+v, %t, an error %t", name, end, ended, err, c.end, c.ended,
				c.fails)
		}
	}
}

// A START'S UNIT IS STOPPED ONLY ON PROOF, ITS OUTPUT READ FROM ITS JOURNAL, AND RELEASED (#518).
func TestAStartsUnitIsStoppedReadAndReleased(t *testing.T) {
	t.Parallel()

	var calls [][]string

	state := "LoadState=loaded\nActiveState=active\n"

	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))

		switch {
		case name == "/usr/bin/journalctl":
			return []byte("stack: starting\nstack: ERROR: no api/.env\n"), nil
		case args[0] == "show":
			return []byte(state), nil
		}

		return nil, nil
	}

	u := &startUnit{run: run, name: "billet-golden-start-x.service"}

	if _, err := u.Stop(t.Context()); err == nil {
		t.Error("a unit still active after its stop was said stopped")
	}

	state = "LoadState=loaded\nActiveState=failed\nResult=signal\nExecMainCode=2\nExecMainStatus=15\n"

	if end, err := u.Stop(t.Context()); err != nil || end != (guestgolden.UnitEnd{Result: "signal", Exit: "signal 15"}) {
		t.Errorf("a unit failed after its stop answered %+v, %v", end, err)
	}

	if got := u.Output(t.Context()); !slices.Equal(got, []string{"stack: starting", "stack: ERROR: no api/.env"}) {
		t.Errorf("the unit's output read as %q", got)
	}

	u.Release(t.Context())

	var asked []string
	for _, c := range calls {
		asked = append(asked, strings.Join(c[:2], " "))
	}

	if !slices.Contains(asked, "/usr/bin/systemctl stop") || !slices.Contains(asked, "/usr/bin/systemctl reset-failed") {
		t.Errorf("the unit was asked %q", asked)
	}

	for _, c := range calls {
		if c[0] != "/usr/bin/journalctl" {
			continue
		}

		// THE UNIT'S OWN PROCESSES' LINES, never systemd's about it, which --unit would add.
		if !slices.Contains(c, "_SYSTEMD_UNIT=billet-golden-start-x.service") ||
			slices.ContainsFunc(c, func(a string) bool { return strings.HasPrefix(a, "--unit") }) {
			t.Errorf("the journal was read as %q, want the unit's own processes' lines", c)
		}
	}

	// A JOURNAL THAT HOLDS NOTHING OF IT IS NO OUTPUT, never one empty line.
	quiet := &startUnit{name: "billet-golden-start-x.service", run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("\n"), nil
	}}

	if got := quiet.Output(t.Context()); got != nil {
		t.Errorf("an empty journal read as %q, want nothing", got)
	}
}

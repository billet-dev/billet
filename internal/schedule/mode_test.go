package schedule

import "testing"

// A SCHEDULE IS SAVED IN AUTO, acceptEdits OR bypassPermissions, NEVER THE DEFAULT AGAIN, AND A RUN
// OF ONE SAVED IN THE DEFAULT BEFORE STARTS IN AUTO (#1321): every run's agent is told a mode,
// and none waits for an approval nobody gives.
func TestAScheduleIsSavedInAModeThatAsksNobodyAndItsRunsAreToldIt(t *testing.T) {
	t.Parallel()

	for mode, want := range map[PermissionMode]struct {
		settable bool
		runs     PermissionMode
	}{
		PermissionAuto:        {true, PermissionAuto},
		PermissionAcceptEdits: {true, PermissionAcceptEdits},
		PermissionBypass:      {true, PermissionBypass},
		PermissionDefault:     {false, PermissionAuto},
		"plan":                {false, "plan"},
	} {
		if got := mode.Settable(); got != want.settable {
			t.Errorf("%q is settable: %t, want %t", mode, got, want.settable)
		}

		if got := mode.Runs(); got != want.runs {
			t.Errorf("a run of a schedule saved in %q starts in %q, want %q", mode, got, want.runs)
		}
	}

	// THE DEFAULT IS STILL ONE THE LEDGER HOLDS, for a schedule saved in it before.
	if !PermissionDefault.Known() {
		t.Error("a schedule saved in the default before is no longer one the ledger holds")
	}
}

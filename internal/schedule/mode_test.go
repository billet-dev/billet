package schedule

import "testing"

// A SCHEDULE IS SAVED IN AUTO, acceptEdits OR bypassPermissions, NEVER THE DEFAULT AGAIN (#1321):
// a schedule saved in the default before is still one the ledger holds, and its runs are refused
// until its owner saves it in another, never run in a mode they did not choose.
func TestAScheduleIsSavedInAModeItsOwnerChose(t *testing.T) {
	t.Parallel()

	for mode, settable := range map[PermissionMode]bool{
		PermissionAuto: true, PermissionAcceptEdits: true, PermissionBypass: true, PermissionDefault: false,
		"plan": false, "": false,
	} {
		if got := mode.Settable(); got != settable {
			t.Errorf("%q is settable: %t, want %t", mode, got, settable)
		}
	}

	// THE DEFAULT IS STILL ONE THE LEDGER HOLDS, for a schedule saved in it before.
	if !PermissionDefault.Known() {
		t.Error("a schedule saved in the default before is no longer one the ledger holds")
	}
}

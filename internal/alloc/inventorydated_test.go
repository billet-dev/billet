package alloc

import (
	"testing"
	"time"
)

// AN ABSENCE IS JUDGED FROM WHEN ITS LIST WAS TAKEN, NEVER WHEN IT ARRIVED (#1163).
//
// A lease quarantines; its node's list is begun just after, while the instance a lost launch
// left may still be appearing, and arrives two graces later, as a node that paused between its
// List and its report would send it. Dated by its arrival, the list would free the lease; dated
// by its marker, the moment the list was begun after, it frees nothing, since the lease had
// expired only moments before then. A list nothing dates frees nothing, nor one dated later than
// the plane's own clock, which no marker this plane gave can be. A list begun a grace after the
// expiry frees it.
func TestAnAbsenceIsJudgedFromWhenItsListWasTaken(t *testing.T) {
	now := time.Now().UTC()
	a := quarantineFleet(t, &now)

	busyLease(t, a)

	now = now.Add(31 * time.Second)

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	begun := a.InventoryMark()

	// THE LIST ARRIVES TWO GRACES AFTER IT WAS BEGUN.
	now = now.Add(2 * quarantineGrace)

	for _, tc := range []struct {
		name   string
		listed time.Time
	}{
		{"a list begun just after the lease expired", begun},
		{"a list nothing dates", time.Time{}},
		{"a list dated later than the plane's clock", now.Add(time.Second)},
	} {
		resolved, err := a.ResolveQuarantineFor(t.Context(), "epyc-1", nil, nodeEpoch(t, a), tc.listed)
		if err != nil {
			t.Fatalf("%s: ResolveQuarantineFor: %v", tc.name, err)
		}

		if resolved != 0 {
			t.Errorf("%s freed %d lease(s) arriving two graces later; its absence is not proof", tc.name, resolved)
		}
	}

	if got := headroom(t, a, "small"); got != 0 {
		t.Fatalf("the machine offered %d slots on lists that prove nothing", got)
	}

	resolved, err := a.ResolveQuarantineFor(t.Context(), "epyc-1", nil, nodeEpoch(t, a), a.InventoryMark())
	if err != nil {
		t.Fatalf("ResolveQuarantineFor: %v", err)
	}

	if resolved != 1 {
		t.Errorf("a list begun two graces after the lease expired freed %d leases, want 1", resolved)
	}
}

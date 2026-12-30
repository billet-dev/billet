package hostupgrade

import (
	"errors"
	"slices"
	"testing"
)

// A ROLLBACK WHOSE CONTROL PLANE THE LEDGER REFUSES IS FINISHED, where other control planes
// share the ledger, and says so beside what failed the upgrade (#2621).
func TestARollbackPassesOverAServerItsSharedLedgerRefuses(t *testing.T) {
	h := &fakeHost{failAt: "probe", refused: true}

	err := runUnwinding(t, externalJournal(t), h)
	if !errors.Is(err, ErrRolledBack) || !errors.Is(err, ErrServerRefused) || errors.Is(err, ErrCordoned) {
		t.Fatalf("the rollback answered %v, want a finished one that names the refusal", err)
	}

	// A RUN THAT FINDS THE ROLLBACK RECORDED asks and answers the same.
	j := externalJournal(t)
	j.Failure = "the candidate never became ready"

	if err := j.Advance(StepRolledBack); err != nil {
		t.Fatal(err)
	}

	err = run(t, j, &fakeHost{rollingBack: true, refused: true})
	if !errors.Is(err, ErrRolledBack) || !errors.Is(err, ErrServerRefused) || errors.Is(err, ErrCordoned) {
		t.Fatalf("the resumed rollback answered %v, want a finished one that names the refusal", err)
	}
}

// NOTHING ELSE MAY PASS OVER ONE: not a ledger this host holds, which was put back with the
// binary, not a start of the new release, and not a host that still reports a failure.
func TestARefusedServerIsExcusedOnlyInASharedLedgersRollback(t *testing.T) {
	own := &fakeHost{failAt: "probe", refused: true}
	if err := runUnwinding(t, newJournal(t), own); own.excused || !errors.Is(err, ErrRolledBack) {
		t.Errorf("a ledger this host holds: excused %v, answered %v", own.excused, err)
	}

	good := &fakeHost{refused: true}
	if err := run(t, externalJournal(t), good); err != nil || good.excused {
		t.Errorf("an upgrade that worked: excused %v, answered %v", good.excused, err)
	}

	for _, step := range []string{"start-services-rollback", "prove-stable"} {
		h := &fakeHost{failAt: "probe", failRollbackAt: step, refused: true}
		if err := runUnwinding(t, externalJournal(t), h); !errors.Is(err, ErrCordoned) || !slices.Contains(h.did, step) {
			t.Errorf("%s failed and the rollback answered %v, want a cordon", step, err)
		}
	}
}

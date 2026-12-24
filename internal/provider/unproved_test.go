package provider

import (
	"errors"
	"testing"
)

// ONLY A LIST'S OWN ANSWER IS TAKEN APART: one joined to a failure is a failure, under which the List said
// nothing, and a caller that does not ask reads an error.
func TestSplitUnprovedTakesOnlyAListsOwnAnswerApart(t *testing.T) {
	t.Parallel()

	why := errors.New("its cgroup still holds a process")
	answer := &UnprovedError{Why: map[string]error{"billet-a": why}}

	if unproved, err := SplitUnproved(answer); err != nil || len(unproved) != 1 || !errors.Is(answer, why) {
		t.Errorf("SplitUnproved = %v, %v, want its one name", unproved, err)
	}

	failed := errors.New("the backend could not be read")
	if unproved, err := SplitUnproved(errors.Join(answer, failed)); !errors.Is(err, failed) || unproved != nil {
		t.Errorf("SplitUnproved of a failure = %v, %v, want the failure alone", unproved, err)
	}

	if unproved, err := SplitUnproved(nil); err != nil || unproved != nil {
		t.Errorf("SplitUnproved(nil) = %v, %v", unproved, err)
	}
}

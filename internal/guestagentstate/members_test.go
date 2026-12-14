package guestagentstate

import (
	"slices"
	"testing"
)

// THE MEMBERS ARE THE VALUES AN ANSWER IS READ WITH (#1328): each set as the reader admits it, sorted, and an
// entry a set holds false admits nothing, so it is no member either.
func TestMembersAreTheValuesAnAnswerIsReadWith(t *testing.T) {
	t.Parallel()

	m := Members()
	if got := m["state"]; !slices.Equal(got, []string{"finished", "none", "unknown", "waiting", "working"}) {
		t.Errorf("the states are %v", got)
	}
	if got := accepted(map[string]bool{"b": true, "a": true, "gone": false}); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("a set with an entry held false admits %v", got)
	}
}

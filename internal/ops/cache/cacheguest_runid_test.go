package cache

import "testing"

// THE GO HELPER'S RUN IS GITHUB_RUN_ID AS THE NODE READS ITS HEADER (#1720): a positive
// decimal of at most 16 digits, or none.
func TestTheGoHelpersRunIsAPositiveDecimalOrNone(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]int64{
		"31": 31, "9007199254740991": 9007199254740991, "": 0, "0": 0, "031": 0, "-1": 0, "+1": 0,
		"3 1": 0, "abc": 0, "12345678901234567": 0,
	} {
		if got := runID(value); got != want {
			t.Errorf("runID(%q) = %d; want %d", value, got, want)
		}
	}
}

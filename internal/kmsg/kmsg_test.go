package kmsg

import (
	"testing"
)

const reseedMessage = ForkReseed

// A RECORD OF THE KERNEL'S LOG is its sequence, its time and its message alone: not its
// dictionary, and a ';' in the message is the message's.
func TestARecordOfTheKernelsLogIsItsSequenceAndMessage(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]Record{
		"6,374,12345678,-;" + reseedMessage + "\n":                       {Seq: 374, Micros: 12345678, Message: reseedMessage},
		"6,375,12345679,-;a; b\n SUBSYSTEM=virtio\n DEVICE=+virtio:v0\n": {Seq: 375, Micros: 12345679, Message: "a; b"},
		"6,376,1,c,more;x\n": {Seq: 376, Micros: 1, Message: "x"},
		"0,377,1,-;y\n":      {Seq: 377, Micros: 1, Message: "y"},
	} {
		if got, ok := Parse([]byte(raw)); !ok || got != want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", raw, got, ok, want)
		}
	}

	// A RECORD OF ANOTHER FACILITY'S, whatever it says, is not the kernel's: 14 is a
	// user process's (facility 1, level 6).
	for _, raw := range []string{"no header\n", "6,x,1,-;m\n", "6,1;m\n", "14,378,1,-;" + reseedMessage + "\n",
		"x,379,1,-;m\n", "6,380,t,-;m\n"} {
		if got, ok := Parse([]byte(raw)); ok {
			t.Errorf("Parse(%q) = %+v, want no record", raw, got)
		}
	}

	// ANOTHER FACILITY'S RECORD STILL HAS ITS PLACE in the log, which a reader counts.
	if r, kernel, ok := parse([]byte("14,378,1,-;m\n")); !ok || kernel || r.Seq != 378 {
		t.Errorf("parse of a user's record = %+v, kernel %v, ok %v; want seq 378, not the kernel's", r, kernel, ok)
	}
}

// A READ HOLDS EVERYTHING AFTER A SEQUENCE NUMBER only when it reached the record right
// after it and lost none past its first: never an empty read, never one that began
// later, never one a record was overwritten in.
func TestAReadHoldsWhatComesAfterOnlyWhenNothingWasMissed(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name string
		log  Log
		seq  uint64
		want bool
	}{
		{"began right after", Log{Read: true, First: 11, Last: 20}, 10, true},
		{"began before", Log{Read: true, First: 3, Last: 20}, 10, true},
		{"began at it", Log{Read: true, First: 10, Last: 20}, 10, true},
		{"began past the next", Log{Read: true, First: 12, Last: 20}, 10, false},
		{"lost a record", Log{Read: true, First: 3, Last: 20, Lost: true}, 10, false},
		{"read nothing", Log{}, 10, false},
	} {
		if got := c.log.Holds(c.seq); got != c.want {
			t.Errorf("%s: Holds(%d) = %v, want %v", c.name, c.seq, got, c.want)
		}
	}
}

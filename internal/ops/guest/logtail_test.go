package guest

import (
	"bytes"
	"testing"
)

// A LOG'S TAIL KEEPS ITS LAST BYTES, the oldest dropped past its bound, and a snapshot is a copy.
func TestALogsTailKeepsItsLastBytes(t *testing.T) {
	t.Parallel()

	l := newLogTail(8)

	for _, p := range []string{"abc", "defgh", "ijk"} {
		if n, err := l.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", p, n, err)
		}
	}

	snap := l.Snapshot()
	if !bytes.Equal(snap, []byte("defghijk")) {
		t.Errorf("the tail is %q, want its last eight bytes", snap)
	}

	snap[0] = 'X'
	if got := l.Snapshot(); got[0] != 'd' {
		t.Errorf("a snapshot shares the tail's bytes: %q", got)
	}

	if _, err := l.Write(bytes.Repeat([]byte("z"), 20)); err != nil {
		t.Fatal(err)
	}

	if got := l.Snapshot(); !bytes.Equal(got, bytes.Repeat([]byte("z"), 8)) {
		t.Errorf("a write past the bound kept %q, want its last eight bytes", got)
	}
}

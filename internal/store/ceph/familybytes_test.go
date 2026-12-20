package ceph

import (
	"encoding/json"
	"testing"
)

// A GOLDEN FAMILY'S SIZE IS ITS LARGEST GENERATION'S, OR NONE WHERE THAT IS PAST WHAT A DISK CAN BE (#516
// stage 4), in either order: an impossible generation never leaves a smaller one standing for the family.
func TestAGoldenFamilysSizeIsItsLargestGenerationsOrNone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		sizes []uint64
		want  int64
	}{
		{"none", nil, 0},
		{"one", []uint64{8 << 30}, 8 << 30},
		{"the largest of several", []uint64{1, 8 << 30, 4 << 30}, 8 << 30},
		{"an impossible one after a believable one", []uint64{8 << 30, 1 << 63}, 0},
		{"an impossible one before a believable one", []uint64{1 << 63, 8 << 30}, 0},
		{"the largest a disk can be", []uint64{1 << 62}, 1 << 62},
		{"an unread one after a believable one", []uint64{8 << 30, 0}, 0},
		{"an unread one before a believable one", []uint64{0, 8 << 30}, 0},
	} {
		snaps := make([]snapshot, 0, len(tc.sizes))
		for _, size := range tc.sizes {
			snaps = append(snaps, snapshot{Name: "g", Size: size})
		}

		if got := familyBytes(snaps); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A GENERATION RBD ANSWERED WITH NO SIZE IS ONE WHOSE SIZE IS UNREAD (#516 stage 4), as its listing decodes it.
func TestAGenerationRbdSaysNoSizeOfIsUnread(t *testing.T) {
	t.Parallel()

	var snaps []snapshot
	if err := json.Unmarshal([]byte(`[{"id":4,"name":"g1","size":8589934592},{"id":5,"name":"g2"}]`), &snaps); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if got := familyBytes(snaps); got != 0 {
		t.Errorf("a family with a generation of no size is %d, want unread", got)
	}
}

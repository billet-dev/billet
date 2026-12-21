package config

import (
	"math"
	"testing"
)

// A ROOT'S CAPACITY IS READ AS A STORE PROVISIONS IT, ROUNDED UP TO A WHOLE MiB (#516 stage 4c), so a golden
// build's reservation is never less than the clone its store makes; none is none, and a size whose rounding would
// not fit is the largest.
func TestARootsCapacityIsReadInWholeMiB(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		in   ByteSize
		want int64
	}{
		{0, 0}, {-1, 0}, {1, int64(MiB)}, {MiB, int64(MiB)}, {8*GiB + 512, int64(8*GiB + MiB)},
		{ByteSize(math.MaxInt64), math.MaxInt64},
	} {
		if got := c.in.WholeMiB(); got != c.want {
			t.Errorf("%d.WholeMiB() = %d, want %d", c.in, got, c.want)
		}
	}
}

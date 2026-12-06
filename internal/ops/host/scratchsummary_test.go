package host

import (
	"errors"
	"strings"
	"testing"
)

// BILLET CHECK SAYS WHETHER A SUSPENDED WORKSPACE'S SCRATCH CAN BE MADE HERE, AND WHAT IS MISSING
// WHEN IT CANNOT, without the provider's prefix (#514).
func TestBilletCheckSaysWhatAScratchLacks(t *testing.T) {
	t.Parallel()

	missing := scratchSummary(errors.New("firecracker: this host cannot make a suspension's encrypted scratch " +
		"without dmsetup"))
	if !strings.Contains(missing, "none here") || !strings.Contains(missing, "without dmsetup") ||
		strings.Contains(missing, "firecracker:") {
		t.Errorf("a host without dmsetup = %q", missing)
	}

	if ready := scratchSummary(nil); !strings.Contains(ready, "can be made here") {
		t.Errorf("a ready host = %q", ready)
	}
}

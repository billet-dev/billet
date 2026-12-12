package guestmicrovm

import "testing"

// /RUN'S BOUND COUNTS THE PROOF'S LAST READ OF THE KERNEL'S LOG: the proof reads it once more after its
// wait, within logBound, which RunWithin counts as proofLastRead.
func TestRunsBoundCountsTheProofsLastRead(t *testing.T) {
	t.Parallel()

	if proofLastRead < logBound {
		t.Errorf("RunWithin counts %s for the proof's last read, which may take %s", proofLastRead, logBound)
	}
}

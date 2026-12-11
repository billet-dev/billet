package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// A BUILD WHOSE RULES WERE REMOVED AND NOT PUT BACK IS NEVER CAPTURED (#1487): with egress's own
// record that its guest is owed its end, which a restarted node keeps, its capture is answered as
// one that can never be made, before its guest is paused, so its golden fails; with none, it is
// captured.
func TestABuildOwedItsEndIsNeverCaptured(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	h, _ := egressHarnessIn(t, &egressKernel{}, dir)
	_, vmm := h.launchGolden(t)

	mark := filepath.Join(dir, theInstance+".ending")
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); !errors.Is(err, provider.ErrCaptureUnwound) {
		t.Fatalf("a build owed its end was captured: %v, want it never made", err)
	}

	vmm.mu.Lock()
	state := vmm.state
	vmm.mu.Unlock()

	if state == "Paused" {
		t.Error("a build owed its end was paused")
	}

	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Errorf("a build owed nothing was not captured: %v", err)
	}
}

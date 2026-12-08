package firecracker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A RECOVERY'S DISCARD REMOVES EACH GENERATION NAMED AS A WORKSPACE'S DOES, AND KEEPS ITS CHECKOUT
// (#1688): its volume is neither let go of nor discarded, since its workspace starts again on it.
func TestARecoverysDiscardKeepsTheCheckout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	h.p.generationsDir = t.TempDir()

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, generationStateFile), []byte("sealed"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.p.DiscardGenerations(t.Context(), theWorkspaceID, theCheckout, []string{theSuspension}); err != nil {
		t.Fatalf("DiscardGenerations: %v", err)
	}

	if got := h.disk.calledSuspensions(); !strings.Contains(strings.Join(got, ","),
		"discard "+theSuspension+" "+h.p.owner+" "+theWorkspaceID+",unsnapshot-volume "+theCheckout+" "+
			h.p.owner+" "+theSuspension) {
		t.Errorf("the store was asked %q, want the generation's disk and its checkout snapshot removed", got)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the generation's files are still there: %v", err)
	}

	if got := h.disk.calledVolumes(); len(got) != 0 {
		t.Errorf("the checkout was touched: %q, want it kept", got)
	}

	// ANOTHER VOLUME, OR SOMETHING NOT A GENERATION, IS REFUSED BEFORE ANYTHING IS TOUCHED.
	if err := h.p.DiscardGenerations(t.Context(), theWorkspaceID, "workspace-other",
		[]string{theSuspension}); err == nil {
		t.Error("a discard naming another volume succeeded")
	}

	if err := h.p.DiscardGenerations(t.Context(), theWorkspaceID, theCheckout, []string{"../x"}); err == nil {
		t.Error("a discard naming something not a generation succeeded")
	}
}

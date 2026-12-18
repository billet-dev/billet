package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// AN OPERATOR IS SHOWN WHAT A WORKSPACE'S CHECKOUT IS CHARGED (#516): its size, or a size the
// ledger cannot tell, never none.
func TestShowSaysWhatAWorkspacesCheckoutIsCharged(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "w1", State: workspace.StateRunning, VolumeBytes: int64(32 * config.GiB)}

	var out bytes.Buffer

	printWorkspace(&out, ws, nil, nil)

	if !strings.Contains(out.String(), "charged:     32GiB for its checkout\n") {
		t.Errorf("a charged workspace is shown as %q", out.String())
	}

	ws.VolumeBytes = 0
	out.Reset()

	printWorkspace(&out, ws, nil, nil)

	if !strings.Contains(out.String(), "charged:     a size this ledger cannot tell") || strings.Contains(out.String(),
		"0B") {
		t.Errorf("a workspace charged a size the ledger cannot tell is shown as %q", out.String())
	}

	// A RESERVATION IS SHOWN AS ONE while nothing has read the checkout, and the read wins once it has.
	ws.ReservedVolumeBytes = int64(40 * config.GiB)
	out.Reset()

	printWorkspace(&out, ws, nil, nil)

	if !strings.Contains(out.String(), "charged:     40GiB reserved for its checkout") {
		t.Errorf("a workspace with a reservation alone is shown as %q", out.String())
	}

	ws.VolumeBytes = int64(32 * config.GiB)
	out.Reset()

	printWorkspace(&out, ws, nil, nil)

	if !strings.Contains(out.String(), "charged:     32GiB for its checkout\n") || strings.Contains(out.String(),
		"reserved") {
		t.Errorf("a workspace read and reserved is shown as %q", out.String())
	}

	if got := checkoutCharge(0); got != "unknown" {
		t.Errorf("a listing shows an unknown charge as %q, want unknown", got)
	}

	if got := checkoutCharge(int64(48 * config.GiB)); got != "48GiB" {
		t.Errorf("a listing shows a 48 GiB charge as %q", got)
	}
}

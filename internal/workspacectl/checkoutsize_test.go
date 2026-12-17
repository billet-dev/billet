package workspacectl

import (
	"log/slog"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A START ANSWERED OK WITH THE SIZE ITS CHECKOUT WAS READ AT RECORDS IT AS THE CHARGE (#516), in
// place of what placement read; an answer that read none, or the size already recorded, leaves
// the charge as it was.
func TestAStartRecordsTheSizeItsCheckoutWasReadAt(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{Allow: []string{}, PreviewPorts: []uint16{}})
	g := h.publish(t, nil)

	ws, err := h.create(t, "sized", g.ID, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if ws.VolumeBytes != 0 {
		t.Fatalf("a workspace placed on a node that said no size is charged %d", ws.VolumeBytes)
	}

	c := &Controller{Requests: h.req, log: slog.New(slog.DiscardHandler)}

	charged := func() int64 {
		t.Helper()

		got, err := h.a.Workspace(t.Context(), ws.ID)
		if err != nil {
			t.Fatalf("Workspace: %v", err)
		}

		return got.VolumeBytes
	}

	c.startedWithCheckout(t.Context(), ws, &nodeapi.WorkspaceResult{})
	c.startedWithCheckout(t.Context(), ws, nil)

	if got := charged(); got != 0 {
		t.Fatalf("an answer that read no size charged %d", got)
	}

	c.startedWithCheckout(t.Context(), ws, &nodeapi.WorkspaceResult{CheckoutBytes: 1 << 35})

	if got := charged(); got != 1<<35 {
		t.Fatalf("a start that read its checkout at %d charged %d", 1<<35, got)
	}

	// A LATER START READ AT ANOTHER SIZE IS WHAT THE CHECKOUT HAS: the device is the proof.
	ws.VolumeBytes = 1 << 35
	c.startedWithCheckout(t.Context(), ws, &nodeapi.WorkspaceResult{CheckoutBytes: 1 << 36})

	if got := charged(); got != 1<<36 {
		t.Fatalf("a start that read its checkout at %d charged %d", 1<<36, got)
	}
}

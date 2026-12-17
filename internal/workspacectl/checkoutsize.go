package workspacectl

import (
	"context"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// startedWithCheckout records the size a start answered OK with res read ws's checkout at
// (#516) as its charge, in place of what its placement read: the checkout is created by
// whichever VMM claims it first, at that node's size then, which a recovery placed elsewhere or a
// node registered again before its launch can make another size. RECORDED THOUGH THE PASS ENDS,
// as a start's other observations are: the start is proved. A record that could not be written
// is said, and leaves the charge placement read.
func (c *Controller) startedWithCheckout(ctx context.Context, ws workspace.Workspace, res *nodeapi.WorkspaceResult) {
	if res == nil || res.CheckoutBytes <= 0 || res.CheckoutBytes == ws.VolumeBytes {
		return
	}

	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
	defer cancel()

	if err := c.alloc.RecordCheckoutBytes(recordCtx, ws.ID, res.CheckoutBytes); err != nil {
		c.log.Warn("could not record the size a workspace's checkout was read at; it stays charged what its "+
			"placement read", "workspace", ws.ID, "bytes", res.CheckoutBytes, "error", err)
	}
}

package workspacectl

import (
	"context"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// provedCheckoutBytes is the size a start of kind answered OK with res read its workspace's
// checkout at (#516), which the ledger records as the workspace's charge, or 0 for none proved:
// only a launch or a fork attaches a checkout it may have created and reads its device, and only
// a process at the wire that says it (wire) is believed, since an older one never read it. A size
// no device has (not whole sectors, or past the largest checkout a node creates) is none.
func provedCheckoutBytes(kind nodeapi.CommandKind, wire int, res *nodeapi.WorkspaceResult) int64 {
	switch {
	case res == nil, wire < nodeapi.VersionWorkspaceVolumeBytes:
		return 0
	case kind != nodeapi.CommandWorkspaceLaunch && kind != nodeapi.CommandWorkspaceFork:
		return 0
	case !believableCheckoutBytes(res.CheckoutBytes):
		return 0
	default:
		return res.CheckoutBytes
	}
}

// foundCheckout records bytes, the size a find of cmp read its workspace's checkout at, as the
// workspace's charge (#516). Nothing for none read or a compute that is no workspace's VMM; a
// record that could not be written is said, and changes nothing of the finding.
func (c *Computes) foundCheckout(ctx context.Context, cmp workspace.Compute, bytes int64) {
	if bytes <= 0 || cmp.Kind != workspace.KindWorkspace || cmp.WorkspaceID == "" {
		return
	}

	if err := c.ledger.RecordCheckoutBytes(ctx, cmp.WorkspaceID, bytes); err != nil {
		c.log.Warn("could not record the size a find read a workspace's checkout at", "workspace", cmp.WorkspaceID,
			"compute", cmp.ID, "bytes", bytes, "error", err)
	}
}

// wireOf is the wire node's registered process negotiated, 0 where none is registered.
func (c *Computes) wireOf(node string) int {
	target, ok := c.wire.WorkspaceTargetOf(node)
	if !ok {
		return 0
	}

	return target.Wire
}

// foundCheckoutBytes is the size a find answered with res read the checkout of a workspace's
// running VMM at (#516), or 0 for none proved: only from a process at the wire that says it, of a
// VMM it found running, as a device can have it.
func foundCheckoutBytes(wire int, res *nodeapi.WorkspaceResult) int64 {
	if res == nil || wire < nodeapi.VersionWorkspaceVolumeBytes || !res.Found || !res.Running ||
		!believableCheckoutBytes(res.CheckoutBytes) {
		return 0
	}

	return res.CheckoutBytes
}

// believableCheckoutBytes says whether bytes is a size a checkout's device can have: positive, whole
// sectors, and no more than the largest checkout a node creates.
func believableCheckoutBytes(bytes int64) bool {
	return bytes > 0 && bytes%sectorBytes == 0 && bytes <= maxCheckoutBytes
}

// sectorBytes is the unit a block device's size is read in, and maxCheckoutBytes the largest
// checkout a node creates, node.firecracker.workspace_volume's own bound.
const (
	sectorBytes      = 512
	maxCheckoutBytes = int64(config.MaxWorkspaceVolume)
)

// foundRoot records bytes, the size a find of cmp read the root disk its VMM holds at, as cmp's
// golden's disk size (#516): a workspace's root and a golden build's are its golden's disk, which a
// restore never resizes, so it is every workspace of the golden's root charge. Nothing for none read or
// a compute of another kind; a record that could not be written is said, and changes nothing of the
// finding.
func (c *Computes) foundRoot(ctx context.Context, cmp workspace.Compute, bytes int64) {
	if bytes <= 0 || cmp.GoldenID == "" ||
		(cmp.Kind != workspace.KindWorkspace && cmp.Kind != workspace.KindGoldenBuild) {
		return
	}

	if err := c.ledger.RecordGoldenDiskBytes(ctx, cmp.GoldenID, bytes); err != nil {
		c.log.Warn("could not record the size a find read a golden's disk at", "golden", cmp.GoldenID,
			"compute", cmp.ID, "bytes", bytes, "error", err)
	}
}

// foundRootBytes is the size a find answered with res read a running VMM's root disk at (#516), or 0
// for none proved: only from a process at the wire that says it, of a VMM found running, as a device
// can have it.
func foundRootBytes(wire int, res *nodeapi.WorkspaceResult) int64 {
	if res == nil || wire < nodeapi.VersionRootBytes || !res.Found || !res.Running ||
		!believableCheckoutBytes(res.RootBytes) {
		return 0
	}

	return res.RootBytes
}

// capturedRootBytes is the size a capture answered with res read its builder's root at (#516), the
// golden's disk, or 0 for none proved: only from a process at the wire that says it, as a device can
// have it.
func capturedRootBytes(wire int, res *nodeapi.WorkspaceResult) int64 {
	if res == nil || wire < nodeapi.VersionRootBytes || !believableCheckoutBytes(res.RootBytes) {
		return 0
	}

	return res.RootBytes
}

// recordFound records what a find answered with res said cmp's running VMM holds (#516): its checkout's
// size, its root's (its golden's disk) and whether it still holds the suspension it resumed from, each
// by its own rule. A write that failed is said and changes nothing of the finding.
func (c *Computes) recordFound(ctx context.Context, cmp workspace.Compute, wire int, res *nodeapi.WorkspaceResult) {
	c.foundCheckout(ctx, cmp, foundCheckoutBytes(wire, res))
	c.foundRoot(ctx, cmp, foundRootBytes(wire, res))
	c.foundSuspensionHeld(ctx, cmp, wire, res)
}

// foundSuspensionHeld records whether a find answered with res said cmp, found running, still holds the
// snapshots of the suspension it resumed from (#516), only from a process at the wire that says it and
// of a workspace's VMM; a record that could not be written is said, and changes nothing of the finding.
func (c *Computes) foundSuspensionHeld(ctx context.Context, cmp workspace.Compute, wire int,
	res *nodeapi.WorkspaceResult,
) {
	held, said := foundHeld(cmp, wire, res)
	if !said {
		return
	}

	if err := c.ledger.RecordSuspensionHeld(ctx, cmp.WorkspaceID, cmp.ID, held); err != nil {
		c.log.Warn("could not record whether a workspace's VMM holds its suspension", "workspace",
			cmp.WorkspaceID, "compute", cmp.ID, "error", err)
	}
}

// foundHeld is whether a find answered with res said cmp still holds the suspension it resumed from,
// then whether it said anything of it (#516): only a process at the wire that says it, of a workspace's
// VMM it found running.
func foundHeld(cmp workspace.Compute, wire int, res *nodeapi.WorkspaceResult) (bool, bool) {
	if res == nil || wire < nodeapi.VersionRootBytes || !res.Found || !res.Running ||
		cmp.Kind != workspace.KindWorkspace || cmp.WorkspaceID == "" {
		return false, false
	}

	return res.SuspensionHeld, true
}

package workspacectl

import (
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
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
	case res.CheckoutBytes <= 0 || res.CheckoutBytes%sectorBytes != 0 || res.CheckoutBytes > maxCheckoutBytes:
		return 0
	default:
		return res.CheckoutBytes
	}
}

// sectorBytes is the unit a block device's size is read in, and maxCheckoutBytes the largest
// checkout a node creates, node.firecracker.workspace_volume's own bound.
const (
	sectorBytes      = 512
	maxCheckoutBytes = int64(config.MaxWorkspaceVolume)
)

package workspacectl

import (
	"github.com/billet-dev/billet/internal/nodeapi"
)

// provedCheckoutBytes is the size a start of kind answered OK with res read its workspace's
// checkout at (#516), which the ledger records as the workspace's charge, or 0 for none proved:
// only a launch or a fork attaches a checkout it may have created and reads its device, and only
// a process at the wire that says it (wire) is believed, since an older one never read it.
func provedCheckoutBytes(kind nodeapi.CommandKind, wire int, res *nodeapi.WorkspaceResult) int64 {
	switch {
	case res == nil, wire < nodeapi.VersionWorkspaceVolumeBytes:
		return 0
	case kind != nodeapi.CommandWorkspaceLaunch && kind != nodeapi.CommandWorkspaceFork:
		return 0
	default:
		return max(res.CheckoutBytes, 0)
	}
}

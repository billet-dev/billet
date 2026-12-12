package app

import (
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeclient"
)

// THE LEDGER A NODE IS GIVEN IS ONE ITS WORKSPACES' EGRESS IS REPORTED TO (#1484): the runner asks
// for the reporter by assertion, so a client that stopped being one would report nothing, silently.
var _ node.WorkspaceEgressReporter = (*nodeclient.Client)(nil)

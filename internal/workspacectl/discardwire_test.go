package workspacectl

import (
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// A DISCARD NAMING GENERATIONS GOES ONLY TO A NODE AT THE WIRE THAT REMOVES THEM (#514), and one
// naming none at the workspace store's wire, as before.
func TestADiscardOfGenerationsWaitsForTheWireThatRemovesThem(t *testing.T) {
	t.Parallel()

	if got := discardWire([]string{"0123456789abcdef0123456789abcdef"}); got < nodeapi.VersionSealedSuspends ||
		got < nodeapi.VersionWorkspaceStore {
		t.Errorf("a discard naming a generation is sent at wire %d, below %d", got, nodeapi.VersionSealedSuspends)
	}

	if got := discardWire(nil); got != nodeapi.VersionWorkspaceStore {
		t.Errorf("a discard naming none is sent at wire %d, want %d", got, nodeapi.VersionWorkspaceStore)
	}
}

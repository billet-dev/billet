package app

import (
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/webauth"
)

// A TOKEN'S CLIENT REACHES THE EDGE AS THE LEDGER HOLDS IT (#1623): the edge decides whether a
// token is its person's own hand from the client it names (webauth.Grant.OwnHand), so a read that
// dropped it would make billet's command line another client.
func TestATokensClientReachesTheEdge(t *testing.T) {
	t.Parallel()

	for _, client := range []string{webauth.CLIClientID, "billet-client.x"} {
		if got := tokenFrom(&alloc.EdgeToken{ID: "t", ClientID: client}); got.ClientID != client {
			t.Errorf("a token of %q reaches the edge naming %q", client, got.ClientID)
		}
	}
}

package webauth

import (
	"testing"
	"time"
)

// A GRANT IS ITS PERSON'S OWN HAND ONLY AS A BROWSER SESSION OR A TOKEN MINTED TO BILLET'S COMMAND
// LINE (#1623): a token minted to any other client, whatever resource it was approved for, an
// issuer's bearer token, an application's key and a zero principal are not.
func TestAGrantIsItsPersonsOwnHandOnlyBySessionOrBilletsCommandLine(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		p    Principal
		want bool
	}{
		"a session":                     {p: Principal{Kind: KindGitHub, SubjectID: "1", SessionID: "s1"}, want: true},
		"billet's command line's token": {p: Principal{Kind: KindGitHub, TokenID: "t1", TokenClient: CLIClientID}, want: true},
		"another client's token":        {p: Principal{Kind: KindGitHub, TokenID: "t2", TokenClient: "billet-client.x"}},
		"a token naming no client":      {p: Principal{Kind: KindGitHub, TokenID: "t3"}},
		"a token naming a session too": {p: Principal{Kind: KindGitHub, TokenID: "t4", TokenClient: "billet-client.x",
			SessionID: "s2"}},
		"an issuer's bearer token": {p: Principal{Kind: KindOIDC, Issuer: "https://idp", Subject: "u"}},
		"an application's key": {p: Principal{Kind: KindApplication, ApplicationID: "a1", KeyID: "k1",
			SessionID: "s3"}},
		"nobody": {},
	} {
		g := NewGrant(t.Context(), tc.p, Scope{}, time.Now().Add(time.Hour))
		if got := g.OwnHand(); got != tc.want {
			t.Errorf("%s: OwnHand %t, want %t", name, got, tc.want)
		}

		g.End()
	}
}

package webauth

import (
	"testing"
	"time"
)

// A GRANT NAMES THE CLIENT IT ACTS THROUGH, AS BILLET RECORDS WHO MADE OR CHANGED WHAT (#1656): a
// token's own client id, billet's command line's among them, a session, an issuer's bearer token and
// an application's key each by their word, a token naming a session too by its client, and never
// nothing.
func TestAGrantNamesTheClientItActsThrough(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		p    Principal
		want string
	}{
		"a session":                     {p: Principal{Kind: KindGitHub, SubjectID: "1", SessionID: "s1"}, want: ClientSession},
		"billet's command line's token": {p: Principal{Kind: KindGitHub, TokenID: "t1", TokenClient: CLIClientID}, want: CLIClientID},
		"another client's token": {p: Principal{Kind: KindGitHub, TokenID: "t2", TokenClient: "billet-client.x"},
			want: "billet-client.x"},
		"a token naming no client": {p: Principal{Kind: KindGitHub, TokenID: "t3"}, want: ClientToken},
		"a token naming a session too": {p: Principal{Kind: KindGitHub, TokenID: "t4", TokenClient: "billet-client.x",
			SessionID: "s2"}, want: "billet-client.x"},
		"an issuer's bearer token": {p: Principal{Kind: KindOIDC, Issuer: "https://idp", Subject: "u"}, want: ClientIssuer},
		"an application's key": {p: Principal{Kind: KindApplication, ApplicationID: "a1", KeyID: "k1",
			SessionID: "s3"}, want: ClientApplication},
	} {
		g := NewGrant(t.Context(), tc.p, Scope{}, time.Now().Add(time.Hour))
		if got := g.Client(); got != tc.want {
			t.Errorf("%s: Client %q, want %q", name, got, tc.want)
		}

		g.End()
	}
}

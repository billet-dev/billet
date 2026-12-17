package github

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeSecondBroker is a token broker as a second App's tokens come from it: a read token, and a
// repository's token naming whatever repository it is told to.
type fakeSecondBroker struct {
	read     string
	answers  string
	mu       sync.Mutex
	asked    []TokenPurpose
	repoIDs  []int64
	refusing error
	// readGrant, when set, is the grant the read token states instead of metadata: read.
	readGrant map[string]string
	// expiresIn, when set, is how long a repository token's answer says it lives, an hour otherwise.
	expiresIn time.Duration
}

func (b *fakeSecondBroker) Tokens(Target, int64, int64) TokenSource {
	grant := map[string]string{"metadata": "read"}
	if b.readGrant != nil {
		grant = b.readGrant
	}

	return staticTokens(NewToken(b.read, time.Now().Add(time.Hour), grant))
}

func (b *fakeSecondBroker) ReadToken(ctx context.Context, target Target, appID, installationID int64,
) (Token, string, error) {
	tok, err := b.Tokens(target, appID, installationID).InstallationToken(ctx)

	return tok, KindWorkspaces, err
}

func (b *fakeSecondBroker) RepositoryToken(_ context.Context, _ Target, _, _ int64, purpose TokenPurpose,
	repositoryID int64,
) (RepositoryToken, error) {
	b.mu.Lock()
	b.asked = append(b.asked, purpose)
	b.repoIDs = append(b.repoIDs, repositoryID)
	b.mu.Unlock()

	if b.refusing != nil {
		return RepositoryToken{}, b.refusing
	}

	perms, _ := purpose.Permissions()
	perms["metadata"] = "read"

	life := time.Hour
	if b.expiresIn != 0 {
		life = b.expiresIn
	}

	return NewPurposeToken(mintedTok+"_from_broker", time.Now().Add(life), perms, repositoryID, b.answers), nil
}

// staticTokens is a token source answering one token.
type staticTokens Token

func (s staticTokens) InstallationToken(context.Context) (Token, error) { return Token(s), nil }

// A WORKSPACES APP WHOSE KEY A BROKER HOLDS PROVES ITS OWNER THROUGH THE BROKER'S READ TOKEN AND TAKES
// ITS TOKEN FROM THE BROKER (ADR-025's amendment, #2149): GitHub is read with the broker's token, no
// JWT is signed and nothing is minted at GitHub, and the broker is asked the workspace's purpose for
// the proved repository by its id.
func TestAWorkspaceTokenFromABrokerIsProvedAndMintedThroughIt(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.issued = map[string]bool{"ghs_broker_read": true}
	srv := f.server(t)

	broker := &fakeSecondBroker{read: "ghs_broker_read", answers: "acme/widgets"}
	w := NewWorkspaceTokensFromBroker(srv.URL, OrganizationTarget("acme"), 7, 42, broker)

	tok, err := w.Mint(t.Context(), adaOnWidgets)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	if tok.Bearer() != mintedTok+"_from_broker" || tok.RepositoryID != fakeRepoID {
		t.Errorf("the token is %s for %d, want the broker's for the proved repository", tok.Repository,
			tok.RepositoryID)
	}

	if !slices.Equal(broker.asked, []TokenPurpose{PurposeWorkspace}) ||
		!slices.Equal(broker.repoIDs, []int64{fakeRepoID}) {
		t.Errorf("the broker was asked %v for %v, want a workspace's token for %d", broker.asked, broker.repoIDs,
			fakeRepoID)
	}

	f.mu.Lock()
	read := slices.Clone(f.readBearers)
	f.mu.Unlock()

	if len(read) == 0 || slices.ContainsFunc(read, func(b string) bool { return b != "ghs_broker_read" }) {
		t.Errorf("GitHub was read with %v, want the broker's read token alone", read)
	}

	if f.workspaceMints.Load() != 0 || f.proofMints.Load() != 0 || len(f.mintJWTs) != 0 || len(f.proofJWTs) != 0 {
		t.Errorf("GitHub was asked to mint (%d workspace, %d proof) with a JWT", f.workspaceMints.Load(),
			f.proofMints.Load())
	}
}

// A BROKER'S TOKEN FOR A REPOSITORY RENAMED SINCE THE PROOF IS REFUSED AND REVOKED, as a key's mint
// refuses one; and the broker's own refusal is its word, unchanged.
func TestABrokersTokenForARenamedRepositoryIsRefusedAndRevoked(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.issued = map[string]bool{"ghs_broker_read": true}
	srv := f.server(t)

	renamed := NewWorkspaceTokensFromBroker(srv.URL, OrganizationTarget("acme"), 7, 42,
		&fakeSecondBroker{read: "ghs_broker_read", answers: "acme/renamed"})

	if _, err := renamed.Mint(t.Context(), adaOnWidgets); err == nil || !Undecided(err) {
		t.Errorf("a token for a renamed repository answered %v, want could-not-tell", err)
	}

	if got := f.revocations.Load(); got != 1 {
		t.Errorf("the renamed repository's token was revoked %d times, want once", got)
	}

	// A REVOCATION GITHUB DID NOT CONFIRM is handed back, so its caller asks again until it expires.
	failing := newWorkspacesFake(t)
	failing.issued = map[string]bool{"ghs_broker_read": true}
	failing.revokeStatus = http.StatusBadGateway
	failingSrv := failing.server(t)

	before := time.Now()

	_, err := NewWorkspaceTokensFromBroker(failingSrv.URL, OrganizationTarget("acme"), 7, 42,
		&fakeSecondBroker{read: "ghs_broker_read", answers: "acme/renamed", expiresIn: 2 * time.Minute}).
		Mint(t.Context(), adaOnWidgets)

	after := time.Now()

	left, ok := errors.AsType[*UnrevokedTokens](err)
	if !ok || len(left.Tokens) != 1 || left.Tokens[0].Bearer() != mintedTok+"_from_broker" || !Undecided(err) {
		t.Fatalf("a renamed repository's token GitHub did not confirm revoked answered %v", err)
	}

	// ITS EXPIRY THE LATEST GITHUB COULD HAVE GIVEN IT, never the refused answer's two minutes.
	latest := repositoryTokenLife + repositoryTokenSkew
	if at := left.Tokens[0].ExpiresAt(); at.Before(before.Add(latest)) || at.After(after.Add(latest)) {
		t.Errorf("a renamed repository's token is asked again until %s, want %s from the refusal", at, latest)
	}

	refusing := NewWorkspaceTokensFromBroker(srv.URL, OrganizationTarget("acme"), 7, 42,
		&fakeSecondBroker{read: "ghs_broker_read", refusing: ErrNotCovered})

	if _, err := refusing.Mint(t.Context(), adaOnWidgets); !errors.Is(err, ErrNotCovered) {
		t.Errorf("the broker's refusal answered %v, want it unchanged", err)
	}
}

// A BROKER'S READ TOKEN HOLDING ANOTHER GRANT THAN metadata: read IS NO PROOF'S (ADR-025's amendment):
// a wider one, a write one or none at all is could-not-tell, and GitHub is never read with it.
func TestABrokersReadTokenWithAnotherGrantProvesNothing(t *testing.T) {
	t.Parallel()

	for name, grant := range map[string]map[string]string{
		"wider":   {"metadata": "read", "contents": "write"},
		"write":   {"metadata": "write"},
		"nothing": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			f.issued = map[string]bool{"ghs_broker_read": true}
			srv := f.server(t)

			w := NewWorkspaceTokensFromBroker(srv.URL, OrganizationTarget("acme"), 7, 42,
				&fakeSecondBroker{read: "ghs_broker_read", answers: "acme/widgets", readGrant: grant})

			if _, err := w.ProveWriteAccess(t.Context(), adaOnWidgets); !errors.Is(err, ErrTokenUnavailable) {
				t.Errorf("a read token holding %v proved %v", grant, err)
			}

			f.mu.Lock()
			read := len(f.readBearers)
			f.mu.Unlock()

			if read != 0 {
				t.Errorf("GitHub was read %d times with a read token holding %v", read, grant)
			}
		})
	}
}

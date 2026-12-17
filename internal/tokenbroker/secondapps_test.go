package tokenbroker

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// secondGitHub is what a second App's broker mints against: the installation lookup, holding a
// workspaces or comments App's permissions, repositories read by id, and mints that answer for the
// repository asked as GitHub does.
type secondGitHub struct {
	*httptest.Server

	kind  string
	repos map[int64]string
	// readFails answers every repository read with GitHub unable to answer, and mintRefuses every
	// repository mint with GitHub's 422.
	readFails   bool
	mintRefuses bool
	// revokeFails answers every revocation with GitHub unable to answer.
	revokeFails bool
	// reads counts repository reads, and revoked the tokens revoked.
	reads   atomic.Int32
	revoked atomic.Int32

	mu    sync.Mutex
	mints []mintAsked
}

// mintAsked is what a token was asked of the fake with.
type mintAsked struct {
	RepositoryIDs []int64           `json:"repository_ids"`
	Repositories  []string          `json:"repositories"`
	Permissions   map[string]string `json:"permissions"`
}

func newSecondGitHub(t *testing.T, kind string, repos map[int64]string) *secondGitHub {
	t.Helper()

	g := &secondGitHub{kind: kind, repos: repos}
	g.Server = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.Close)

	return g
}

func (g *secondGitHub) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/installation"):
		perms := github.WorkspacesPermissions()
		if g.kind == config.BrokerKindComments {
			perms = github.CommentsPermissions()
		}

		id := int64(22)
		if strings.Contains(r.URL.Path, "/repos/") {
			id = 33
		}

		answerJSON(w, map[string]any{"id": id, "account": map[string]string{"login": "acme", "type": "Organization"},
			"permissions": perms})
	// THE CONTROL PLANE'S PROOF READS: the owner by id, and their permission on the repository.
	case strings.HasPrefix(r.URL.Path, "/user/"):
		answerJSON(w, map[string]any{"id": 5, "login": "ada", "type": "User"})
	case strings.Contains(r.URL.Path, "/collaborators/") && strings.HasSuffix(r.URL.Path, "/permission"):
		answerJSON(w, map[string]any{"permission": "write", "user": map[string]any{"id": 5,
			"permissions": map[string]any{"push": true}}})
	case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
		g.revoked.Add(1)

		if g.revokeFails {
			w.WriteHeader(http.StatusBadGateway)

			return
		}

		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(r.URL.Path, "/repositories/"):
		g.reads.Add(1)

		if g.readFails {
			http.Error(w, "unavailable", http.StatusBadGateway)

			return
		}

		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/repositories/"), 10, 64)
		name, ok := g.repos[id]

		// GITHUB'S OWN 404, a document as it answers one.
		if err != nil || !ok {
			w.WriteHeader(http.StatusNotFound)
			answerJSON(w, map[string]string{"message": "Not Found"})

			return
		}

		answerJSON(w, map[string]any{"id": id, "full_name": name, "owner": map[string]any{"id": 7, "login": "acme"},
			"archived": false})
	case strings.HasSuffix(r.URL.Path, "/access_tokens"):
		var asked mintAsked
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		g.mu.Lock()
		g.mints = append(g.mints, asked)
		n := len(g.mints)
		g.mu.Unlock()

		if g.mintRefuses && len(asked.RepositoryIDs) > 0 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			answerJSON(w, map[string]string{"message": "There is at least one repository that does not exist"})

			return
		}

		answer := map[string]any{"token": "ghs_second" + strconv.Itoa(n),
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "permissions": withMetadata(asked.Permissions)}

		if len(asked.RepositoryIDs) == 1 {
			id := asked.RepositoryIDs[0]
			answer["repository_selection"] = "selected"
			answer["repositories"] = []map[string]any{{"id": id, "full_name": g.repos[id]}}
		}

		w.WriteHeader(http.StatusCreated)
		answerJSON(w, answer)
	default:
		http.NotFound(w, r)
	}
}

func (g *secondGitHub) minted() []mintAsked {
	g.mu.Lock()
	defer g.mu.Unlock()

	return append([]mintAsked(nil), g.mints...)
}

// secondBroker is a broker holding one second App, registered to deploymentA as installs says.
func secondBroker(t *testing.T, g *secondGitHub, installs ...config.BrokerInstallation) *Client {
	t.Helper()

	clients, _ := secondBrokerOf(t, g, map[string][]config.BrokerInstallation{deploymentA: installs})

	return clients[deploymentA]
}

// secondBrokerOf is a broker holding one second App, each deployment registered as its installs say,
// a client for each, and what it logged.
func secondBrokerOf(t *testing.T, g *secondGitHub, installs map[string][]config.BrokerInstallation,
) (map[string]*Client, *lockedBuffer) {
	t.Helper()

	keyPath, keyBody := testAppKey(t)
	logged := &lockedBuffer{}

	cfg := &config.BrokerConfig{Listen: "unused", CertFile: "unused", KeyFile: "unused",
		Apps: []config.BrokerApp{{AppID: appID, PrivateKeyPath: keyPath, APIURL: g.URL}}}
	certs := map[string]tls.Certificate{}

	for id, regs := range installs {
		cert, fingerprint := testClient(t)
		certs[id] = cert
		cfg.Deployments = append(cfg.Deployments, config.BrokerDeployment{ID: id, Clients: []string{fingerprint},
			Installations: regs})
	}

	server, err := NewServer(cfg, slog.New(slog.NewTextHandler(logged, nil)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv := httptest.NewUnstartedServer(server)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS13,
		VerifyConnection: server.VerifyConnection}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	b := &testBroker{Server: srv, server: server, logged: logged, key: keyBody}

	clients := map[string]*Client{}
	for id, cert := range certs {
		clients[id] = b.client(t, cert, nil)
	}

	return clients, logged
}

// workspacesOn is a workspaces App's registration on target, an organisation's installation 22 or a
// repository's 33, as the fake answers each.
func workspacesOn(target string, repos ...string) config.BrokerInstallation {
	return config.BrokerInstallation{AppID: appID, InstallationID: installationOf(target), Target: target,
		Kind: config.BrokerKindWorkspaces, Repositories: repos}
}

// installationOf is the installation the fake answers for target.
func installationOf(target string) int64 {
	if strings.Contains(target, "/") {
		return 33
	}

	return 22
}

// A BROKER MINTS A SECOND APP'S TOKEN FOR A REPOSITORY ITS REGISTRATION NAMES AND A PURPOSE ITS KIND
// MINTS (ADR-025's amendment, #2149): exactly that repository by its id and the purpose's
// permissions, asked of GitHub and answered to its caller.
func TestABrokerMintsASecondAppsTokenForItsRepositoryAndPurpose(t *testing.T) {
	t.Parallel()

	g := newSecondGitHub(t, config.BrokerKindWorkspaces, map[int64]string{101: "acme/app", 102: "acme/other"})
	client := secondBroker(t, g, workspacesOn("acme", "acme/app"))

	tok, err := client.RepositoryToken(t.Context(), github.OrganizationTarget("acme"), appID, 22,
		github.PurposeWorkspace, 101)
	if err != nil {
		t.Fatalf("RepositoryToken: %v", err)
	}

	want, _ := github.PurposeWorkspace.Permissions()

	if tok.RepositoryID != 101 || tok.Repository != "acme/app" || !maps.Equal(tok.Permissions(), withMetadata(want)) ||
		tok.Bearer() == "" {
		t.Fatalf("the token is for %d %s with %v", tok.RepositoryID, tok.Repository, tok.Permissions())
	}

	var asked mintAsked

	for _, m := range g.minted() {
		if len(m.RepositoryIDs) > 0 {
			asked = m
		}
	}

	if !slices.Equal(asked.RepositoryIDs, []int64{101}) || !maps.Equal(asked.Permissions, want) {
		t.Errorf("GitHub was asked %+v, want repository 101 alone and the workspace's permissions", asked)
	}
}

// A BROKER REFUSES A SECOND APP'S TOKEN ITS REGISTRATION DOES NOT NAME, and mints nothing: a
// repository its organisation's list leaves out, a repository its installation does not reach, a
// purpose another kind mints, and a runner App's registration asked for one; GitHub not answering
// the repository's read is could-not-tell.
func TestABrokerRefusesASecondAppsTokenItsRegistrationDoesNotName(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		installs  config.BrokerInstallation
		purpose   github.TokenPurpose
		repo      int64
		readFails bool
		want      error
	}{
		"a repository the list leaves out": {workspacesOn("acme", "acme/app"), github.PurposeWorkspace, 102,
			false, github.ErrNotCovered},
		"a repository the installation does not reach": {workspacesOn("acme", "acme/app"),
			github.PurposeWorkspace, 999, false, github.ErrNotCovered},
		"another kind's purpose": {workspacesOn("acme", "acme/app"), github.PurposeComment, 101, false,
			github.ErrTokenRefused},
		"a runner's registration": {config.BrokerInstallation{AppID: appID, InstallationID: 22, Target: "acme"},
			github.PurposeWorkspace, 101, false, github.ErrTokenRefused},
		"another repository of a repository target": {workspacesOn("acme/app"), github.PurposeWorkspace, 102,
			false, github.ErrNotCovered},
		"GitHub not answering the read": {workspacesOn("acme", "acme/app"), github.PurposeWorkspace, 101, true,
			github.ErrTokenUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			g := newSecondGitHub(t, config.BrokerKindWorkspaces, map[int64]string{101: "acme/app", 102: "acme/other"})
			g.readFails = tc.readFails

			client := secondBroker(t, g, tc.installs)

			target := github.OrganizationTarget("acme")
			if strings.Contains(tc.installs.Target, "/") {
				target = github.RepositoryTarget("acme", "app")
			}

			if _, err := client.RepositoryToken(t.Context(), target, appID, installationOf(tc.installs.Target),
				tc.purpose, tc.repo); !errors.Is(err, tc.want) {
				t.Errorf("RepositoryToken answered %v, want %v", err, tc.want)
			}

			for _, m := range g.minted() {
				if len(m.RepositoryIDs) > 0 {
					t.Errorf("GitHub was asked a repository token: %+v", m)
				}
			}
		})
	}
}

// A REPOSITORY TARGET'S SECOND APP MINTS FOR THAT REPOSITORY, and a second App's installation token is
// a read token narrowed to what its registration reaches.
func TestASecondAppsReadTokenIsNarrowedToItsRegistration(t *testing.T) {
	t.Parallel()

	g := newSecondGitHub(t, config.BrokerKindWorkspaces, map[int64]string{101: "acme/app"})
	client := secondBroker(t, g, workspacesOn("acme", "acme/app"))

	if _, err := client.Tokens(github.OrganizationTarget("acme"), appID, 22).InstallationToken(t.Context()); err != nil {
		t.Fatalf("InstallationToken: %v", err)
	}

	read := g.minted()
	if len(read) != 1 {
		t.Fatalf("GitHub was asked %d tokens, want the read token alone", len(read))
	}

	if !maps.Equal(read[0].Permissions, map[string]string{"metadata": "read"}) ||
		!slices.Equal(read[0].Repositories, []string{"app"}) || len(read[0].RepositoryIDs) != 0 {
		t.Errorf("the read token was asked as %+v, want metadata: read on app alone", read[0])
	}

	repo := newSecondGitHub(t, config.BrokerKindWorkspaces, map[int64]string{101: "acme/app"})
	byRepo := secondBroker(t, repo, workspacesOn("acme/app"))

	if _, err := byRepo.RepositoryToken(t.Context(), github.RepositoryTarget("acme", "app"), appID, 33,
		github.PurposeGoldenBuild, 101); err != nil {
		t.Errorf("a repository target's own repository was refused: %v", err)
	}
}

// A CLIENT HOLDS A BROKER'S ANSWER TO WHAT IT ASKED: a token for another repository or another grant
// is could-not-tell, never handed on.
func TestAClientRefusesARepositoryTokenOtherThanAsked(t *testing.T) {
	t.Parallel()

	want, _ := github.PurposeComment.Permissions()

	for name, answer := range map[string]tokenResponse{
		"another repository": {Deployment: deploymentA, Token: "ghs_x", RepositoryID: 202, Repository: "acme/x",
			Permissions: want},
		"another grant": {Deployment: deploymentA, Token: "ghs_x", RepositoryID: 101, Repository: "acme/app",
			Permissions: map[string]string{"pull_requests": "write", "contents": "write"}},
		"an expiry already past": {Deployment: deploymentA, Token: "ghs_x", RepositoryID: 101, Repository: "acme/app",
			Permissions: want, ExpiresAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if answer.ExpiresAt == "" {
				answer.ExpiresAt = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			}

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				answerJSON(w, answer)
			}))
			t.Cleanup(srv.Close)

			roots := x509.NewCertPool()
			roots.AddCert(srv.Certificate())

			gh := newSecondGitHub(t, config.BrokerKindComments, nil)

			cert, _ := testClient(t)
			client := NewClient(ClientOptions{URL: srv.URL, Certificate: cert, Roots: roots, GitHubAPI: gh.URL})

			_, err := client.RepositoryToken(t.Context(), github.OrganizationTarget("acme"), appID, 22,
				github.PurposeComment, 101)
			if !errors.Is(err, github.ErrTokenUnavailable) {
				t.Errorf("an answer for %s was taken: %v", name, err)
			}

			// AND THE TOKEN IT WAS IS ENDED, not left alive for its hour, and nothing is handed back.
			if got := gh.revoked.Load(); got != 1 {
				t.Errorf("the refused token was revoked %d times, want once", got)
			}

			if left, ok := errors.AsType[*github.UnrevokedTokens](err); ok {
				t.Errorf("a token GitHub confirmed revoked was handed back: %v", left)
			}

			// OR, WHERE GITHUB DID NOT CONFIRM IT, HANDED BACK to be asked again until it expires.
			failing := newSecondGitHub(t, config.BrokerKindComments, nil)
			failing.revokeFails = true

			before := time.Now()

			_, err = NewClient(ClientOptions{URL: srv.URL, Certificate: cert, Roots: roots, GitHubAPI: failing.URL}).
				RepositoryToken(t.Context(), github.OrganizationTarget("acme"), appID, 22, github.PurposeComment, 101)

			after := time.Now()
			left, ok := errors.AsType[*github.UnrevokedTokens](err)
			if !ok || len(left.Tokens) != 1 || left.Tokens[0].Bearer() != "ghs_x" ||
				!errors.Is(err, github.ErrTokenUnavailable) || failing.revoked.Load() != 1 {
				t.Fatalf("a refused token GitHub did not confirm revoked answered %v", err)
			}

			// ITS EXPIRY THE LATEST GITHUB COULD HAVE GIVEN IT, an hour and its skew from now, never the
			// refused answer's.
			const latest = time.Hour + 5*time.Minute
			if at := left.Tokens[0].ExpiresAt(); at.Before(before.Add(latest)) || at.After(after.Add(latest)) {
				t.Errorf("a refused token is asked again until %s, want an hour and five minutes from the refusal", at)
			}
		})
	}
}

// A COMMENTS APP'S REGISTRATION MINTS A COMMENT'S TOKEN, its installation proved against the comments
// App's permissions, and no workspace's.
func TestABrokerMintsACommentsAppsTokenAndNoWorkspaces(t *testing.T) {
	t.Parallel()

	g := newSecondGitHub(t, config.BrokerKindComments, map[int64]string{101: "acme/app"})
	client := secondBroker(t, g, config.BrokerInstallation{AppID: appID, InstallationID: 22, Target: "acme",
		Kind: config.BrokerKindComments, Repositories: []string{"acme/app"}})

	want, _ := github.PurposeComment.Permissions()

	tok, err := client.RepositoryToken(t.Context(), github.OrganizationTarget("acme"), appID, 22,
		github.PurposeComment, 101)
	if err != nil || !maps.Equal(tok.Permissions(), withMetadata(want)) {
		t.Fatalf("a comment's token answered %v with %v", err, tok.Permissions())
	}

	if _, err := client.RepositoryToken(t.Context(), github.OrganizationTarget("acme"), appID, 22,
		github.PurposeWorkspace, 101); !errors.Is(err, github.ErrTokenRefused) {
		t.Errorf("a comments App minted a workspace's token: %v", err)
	}
}

// ANOTHER DEPLOYMENT'S REGISTRATION IS REFUSED IN THE WORDS NO REGISTRATION IS, as a refusal of the
// registration, never a repository GitHub does not reach; and nothing logged carries a token.
func TestARepositoryTokenOfAnotherDeploymentsRegistrationSaysNothingOfIt(t *testing.T) {
	t.Parallel()

	g := newSecondGitHub(t, config.BrokerKindWorkspaces, map[int64]string{101: "acme/app", 202: "beta/app"})
	clients, logged := secondBrokerOf(t, g, map[string][]config.BrokerInstallation{
		deploymentA: {workspacesOn("acme", "acme/app")},
		deploymentB: {{AppID: appID, InstallationID: 23, Target: "beta", Kind: config.BrokerKindWorkspaces,
			Repositories: []string{"beta/app"}}},
	})

	if _, err := clients[deploymentA].RepositoryToken(t.Context(), github.OrganizationTarget("acme"), appID, 22,
		github.PurposeWorkspace, 101); err != nil {
		t.Fatalf("the deployment's own token: %v", err)
	}

	_, another := clients[deploymentA].RepositoryToken(t.Context(), github.OrganizationTarget("beta"), appID, 23,
		github.PurposeWorkspace, 202)
	_, nobody := clients[deploymentA].RepositoryToken(t.Context(), github.OrganizationTarget("gamma"), appID, 24,
		github.PurposeWorkspace, 303)

	if !errors.Is(another, github.ErrTokenRefused) || errors.Is(another, github.ErrNotCovered) ||
		another.Error() != strings.Replace(nobody.Error(), "gamma", "beta", 1) &&
			another.Error() != nobody.Error() {
		t.Errorf("another deployment's registration answered %v, and none %v; want one refusal of the registration",
			another, nobody)
	}

	if strings.Contains(logged.String(), "ghs_second") {
		t.Error("the broker logged a token")
	}
}

// A FAILURE IS ANSWERED FROM MEMORY, and GitHub asked again only once it lapses: every deployment on
// the App shares its budget. A mint GitHub refuses is a refusal, never a repository not reached.
func TestARepositoryTokensFailureIsRememberedAndAMintsRefusalIsAnswered(t *testing.T) {
	t.Parallel()

	g := newSecondGitHub(t, config.BrokerKindWorkspaces, map[int64]string{101: "acme/app"})
	g.readFails = true

	client := secondBroker(t, g, workspacesOn("acme", "acme/app"))

	for range 3 {
		if _, err := client.RepositoryToken(t.Context(), github.OrganizationTarget("acme"), appID, 22,
			github.PurposeWorkspace, 101); !errors.Is(err, github.ErrTokenUnavailable) {
			t.Fatalf("a read GitHub did not answer answered %v", err)
		}
	}

	if got := g.reads.Load(); got != 1 {
		t.Errorf("GitHub was asked %d times within the failure's memory, want once", got)
	}

	refusing := newSecondGitHub(t, config.BrokerKindWorkspaces, map[int64]string{101: "acme/app"})
	refusing.mintRefuses = true

	if _, err := secondBroker(t, refusing, workspacesOn("acme", "acme/app")).RepositoryToken(t.Context(),
		github.OrganizationTarget("acme"), appID, 22, github.PurposeWorkspace, 101); !errors.Is(err,
		github.ErrTokenRefused) || errors.Is(err, github.ErrNotCovered) {
		t.Errorf("a mint GitHub refused answered %v, want a refusal", err)
	}
}

// AN ORGANISATION'S SECOND APP NAMING NO REPOSITORY IS REFUSED BY THE BROKER ITSELF, whatever built its
// file, since its read token would reach the whole installation.
func TestABrokerRefusesAnOrganisationsSecondAppNamingNoRepository(t *testing.T) {
	t.Parallel()

	keyPath, _ := testAppKey(t)

	_, err := NewServer(&config.BrokerConfig{Listen: "unused", CertFile: "unused", KeyFile: "unused",
		Apps: []config.BrokerApp{{AppID: appID, PrivateKeyPath: keyPath}},
		Deployments: []config.BrokerDeployment{{ID: deploymentA, Clients: []string{"SHA256:x"},
			Installations: []config.BrokerInstallation{workspacesOn("acme")}}}}, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "names no repositories") {
		t.Errorf("an organisation's second App naming nothing answered %v", err)
	}
}

// A DEPLOYMENT THAT HOLDS NO KEY PROVES AN OWNER, TAKES A WORKSPACE'S TOKEN AND OPENS A COMMENT, ALL
// THROUGH THE BROKER (ADR-025's amendment, #2149): the control plane's workspaces App and comments App,
// built on a broker's client, against a real broker holding their keys, each token the purpose's
// and for the repository proved.
func TestAWorkspaceAndACommentRunThroughABrokerWithNoKeyOnTheHost(t *testing.T) {
	t.Parallel()

	repos := map[int64]string{101: "acme/app"}

	ws := newSecondGitHub(t, config.BrokerKindWorkspaces, repos)
	workspaces := secondBroker(t, ws, workspacesOn("acme", "acme/app"))

	tokens := github.NewWorkspaceTokensFromBroker(ws.URL, github.OrganizationTarget("acme"), appID, 22, workspaces)

	tok, err := tokens.Mint(t.Context(), github.WorkspaceRequest{Repository: "acme/app", RepositoryID: 101,
		OrgID: 7, UserID: 5})
	if err != nil {
		t.Fatalf("Mint through the broker: %v", err)
	}

	want, _ := github.PurposeWorkspace.Permissions()
	if tok.RepositoryID != 101 || !maps.Equal(tok.Permissions(), withMetadata(want)) {
		t.Errorf("the workspace's token is for %d with %v", tok.RepositoryID, tok.Permissions())
	}

	cs := newSecondGitHub(t, config.BrokerKindComments, repos)
	comments := secondBroker(t, cs, config.BrokerInstallation{AppID: appID, InstallationID: 22, Target: "acme",
		Kind: config.BrokerKindComments, Repositories: []string{"acme/app"}})

	session, err := github.NewCommentsAppFromBroker(cs.URL, github.OrganizationTarget("acme"), appID, 22,
		comments).Open(t.Context(), 101)
	if err != nil {
		t.Fatalf("a comment's session through the broker: %v", err)
	}

	session.Close(t.Context())

	// THE READ TOKEN SAYS WHICH KIND OF APP ITS REGISTRATION NAMES, which `billet check` holds the
	// config's to.
	for client, want := range map[*Client]string{workspaces: config.BrokerKindWorkspaces,
		comments: config.BrokerKindComments} {
		if _, kind, err := client.ReadToken(t.Context(), github.OrganizationTarget("acme"), appID, 22); err != nil ||
			kind != want {
			t.Errorf("a %s registration's read token said kind %q (%v)", want, kind, err)
		}
	}

	if got := cs.revoked.Load(); got != 1 {
		t.Errorf("the comment's token was revoked %d times on close, want once", got)
	}
}

// withMetadata is a grant as GitHub states it: what was asked, and metadata: read (measured
// 2026-12-14).
func withMetadata(asked map[string]string) map[string]string {
	out := maps.Clone(asked)
	if out == nil {
		out = map[string]string{}
	}

	out["metadata"] = "read"

	return out
}

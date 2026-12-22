// Package tokenbroker lets a control plane take installation tokens from a process
// that holds the App's key, so that a deployment holds none.
//
// An operator running many deployments under one GitHub App would otherwise put the
// one key on every control plane, and a compromise of any of them could mint tokens
// for every installation of the App. The broker holds the key and mints only what a
// deployment's own registration names, scoped to what that deployment needs. It never
// hands out the key, and has no route that could.
package tokenbroker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/wirecert"
)

// tokenRoute answers an installation's token: a runner App's, scoped to its registration, or a
// second App's read token.
const tokenRoute = "/v1/installation-token"

// repositoryTokenRoute answers a second App's token for one repository and one purpose (ADR-025's
// amendment, #2149).
const repositoryTokenRoute = "/v1/repository-token"

// repositoryTokenRequest is what a control plane asks a second App's token for: a purpose from
// billet's closed set, never a permission, and one repository by its id.
type repositoryTokenRequest struct {
	AppID          int64  `json:"app_id"`
	InstallationID int64  `json:"installation_id"`
	Target         string `json:"target"`
	Purpose        string `json:"purpose"`
	RepositoryID   int64  `json:"repository_id"`
}

// tokenRequest is what a control plane asks for. It says nothing about who is asking,
// which the broker reads from the handshake and from nowhere a caller writes.
type tokenRequest struct {
	AppID          int64  `json:"app_id"`
	InstallationID int64  `json:"installation_id"`
	Target         string `json:"target"`
}

// tokenResponse is a minted token, and which deployment the broker minted it for, so
// a host registered under the wrong deployment finds out from its first answer.
type tokenResponse struct {
	Deployment  string            `json:"deployment"`
	Token       string            `json:"token"`
	ExpiresAt   string            `json:"expires_at"`
	Permissions map[string]string `json:"permissions,omitempty"`
	// RepositoryID and Repository are the one repository a repository token reaches.
	RepositoryID int64  `json:"repository_id,omitempty"`
	Repository   string `json:"repository,omitempty"`
	// Kind is the kind of App the registration that minted an installation token names, so
	// `billet check` can tell a workspaces App registered as a comments App (#2149). An older
	// broker leaves it out, and an older client ignores it.
	Kind string `json:"kind,omitempty"`
}

// The closed set of refusals a caller branches on. Each has one status, and a message
// carries nothing the broker read from GitHub or from another deployment.
const (
	codeUnknownClient = "unknown-client"
	codeNotRegistered = "not-registered"
	codeNotInstalled  = "not-installed"
	codeMismatch      = "installation-mismatch"
	codeUnavailable   = "unavailable"
	codeBadRequest    = "bad-request"
	// codeNotReached is a repository the caller's own registration does not reach: said only once
	// the registration matched, so it says nothing of another deployment's.
	codeNotReached = "repository-not-reached"
)

type errorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// maxRequest bounds what is read of a request: three small fields.
const maxRequest = 4 << 10

// mintFresh is how much life a token the broker hands out has left, so that a caller
// holding one has a long while to come back during a broker outage.
const mintFresh = 10 * time.Minute

// verifyEvery is how long one proof that an installation is the registered target's
// stands. Minting needs the check only rarely, and GitHub's own refusal covers the rest.
const verifyEvery = time.Hour

const (
	// proofBound is the longest one proof may take, well inside what a client waits for an
	// answer: a held token must reach its caller while GitHub is stalled.
	proofBound = 10 * time.Second
	// proofRetry is how long an overdue proof that GitHub could not answer waits before
	// being asked again, so that a stall is not paid for by every request.
	proofRetry = 5 * time.Minute
)

// installation is one registered (deployment, app, installation, target).
type installation struct {
	// gate lets one request at a time through the failure memory, the proof, the mint and
	// the publishing of how that went. Without it a burst passes the memory together and
	// each asks GitHub, and a success can land beside a failure it then answers with.
	gate chan struct{}

	// failed and failedUntil are the failure this installation is answering with, under gate.
	failed      failure
	failedUntil time.Time

	deployment     string
	appID          int64
	installationID int64
	target         github.Target
	// actions is what this registration's tokens carry, and installationActions the
	// most any registration of the same installation asks: what the installation
	// itself must hold, since it is one grant whoever shares it.
	actions             github.ActionsAccess
	installationActions github.ActionsAccess
	key                 github.AppKey
	base                string

	// kind is which of the target's Apps this is (ADR-025's amendment): a runner's, whose tokens
	// carry actions, or a second App's, whose installation token is a read token and whose
	// repository tokens second mints, each for a repository the registration reaches (a repository
	// target's own, or one of an organisation's repositories).
	kind         string
	repositories map[string]bool
	second       github.WorkspaceTokens
	// repositoryFailures are the repository tokens' failures this installation answers with, under
	// gate.
	repositoryFailures map[repositoryAsk]rememberedFailure

	tokens github.TokenSource

	mu       sync.Mutex
	verified time.Time
	// proofRetryAt is when an overdue proof GitHub could not answer is next asked for.
	proofRetryAt time.Time
}

// Server is the broker's handler. It holds the keys and the registry, and is what
// serves behind a listener that requires a client certificate in the handshake.
type Server struct {
	clients       map[string]string
	installations map[installationKey]*installation
	log           *slog.Logger
	now           func() time.Time
	proofBound    time.Duration
	// verify proves an installation is the registered target's, a field so a test
	// counts it; production is github.VerifyAppAt.
	verify func(r *http.Request, inst *installation) error
}

type installationKey struct {
	deployment     string
	appID          int64
	installationID int64
	target         string
}

// NewServer builds the broker from its config, reading every App key once with the
// hardened reader a control plane's would have gone through.
func NewServer(cfg *config.BrokerConfig, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}

	type held struct {
		key  github.AppKey
		base string
	}

	apps := make(map[int64]held, len(cfg.Apps))

	for i := range cfg.Apps {
		key, err := github.ReadPrivateKeyFile(cfg.Apps[i].PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("app %d: %w", cfg.Apps[i].AppID, err)
		}

		apps[cfg.Apps[i].AppID] = held{key: key, base: cfg.Apps[i].APIURL}
	}

	s := &Server{
		clients:       map[string]string{},
		installations: map[installationKey]*installation{},
		log:           log,
		now:           time.Now,
		proofBound:    proofBound,
		verify:        verifyInstallation,
	}

	for i := range cfg.Deployments {
		d := &cfg.Deployments[i]

		for _, client := range d.Clients {
			s.clients[client] = d.ID
		}

		for j := range d.Installations {
			reg := &d.Installations[j]

			target, err := targetOf(reg.Target)
			if err != nil {
				return nil, err
			}

			app, ok := apps[reg.AppID]
			if !ok {
				return nil, fmt.Errorf("deployment %s names app %d, which this broker does not hold", d.ID, reg.AppID)
			}

			inst := &installation{
				gate:       make(chan struct{}, 1),
				deployment: d.ID, appID: reg.AppID, installationID: reg.InstallationID, target: target,
				actions: actionsOf(reg), key: app.key, base: app.base, kind: reg.EffectiveKind(),
				tokens: github.NewAppKeyTokensFor(app.base, reg.AppID, reg.InstallationID, app.key,
					github.ScopeFor(target, actionsOf(reg)), mintFresh),
			}

			// A SECOND APP'S INSTALLATION TOKEN IS A READ TOKEN, narrowed to what its registration
			// reaches, and its repository tokens are minted one repository and one purpose at a time.
			if reg.SecondApp() {
				// AN ORGANISATION'S SECOND APP NAMING NOTHING WOULD ASK GITHUB FOR THE WHOLE INSTALLATION:
				// refused here too, whatever built the file.
				if target.Repository == "" && len(reg.Repositories) == 0 {
					return nil, fmt.Errorf("deployment %s: a %s App on the organisation %s names no repositories",
						d.ID, reg.EffectiveKind(), target.Owner)
				}

				inst.repositories, inst.second = map[string]bool{}, github.NewWorkspaceTokensAt(app.base, target,
					reg.AppID, reg.InstallationID, app.key)
				inst.repositoryFailures = map[repositoryAsk]rememberedFailure{}

				var names []string

				if target.Repository != "" {
					names = []string{target.Repository}
				}

				for _, repo := range reg.Repositories {
					inst.repositories[strings.ToLower(repo)] = true

					_, name, _ := config.SplitRepository(repo)
					names = append(names, name)
				}

				inst.tokens = github.NewAppKeyTokensFor(app.base, reg.AppID, reg.InstallationID, app.key,
					github.TokenScope{Permissions: map[string]string{"metadata": "read"}, Repositories: names},
					mintFresh)
			}

			s.installations[keyOf(d.ID, reg.AppID, reg.InstallationID, reg.Target)] = inst
		}
	}

	// AN INSTALLATION IS VERIFIED AGAINST WHAT EVERY REGISTRATION OF IT ASKS: two
	// deployments may share one, and the grant one of them needs, write for a re-run,
	// is then the installation's, while each token still carries only its own
	// registration's. Verified against its own, a read-only deployment would be refused
	// an installation another deployment's write had widened.
	most := map[[2]int64]github.ActionsAccess{}
	for _, inst := range s.installations {
		if inst.kind != config.BrokerKindRunner {
			continue
		}

		id := [2]int64{inst.appID, inst.installationID}
		most[id] = max(most[id], inst.actions)
	}
	for _, inst := range s.installations {
		inst.installationActions = most[[2]int64{inst.appID, inst.installationID}]
	}

	return s, nil
}

// actionsOf is how much of `actions` a registration grants its tokens: write includes
// read.
func actionsOf(reg *config.BrokerInstallation) github.ActionsAccess {
	switch {
	case reg.ActionsWrite:
		return github.ActionsWrite
	case reg.ActionsRead:
		return github.ActionsRead
	default:
		return github.ActionsNone
	}
}

func keyOf(deployment string, appID, installationID int64, target string) installationKey {
	return installationKey{deployment, appID, installationID, strings.ToLower(target)}
}

func targetOf(path string) (github.Target, error) {
	if !strings.Contains(path, "/") {
		return github.OrganizationTarget(path), nil
	}

	owner, name, ok := config.SplitRepository(path)
	if !ok {
		return github.Target{}, fmt.Errorf("target %q is neither `owner` nor `owner/name`", path)
	}

	return github.RepositoryTarget(owner, name), nil
}

// VerifyConnection refuses a key this broker does not know in the handshake, on a
// resumed connection as on a fresh one.
//
// THE CONNECTION BUDGET IS CHARGED ONLY AFTER A HANDSHAKE SUCCEEDS, and any self-signed
// certificate satisfies RequireAnyClientCert, so checking this in the handler alone would
// let a stranger hold every place a registered deployment needs.
func (s *Server) VerifyConnection(state tls.ConnectionState) error {
	if len(state.PeerCertificates) == 0 {
		return errors.New("tokenbroker: no client certificate")
	}

	fingerprint := wirecert.FingerprintOfCert(state.PeerCertificates[0])
	if _, known := s.clients[fingerprint]; !known {
		s.log.Warn("refused a client this broker does not know", "fingerprint", fingerprint)

		return fmt.Errorf("tokenbroker: this broker does not know the key %s", fingerprint)
	}

	return nil
}

// ServeHTTP answers the broker's two routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if (r.URL.Path != tokenRoute && r.URL.Path != repositoryTokenRoute) || r.Method != http.MethodPost {
		s.refuse(w, http.StatusNotFound, codeBadRequest, "this broker serves two routes")

		return
	}

	// WHO IS ASKING COMES FROM THE HANDSHAKE AND FROM NOWHERE A CALLER WRITES. The
	// listener requires a certificate and verifies no chain, because a key is what is
	// registered: the handshake proved the caller holds it.
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		s.refuse(w, http.StatusUnauthorized, codeUnknownClient, "present the client certificate this broker knows")

		return
	}

	fingerprint := wirecert.FingerprintOfCert(r.TLS.PeerCertificates[0])

	deployment, known := s.clients[fingerprint]
	if !known {
		s.log.Warn("a client this broker does not know asked for a token", "fingerprint", fingerprint)
		s.refuse(w, http.StatusUnauthorized, codeUnknownClient,
			"this broker does not know the key "+fingerprint+"; register it with the deployment it proves")

		return
	}

	if r.URL.Path == repositoryTokenRoute {
		s.serveRepositoryToken(w, r, deployment)

		return
	}

	var req tokenRequest

	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequest))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&req); err != nil {
		s.refuse(w, http.StatusBadRequest, codeBadRequest, "the request is not one this broker reads")

		return
	}

	// THE REFUSAL THIS BROKER EXISTS FOR. It says the same whether the installation
	// is another deployment's or nobody's, so a caller learns nothing about who else
	// this broker serves.
	inst, registered := s.installations[keyOf(deployment, req.AppID, req.InstallationID, req.Target)]
	if !registered {
		s.log.Warn("a deployment asked for a token for an installation not registered to it",
			"deployment", deployment, "app", req.AppID, "installation", req.InstallationID, "target", req.Target)
		s.refuse(w, http.StatusForbidden, codeNotRegistered,
			"this installation and target are not registered to this deployment")

		return
	}

	token, failed := s.tokenFor(r, inst)
	if failed.status != 0 {
		s.refuse(w, failed.status, failed.code, failed.message)

		return
	}

	s.log.Info("served an installation token", "deployment", deployment, "app", req.AppID,
		"installation", req.InstallationID, "expires", token.ExpiresAt().Format(time.RFC3339))

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	if err := json.NewEncoder(w).Encode(tokenResponse{
		Deployment: deployment, Token: token.Bearer(), ExpiresAt: token.ExpiresAt().Format(time.RFC3339),
		Permissions: maps.Clone(token.Permissions()), Kind: inst.kind,
	}); err != nil {
		s.log.Warn("could not write a token to its caller", "deployment", deployment, "error", err)
	}
}

// tokenFor is the token this registration holds, or why there is none.
//
// A FAILURE IS ANSWERED ONCE AND THEN REMEMBERED BRIEFLY. Nothing else stands between one
// deployment's retries and the App's budget at GitHub, which every deployment on that App
// shares.
func (s *Server) tokenFor(r *http.Request, inst *installation) (github.Token, failure) {
	select {
	case inst.gate <- struct{}{}:
		defer func() { <-inst.gate }()
	case <-r.Context().Done():
		return github.Token{}, failure{http.StatusServiceUnavailable, codeUnavailable,
			"a token could not be minted just now"}
	}

	if inst.failedUntil.After(s.now()) {
		return github.Token{}, inst.failed
	}

	if status, code, message := s.proved(r, inst); status != 0 {
		failed := failure{status, code, message}
		s.noteFailure(r, inst, failed)

		return github.Token{}, failed
	}

	token, err := inst.tokens.InstallationToken(r.Context())
	if err != nil {
		s.log.Error("could not mint an installation token", "deployment", inst.deployment, "app", inst.appID,
			"installation", inst.installationID, "error", err)

		failed := mintFailure(err)
		if failed.status != http.StatusServiceUnavailable {
			s.forgetProof(inst)
		}

		s.noteFailure(r, inst, failed)

		return github.Token{}, failed
	}

	inst.failedUntil = time.Time{}

	return token, failure{}
}

// failureMemory is how long a broker repeats a failure rather than asking GitHub again.
// Short, because the next answer may be different and a control plane's refresh waits
// on it; a held token rides this out.
const failureMemory = 30 * time.Second

// failure is a refusal as a caller reads it.
type failure struct {
	status        int
	code, message string
}

// noteFailure remembers one, unless the caller going away is what caused it: that says
// nothing about the installation.
func (s *Server) noteFailure(r *http.Request, inst *installation, failed failure) {
	if r.Context().Err() != nil {
		return
	}

	inst.failed, inst.failedUntil = failed, s.now().Add(failureMemory)
}

func (s *Server) forgetProof(inst *installation) {
	inst.mu.Lock()
	defer inst.mu.Unlock()

	inst.verified = time.Time{}
}

// mintFailure reads why GitHub would not mint. ONLY GITHUB'S OWN DEFINITE WORD IS A
// REFUSAL: its 5xx, a throttle and a failure to reach it are could-not-tell, and so is
// anything that is not GitHub's answer at all.
func mintFailure(err error) failure {
	api, answered := errors.AsType[*github.APIError](err)

	switch {
	case !answered, github.Undecided(err):
		return failure{http.StatusServiceUnavailable, codeUnavailable, "a token could not be minted just now"}
	case api.Status == http.StatusNotFound:
		return failure{http.StatusNotFound, codeNotInstalled, "the App is not installed there"}
	default:
		return failure{http.StatusForbidden, codeMismatch, "GitHub refused this App a token for that installation"}
	}
}

// proved checks that an installation really is the registered target's before a
// token is minted for it, at most once per verifyEvery. A registry names ids an
// operator typed, and a wrong one would mint another owner's token for this caller.
//
// COULD-NOT-TELL IS NOT NO. GitHub not answering says nothing about the installation:
// once proved it stays proved, and never proved answers unavailable, not refused.
func (s *Server) proved(r *http.Request, inst *installation) (int, string, string) {
	inst.mu.Lock()
	defer inst.mu.Unlock()

	if !inst.verified.IsZero() && (s.now().Sub(inst.verified) < verifyEvery || s.now().Before(inst.proofRetryAt)) {
		return 0, "", ""
	}

	// ITS OWN BOUND, because this answers a caller that waits a limited time for a token this
	// broker may already hold, and a stalled GitHub must not take that wait.
	ctx, cancel := context.WithTimeout(r.Context(), s.proofBound)
	defer cancel()

	err := s.verify(r.WithContext(ctx), inst)

	switch {
	case err == nil:
		inst.verified, inst.proofRetryAt = s.now(), time.Time{}

		return 0, "", ""
	// THE CALLER WENT AWAY, which says nothing about the installation, and must not
	// erase a proof a later outage would need.
	case r.Context().Err() != nil:
		return http.StatusServiceUnavailable, codeUnavailable, "the installation could not be checked just now"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, github.ErrAppUnverifiable), github.Undecided(err):
		s.log.Warn("could not prove an installation is the one registered", "deployment", inst.deployment,
			"installation", inst.installationID, "error", err)

		if !inst.verified.IsZero() {
			inst.proofRetryAt = s.now().Add(proofRetry)

			return 0, "", ""
		}

		return http.StatusServiceUnavailable, codeUnavailable, "the installation could not be checked just now"
	default:
		s.log.Error("an installation is not what its registration says", "deployment", inst.deployment,
			"installation", inst.installationID, "target", inst.target.Path(), "error", err)

		inst.verified = time.Time{}

		if errors.Is(err, github.ErrNotInstalled) {
			return http.StatusNotFound, codeNotInstalled, "the App is not installed there"
		}

		return http.StatusForbidden, codeMismatch, "the installation is not what this broker's registration says"
	}
}

// verifyInstallation proves an installation is the registered target's with the permissions its
// kind holds: a runner App's, a workspaces App's or a comments App's exact set.
func verifyInstallation(r *http.Request, inst *installation) error {
	var err error

	switch inst.kind {
	case config.BrokerKindWorkspaces:
		_, err = github.VerifyWorkspacesAppAt(r.Context(), nil, inst.base, inst.appID, inst.key, inst.target,
			inst.installationID)
	case config.BrokerKindComments:
		_, err = github.VerifyCommentsAppAt(r.Context(), nil, inst.base, inst.appID, inst.key, inst.target,
			inst.installationID)
	default:
		_, err = github.VerifyAppAt(r.Context(), nil, inst.base, inst.appID, inst.key, inst.target,
			inst.installationID, inst.installationActions)
	}

	return err //nolint:wrapcheck // read through by proved, and logged whole.
}

// serveRepositoryToken answers a second App's token for one repository and one purpose, only for a
// registration of that App whose kind mints the purpose and whose target reaches the repository,
// read by its id through the App's installation; GitHub's answer is held to exactly that
// repository and those permissions. A refusal of the registration says the same whatever it refused,
// so a caller learns nothing of another deployment's; a repository the caller's own registration does
// not reach is said so apart, since that is its own registration's word.
//
// ONE QUESTION AN INSTALLATION AT A TIME, AND A FAILURE REMEMBERED BRIEFLY, as for an installation's
// token: every deployment on the App shares its budget at GitHub, and nothing else stands between
// one deployment's retries and it.
func (s *Server) serveRepositoryToken(w http.ResponseWriter, r *http.Request, deployment string) {
	var req repositoryTokenRequest

	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequest))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&req); err != nil || req.RepositoryID <= 0 {
		s.refuse(w, http.StatusBadRequest, codeBadRequest, "the request is not one this broker reads")

		return
	}

	purpose := github.TokenPurpose(req.Purpose)

	// A RUNNER'S REGISTRATION IS NO KIND A PURPOSE BELONGS TO, so this refuses it too.
	inst, registered := s.installations[keyOf(deployment, req.AppID, req.InstallationID, req.Target)]
	if !registered || purpose.Kind() != inst.kind {
		s.log.Warn("a deployment asked for a repository token its registration does not name",
			"deployment", deployment, "app", req.AppID, "installation", req.InstallationID, "target", req.Target,
			"purpose", req.Purpose)
		s.refuse(w, http.StatusForbidden, codeNotRegistered,
			"this installation, target and purpose are not registered to this deployment")

		return
	}

	select {
	case inst.gate <- struct{}{}:
		defer func() { <-inst.gate }()
	case <-r.Context().Done():
		s.refuse(w, http.StatusServiceUnavailable, codeUnavailable, "a token could not be minted just now")

		return
	}

	asked := repositoryAsk{id: req.RepositoryID, purpose: purpose}

	if failed, held := inst.repositoryFailures[asked]; held && failed.until.After(s.now()) {
		s.refuse(w, failed.status, failed.code, failed.message)

		return
	}

	token, failed := s.repositoryTokenFor(r, inst, asked)
	if failed.status != 0 {
		if r.Context().Err() == nil {
			inst.repositoryFailures[asked] = rememberedFailure{failure: failed, until: s.now().Add(failureMemory)}
		}

		s.refuse(w, failed.status, failed.code, failed.message)

		return
	}

	delete(inst.repositoryFailures, asked)

	s.log.Info("served a repository token", "deployment", deployment, "app", inst.appID,
		"installation", inst.installationID, "repository", token.Repository, "purpose", purpose,
		"expires", token.ExpiresAt().Format(time.RFC3339))

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	if err := json.NewEncoder(w).Encode(tokenResponse{
		Deployment: deployment, Token: token.Bearer(), ExpiresAt: token.ExpiresAt().Format(time.RFC3339),
		Permissions: maps.Clone(token.Permissions()), RepositoryID: token.RepositoryID, Repository: token.Repository,
	}); err != nil {
		// A TOKEN THAT DID NOT REACH ITS CALLER IS ENDED, not left alive for its hour.
		s.log.Warn("could not write a repository token to its caller; it is revoked", "deployment", deployment,
			"repository", token.Repository, "error", err)
		s.revoke(r.Context(), inst, token)
	}
}

// repositoryAsk is one repository token's question, which a failure is remembered for.
type repositoryAsk struct {
	id      int64
	purpose github.TokenPurpose
}

// rememberedFailure is a failure answered until it lapses.
type rememberedFailure struct {
	failure

	until time.Time
}

// repositoryTokenFor is the token asked, or why there is none: the installation proved, the
// repository read by its id and held to the registration, and the mint held to GitHub's answer.
func (s *Server) repositoryTokenFor(r *http.Request, inst *installation, asked repositoryAsk,
) (github.RepositoryToken, failure) {
	if status, code, message := s.proved(r, inst); status != 0 {
		return github.RepositoryToken{}, failure{status, code, message}
	}

	// THE REPOSITORY IS THE REGISTRATION'S, read by its id: a repository target's own, or one an
	// organisation's registration names, its name compared without case, as GitHub compares it.
	name, err := inst.second.RepositoryNameByID(r.Context(), asked.id)

	switch {
	case errors.Is(err, github.ErrNotCovered):
		return github.RepositoryToken{}, failure{http.StatusForbidden, codeNotReached,
			"the repository is not one this registration's tokens reach"}
	case err != nil:
		s.log.Warn("could not read a repository a token was asked for", "deployment", inst.deployment,
			"installation", inst.installationID, "repository_id", asked.id, "error", err)

		return github.RepositoryToken{}, failure{http.StatusServiceUnavailable, codeUnavailable,
			"a token could not be minted just now"}
	case !inst.reaches(name):
		s.log.Warn("a deployment asked for a token for a repository its registration does not name",
			"deployment", inst.deployment, "installation", inst.installationID, "repository", name)

		return github.RepositoryToken{}, failure{http.StatusForbidden, codeNotReached,
			"the repository is not one this registration's tokens reach"}
	}

	token, err := inst.second.MintForPurpose(r.Context(), asked.id, name, asked.purpose)
	if err != nil {
		s.log.Error("could not mint a repository token", "deployment", inst.deployment, "app", inst.appID,
			"installation", inst.installationID, "repository", name, "purpose", asked.purpose, "error", err)

		// WHAT A REFUSED MINT LEFT ALIVE IS ASKED TO END AGAIN, never left for its hour.
		if unrevoked, ok := errors.AsType[*github.UnrevokedTokens](err); ok {
			for _, left := range unrevoked.Tokens {
				s.revoke(r.Context(), inst, left)
			}
		}

		failed := mintFailure(err)
		if failed.status != http.StatusServiceUnavailable {
			s.forgetProof(inst)
		}

		return github.RepositoryToken{}, failed
	}

	return token, failure{}
}

// revoke ends a repository token the broker minted and did not hand over, past its caller's going
// away, which must not keep it alive, within proofBound, and says when GitHub would not confirm it.
func (s *Server) revoke(ctx context.Context, inst *installation, token github.RepositoryToken) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.proofBound)
	defer cancel()

	if err := inst.second.Revoke(ctx, token); err != nil {
		s.log.Error("could not revoke a repository token this broker did not hand over; it lives until it "+
			"expires", "deployment", inst.deployment, "repository", token.Repository,
			"expires", token.ExpiresAt().Format(time.RFC3339), "error", err)
	}
}

// reaches says the registration's tokens may reach repository, by its owner/name.
func (inst *installation) reaches(repository string) bool {
	if inst.target.Repository != "" {
		return strings.EqualFold(repository, inst.target.Path())
	}

	return inst.repositories[strings.ToLower(repository)]
}

func (s *Server) refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(errorResponse{Code: code, Message: message}); err != nil {
		s.log.Warn("could not write a refusal to its caller", "code", code, "error", err)
	}
}

// loadBounded reads a small PEM file through one descriptor no FIFO can hang.
func loadBounded(path string) ([]byte, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	defer func() { _ = f.Close() }()

	body, err := regularfile.ReadAllLimited(f, path, maxPEM)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	return body, nil
}

// maxPEM bounds a key or a bundle read: past this it is not one.
const maxPEM = 1 << 20

// Package workspacectl is the control plane's workspace and golden controller
// (ADR-017, #509): the requests an owner or an operator makes, and the reconciler
// that carries each out over the node wire and records in the ledger only what a
// node's answer proves.
//
// NOTHING HERE STOPS A WORKSPACE ON ITS OWN. A suspend, a resume and a deletion are
// carried out only for an explicit request the ledger holds; idle time produces a
// warning and a recommendation, never an action. And capacity a workspace holds
// comes back only on a proof its compute is gone (alloc.MarkComputeGone).
package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guestclone"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// Wire is the node wire as the controller uses it.
type Wire interface {
	WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool)
	WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
		fence nodeplane.WorkspaceDispatch) (nodeapi.CommandResult, string, error)
}

// The plane is the wire; this fails the build if it stops being one.
var _ Wire = (*nodeplane.Plane)(nil)

// Notifier tells a workspace's owner it has been idle. Best effort: a warning that
// cannot be delivered is logged, and its record in the ledger stands.
type Notifier interface {
	NotifyIdle(ctx context.Context, idle alloc.IdleWorkspace, since, now time.Time) error
}

// WriteAccess proves a workspace's owner may write to its repository, through the
// workspaces App of the target the repository belongs to (ADR-017, #512). The App
// alone entitles no one: an installation covering a repository says nothing about
// who may use it, so a workspace is created, and forked, only on GitHub's word that
// its owner may write.
type WriteAccess interface {
	// ResolveRepository names a repository by GitHub's id, read by its owner/name:
	// what a golden is built for, and what every workspace restored from it is
	// compared with. It proves nothing about anyone's access.
	ResolveRepository(ctx context.Context, repository string) (int64, error)
	// ProveNewOwner resolves the owner's login, the organisation and the repository
	// to GitHub's ids, once, and proves by those ids that the owner may write. A
	// refusal and could-not-tell are both errors.
	ProveNewOwner(ctx context.Context, owner, organisation, repository string) (alloc.ProvedOwner, error)
	// ProveOwner proves, by the ids recorded when the workspace was created, that
	// its owner may still write to its repository, named as it was then.
	ProveOwner(ctx context.Context, repository string, owner alloc.ProvedOwner) error
	// Mint proves, by the ids the workspace recorded, that its owner may still write,
	// and mints its repository token for that one repository (#1001). GitHub's refusal
	// is github.ErrNoWriteAccess, ErrNotCovered or ErrOutsideTarget; a grant other than
	// the one asked is github.ErrScopeMismatch; anything else is could-not-tell.
	Mint(ctx context.Context, ws workspace.Workspace) (github.RepositoryToken, error)
	// Revoke ends a repository token at GitHub.
	Revoke(ctx context.Context, tok github.RepositoryToken) error
	// MintBuildToken mints a golden build's token (#518): read access to one repository's
	// contents, for the hour a token lasts, which proves nobody's access.
	MintBuildToken(ctx context.Context, repository string) (github.RepositoryToken, error)
	// ReadGoldenFile reads the repository's golden declaration (#518) at ref, a branch or a
	// tag by name or empty for the default branch, with a token minted for the read and
	// revoked after it: found, proved absent, or a refusal; anything else could-not-tell.
	ReadGoldenFile(ctx context.Context, repository, ref string) (github.GoldenFile, error)
}

// GranteeAccess is what proves a person a workspace is shared with (#1322), through the
// same workspaces App a WriteAccess asks: their login named by GitHub's id, and whether
// they may still read, or write, the repository. A WriteAccess that is not one proves no
// grantee.
type GranteeAccess interface {
	// ResolveGrantee names a login by GitHub's id, read through the App serving
	// repository. It proves nothing about access; GitHub knowing no such user is
	// github.ErrNoWriteAccess.
	ResolveGrantee(ctx context.Context, repository, login string) (int64, error)
	// ProveReader proves, by ids, that who may read the repository: GitHub's refusal is
	// github.ErrNoReadAccess, ErrNotCovered or ErrOutsideTarget, anything else
	// could-not-tell.
	ProveReader(ctx context.Context, repository string, who alloc.ProvedOwner) error
	// ProveGranteeWriter proves, by ids, that who may write the repository, held to every
	// flag of their role: GitHub's refusal is github.ErrNoWriteAccess, ErrNotCovered or
	// ErrOutsideTarget, a role or flags that disagree could-not-tell.
	ProveGranteeWriter(ctx context.Context, repository string, who alloc.ProvedOwner) error
}

// ErrNoWriteProof is a create or a fork asked of a controller that can prove
// nothing about who may write: no target's workspaces App serves workspaces.
var ErrNoWriteProof = errors.New("workspacectl: nothing here can prove a workspace's owner may write to its " +
	"repository: no target has a workspaces_app")

// ErrNotProved is a create, a fork or a resume refused because its owner was not
// proved able to write: GitHub's refusal, or GitHub not answering, which the error
// it wraps tells apart. Either way nothing was recorded.
var ErrNotProved = errors.New("workspacectl: the owner was not proved able to write to the repository")

// ErrNotConfigured is a request to a control plane whose server.workspaces is absent.
var ErrNotConfigured = errors.New("workspacectl: this control plane runs no workspaces " +
	"(server.workspaces is not configured)")

// Requests is the request side of the controller: the creates, forks and explicit
// requests an owner or an operator makes, each recorded in the ledger for the
// reconciler to carry out. It needs no node wire, so the edge holds one of its own,
// built before scheduling starts (#517).
type Requests struct {
	alloc *alloc.Allocator
	cfg   *config.WorkspacesConfig
	// access proves an owner may write before a create, a fork or a resume; nil
	// refuses all three.
	access WriteAccess
	// accepted are the image components this deployment accepts (images.accept), which bound
	// what a golden's components may add to a workspace's network (#1446); none accepts none.
	accepted []config.ImageComponent
	// dropped is each golden whose components named one outside accepted, said once.
	droppedMu sync.Mutex
	dropped   map[string]bool
}

// NewRequests is the request side alone, over the ledger, configured by the same
// options a Controller takes (only those that touch requests have any effect), so
// what steers a harness's controller steers the edge's requests too.
func NewRequests(a *alloc.Allocator, cfg *config.WorkspacesConfig, opts ...Option) (*Requests, error) {
	if a == nil {
		return nil, errors.New("workspacectl: requests need the ledger")
	}

	c := &Controller{Requests: &Requests{alloc: a, cfg: cfg}}
	for _, opt := range opts {
		opt(c)
	}

	return c.Requests, nil
}

// Controller is the workspace and golden controller.
type Controller struct {
	*Requests

	// leftAlone is every golden family, by store and builder, this process said it left alone
	// because another deployment owns it, so it is said once, never every pass.
	aloneMu   sync.Mutex
	leftAlone map[string]bool

	// agentRetries is each workspace whose suspension is asked again: once, a little later, where
	// its guest refused it because the coding agent did not end in time (#1682), or backing off
	// within a bound where nothing in its guest listened yet (#2186). This process's own, so a
	// restart forgoes a retry, which refuses nothing.
	retryMu      sync.Mutex
	agentRetries map[string]agentRetry

	// recoveries is each workspace whose generations this process discarded for its recovery
	// (#1688), by the epoch it was at, so a recovery waiting for room asks no discard again.
	recoverMu  sync.Mutex
	recoveries map[string]int64
	// admitted is the epoch each recovery was found refused by nothing at (#2336), under recoverMu.
	admitted map[string]int64
	// lostRootSilence is when each host last gave no answer about a lost root (#2336), the pass's alone.
	lostRootSilence map[string]time.Time

	wire       Wire
	deployment string
	log        *slog.Logger
	now        func() time.Time
	// elapsed is how long has passed since a time this process read from now, by its
	// monotonic clock where it carries one; nil is now's own difference (WithElapsed).
	elapsed func(since time.Time) time.Duration
	notify  Notifier
	every   time.Duration
	// kick asks a pass beside every's ticks (#2279); nil asks none.
	kick       *Kick
	sweepEvery time.Duration
	lastSweep  time.Time

	// findEvery is how often a running compute's host is asked whether its instance
	// exists, and absenceGrace how far apart two absences must be to prove it gone; the
	// Computes it carries its computes through is built with them.
	findEvery    time.Duration
	absenceGrace time.Duration
	*Computes

	// previewOrigin is each preview port's URL, nil when the edge serves no previews.
	previewOrigin func(port uint16, workspace string) string

	// secrets opens each workspace's secrets, nil for a controller that delivers none.
	secrets SecretSets

	// generationKeys answers each workspace's generation key (#514), nil for a controller
	// that asks no suspend and no resume.
	generationKeys GenerationKeys

	// tokens is every workspace compute's repository tokens, by compute id, and
	// revoking the tokens whose revocation GitHub did not confirm (tokens.go). Only the
	// pass reads or writes them, and passes are serial.
	tokens   map[string]*computeTokens
	revoking []pendingRevocation
	// builds is every application build's tokens this process minted, by builder compute
	// (buildtoken.go). Only the pass reads or writes them.
	builds map[string]*buildTokens
	// unfitCaptures is when this process first saw each golden build's capture answered unfit at
	// its hold (#2157), by builder compute, forgotten once the build is not building: its golden
	// fails only once it is still unfit captureUnfitGrace later. Only the pass reads or writes them.
	unfitCaptures map[string]time.Time
	// buildingSaid is when each golden build its node last said is still building was last logged
	// (#2435), by builder compute, forgotten once the build is not building. Only the pass reads or
	// writes them.
	buildingSaid map[string]time.Time
	// suspendPaces is every suspend whose node did not answer, by workspace: asked again only at
	// its pace, never every pass. Only the pass reads or writes them.
	suspendPaces map[string]suspendPace
	// renewNext is where the next pass's renewals begin, so a pass that ran out of time
	// leaves none to wait behind the same ones again.
	renewNext int
	// startMints is the wall-clock time this pass has spent minting starts' tokens, and
	// revokesLeft how many revocations it may still ask: each is the pass's whole
	// allowance, so neither a backlog of starts nor two sweeps of the queue take the time
	// a running guest's renewal needs.
	startMints  time.Duration
	renewSpent  time.Duration
	revokesLeft int

	// homes makes each workspace's owner's home, nil for a deployment that gives none
	// (homes.go); homesState is what this process delivered of each compute's, and
	// homesNext where the next pass's renewals begin. Only the pass reads or writes them.
	homes      Homes
	homesState map[string]*computeHome
	// homeProbes is what this process asked each node's process of its EFS homes, and when
	// it asks again (homeprobe.go).
	homeProbes map[string]homeProbed
	homesNext  int
	// homeStartSpent is the wall-clock time this pass's starts have spent making homes, and
	// startHomes the home made for each start not yet answered.
	homeStartSpent time.Duration
	homeRenewSpent time.Duration
	startHomes     map[string]startHomeMade
	// heldResumes are the starts resuming a conversation a host took and that are held,
	// for a process that cannot be told or a home the deployment no longer gives, each
	// said once (#1037).
	heldResumes map[string]bool
	// heldDispatched is when each held dispatched start's host was last asked what it
	// became (dispatchedStartAnswerLost), whatever it answered, so it is asked at most once
	// each findEvery, and whether its hold was said, once a hold (#1380).
	heldDispatched map[string]heldStart
	// heldRefused is the same for each start sent whose answer was lost and that a refusal now
	// holds (refuseStart, #1428): its network no longer covered, or its home never to be made.
	heldRefused map[string]heldStart
	// narrowedSaid is each claimed resume said to wait on a narrowed configuration (#1447), by compute.
	narrowedSaid map[string]bool
	// waitedResumes is each placed resumed create said to wait for its node (#1471), by compute.
	waitedResumes  map[string]bool
	startHomeRetry map[string]startRetry
	// homeRevokeSpent is the wall-clock time this pass has spent revoking keys owed their
	// revocation, and homeRevokeRetry when each that failed is asked again (homes.go).
	homeRevokeSpent time.Duration
	homeRevokeRetry map[string]startRetry
	// homeRevokeNext is the owed key the next pass's revocations begin at (homes.go).
	homeRevokeNext revokeCursor
	// homeKeys is the sweep for keys a restored ledger forgot (homekeys.go).
	homeKeys homeKeySweep
	// cloneAsked is when each running compute's host was last asked what became of its
	// workspace's clone (clone.go), so a host is asked at most once each findEvery. Only
	// the pass reads or writes it.
	cloneAsked map[string]time.Time
	// cloneNext is where the next pass begins asking, so a pass that ran out of time
	// leaves none to wait behind the same ones again.
	cloneNext int
	// cloneUnanswered is how many asks in a row of each compute's host went unanswered,
	// which spaces its next ask out (cloneInterval).
	cloneUnanswered map[string]int
	// cloneFirst is the compute whose ask the last pass's budget cut short, asked first the
	// next pass unless it was first then too.
	cloneFirst string
}

// Option configures a Controller.
type Option func(*Controller)

// WithNotifier delivers idle warnings.
func WithNotifier(n Notifier) Option { return func(c *Controller) { c.notify = n } }

// WithAcceptedComponents names the image components this deployment accepts (images.accept),
// beyond which no golden's components add an agent's hosts (#1446). A controller given none
// accepts none.
func WithAcceptedComponents(accepted []config.ImageComponent) Option {
	return func(c *Controller) { c.accepted = slices.Clone(accepted) }
}

// WithWriteAccess is what proves an owner may write before a workspace is created
// or forked. Without it both are refused.
func WithWriteAccess(w WriteAccess) Option { return func(c *Controller) { c.access = w } }

// WithPreviewOrigins names each preview port's URL as a browser opens it, the edge's own
// spelling (config.EdgeConfig.PreviewOrigin), which a workspace's guest is told. Without
// it the guest is told none.
func WithPreviewOrigins(origin func(port uint16, workspace string) string) Option {
	return func(c *Controller) { c.previewOrigin = origin }
}

// WithClock replaces the clock.
func WithClock(now func() time.Time) Option { return func(c *Controller) { c.now = now } }

// WithElapsed sets how a controller measures time passed since a moment it read, apart from
// the wall clock WithClock sets: a test's clock stepped one way while time passes another.
func WithElapsed(elapsed func(since time.Time) time.Duration) Option {
	return func(c *Controller) { c.elapsed = elapsed }
}

// WithAbsence sets how often a running compute's host is asked whether its instance
// exists, and the grace two absences must span to prove it gone.
func WithAbsence(every, grace time.Duration) Option {
	return func(c *Controller) { c.findEvery, c.absenceGrace = every, grace }
}

// WithInterval sets how often the reconciler passes, and how often the reclaim sweep
// runs inside a pass.
func WithInterval(pass, sweep time.Duration) Option {
	return func(c *Controller) { c.every, c.sweepEvery = pass, sweep }
}

// New builds the controller. cfg nil is a control plane that runs no workspaces:
// every request is refused with ErrNotConfigured, and the reconciler still settles
// what an earlier configuration left, because a charged compute is released only
// on proof.
func New(a *alloc.Allocator, wire Wire, cfg *config.WorkspacesConfig, deployment string, log *slog.Logger,
	opts ...Option,
) (*Controller, error) {
	if a == nil || wire == nil {
		return nil, errors.New("workspacectl: a controller needs the ledger and the node wire")
	}

	if strings.TrimSpace(deployment) == "" {
		return nil, errors.New("workspacectl: a controller needs the deployment identity a golden's evidence names")
	}

	if log == nil {
		log = slog.Default()
	}

	c := &Controller{
		Requests: &Requests{alloc: a, cfg: cfg}, wire: wire, deployment: deployment, log: log, now: time.Now,
		every: 5 * time.Second, sweepEvery: 10 * time.Minute,
		findEvery: 30 * time.Second, absenceGrace: 2 * time.Minute,
		tokens:          map[string]*computeTokens{},
		builds:          map[string]*buildTokens{},
		unfitCaptures:   map[string]time.Time{},
		buildingSaid:    map[string]time.Time{},
		homesState:      map[string]*computeHome{},
		homeProbes:      map[string]homeProbed{},
		startHomes:      map[string]startHomeMade{},
		heldResumes:     map[string]bool{},
		heldDispatched:  map[string]heldStart{},
		heldRefused:     map[string]heldStart{},
		narrowedSaid:    map[string]bool{},
		waitedResumes:   map[string]bool{},
		startHomeRetry:  map[string]startRetry{},
		homeRevokeRetry: map[string]startRetry{},
		cloneAsked:      map[string]time.Time{}, cloneUnanswered: map[string]int{},
	}

	for _, opt := range opts {
		opt(c)
	}

	computes, err := NewComputes(a, wire, log, c.now, c.findEvery, c.absenceGrace)
	if err != nil {
		return nil, err
	}

	c.Computes = computes
	c.Computes.homes = c.homes

	return c, nil
}

// CreateRequest asks for a workspace.
type CreateRequest struct {
	Owner, Organisation, Repository, Name, GoldenID, By string
	// OwnerID, when positive, is GitHub's id for the person asking, as their
	// sign-in proved it: the owner's login must resolve to it, or the create is
	// refused, so a login renamed and taken by somebody else gives nobody a
	// workspace of another's (#517).
	OwnerID int64

	// Network is the egress list and preview ports the workspace asks for, which the
	// configured server.workspaces.network must cover; nil is the configured one.
	Network *workspace.Network

	// Ref is the ref the workspace's checkout is cloned at (#1150): a branch, a tag or a
	// whole commit, empty for the repository's default branch.
	Ref string

	// Resume is a conversation, by its id, that the new workspace's agent resumes rather
	// than beginning a new one (#1037): one of the asker's own, which none of their open
	// workspaces may still hold. Its repository and, unless Ref names one, its ref are the
	// newest of their workspaces that held it; Repository, when given, must be the same.
	Resume string

	// AcceptUnsettled resumes a conversation whose last holder was stopped without its
	// owner's home settled (#1316), whose latest turns may be missing from it: the person
	// accepts what the home holds.
	AcceptUnsettled bool

	// Task, when set, is what the new workspace's agent is asked when its conversation
	// begins (#519), the person's own words: its first launch carries it as a scheduled
	// run's does, so the allocator places it only where that launch can be made.
	Task *alloc.Task

	// Asked is a task an MCP client asked with the create (#1623), recorded waiting for its owner
	// with the workspace and asked of its agent only once they confirm it.
	Asked *alloc.TaskAsk

	// Host, when set, is the one host the workspace may be placed on, by its node name (#519).
	Host string

	// Size, when set, is the size of its repository's golden the workspace starts from, by the name
	// the repository declares it by (#519); never beside a golden named. Empty is the first declared
	// size that has a golden, or, where none is declared, the newest.
	Size string

	// resumeHome is the home the resumed conversation is kept in, which the create needs.
	resumeHome string

	// resumedRepository and resumedOrganisation are GitHub's ids for the repository and the
	// organisation the resumed conversation's workspace was of, which the new proof must
	// name again: a name renamed and given to another is not the conversation's.
	resumedRepository, resumedOrganisation int64
}

// ErrConversationUnknown is a create that resumes a conversation none of the asker's
// workspaces recorded: one billet never started an agent on may be held by a workspace
// from before it recorded them, which nothing could tell.
var ErrConversationUnknown = errors.New("none of your workspaces held that conversation")

// ErrConversationNotKept is a create that resumes a conversation no workspace of its
// owner's proved it kept in their home: one kept on a workspace's own disk ended with it.
var ErrConversationNotKept = errors.New("this conversation was never proved kept in your home, " +
	"so it may have been on its workspace's own disk, which ended with it")

// ErrConversationUnsettled is a create that resumes a conversation whose workspace was
// stopped without its owner's home settled (#1316): the home may lack its latest turns, which
// its guest had not written back when its VMM was stopped.
var ErrConversationUnsettled = errors.New("this conversation's latest turns may not have reached your home: " +
	"its workspace was stopped before its home was written back")

// ErrConversationElsewhere is a create that resumes a conversation kept in a home the
// deployment no longer gives its workspaces: another home holds no such conversation.
var ErrConversationElsewhere = errors.New("this conversation is kept in a home this deployment " +
	"no longer gives its workspaces")

// homesGiven says what homes a deployment gives its workspaces, in words.
func homesGiven(h *config.HomesConfig) string {
	if h == nil {
		return "none"
	}

	return h.Backend + " homes"
}

// homeKind is a home's backend, all an owner is told of it: its file system and region
// are the deployment's.
func homeKind(identity string) string {
	kind, _, _ := strings.Cut(identity, ":")

	return kind
}

// HomeIdentity is a home as a conversation's proof names it (#1037): its backend and where
// its control plane keeps owners' homes, for EFS the region and file system (where is the
// region, name the file system's id), and for CephFS the volume and its group (where is
// empty, name `<fs>/<group>`), as server.workspaces.homes names them (#1157). A CephFS home
// is not named by its cluster's fsid, which is the cluster's answer and not the config's.
// Named nowhere, it is its backend alone, which no configured home names, so a
// conversation recorded so is never resumed.
func HomeIdentity(backend, where, name string) string {
	switch {
	case backend == config.HomesEFS:
		return config.HomesEFS + ":" + where + "/" + name
	case backend == config.HomesCephFS && name != "":
		return config.HomesCephFS + ":" + name
	default:
		return backend
	}
}

// homesOf is the homes cfg gives, none for a controller with no workspaces
// configuration, which settles what is outstanding and starts nothing.
func homesOf(cfg *config.WorkspacesConfig) *config.HomesConfig {
	if cfg == nil {
		return nil
	}

	return cfg.Homes
}

// configuredHome is the home the deployment gives its workspaces now, empty for none.
func configuredHome(h *config.HomesConfig) string {
	switch {
	case h == nil:
		return ""
	case h.Backend == config.HomesEFS && h.EFS != nil:
		return HomeIdentity(h.Backend, h.EFS.Region, h.EFS.FileSystemID)
	case h.Backend == config.HomesCephFS && h.CephFS != nil:
		return HomeIdentity(h.Backend, "", h.CephFS.FS+"/"+h.CephFS.Group)
	default:
		return HomeIdentity(h.Backend, "", "")
	}
}

// ResumeWire is the oldest node wire a create resuming a conversation is started on: its
// agent is told to resume it from VersionHomes, and its checkout cloned on the branch the
// conversation was on from VersionWorkspaceClone, without which it would resume beside
// nothing of its repository.
const ResumeWire = max(nodeapi.VersionHomes, nodeapi.VersionWorkspaceClone)

// buildWithinRefusals refuses a build's egress that names a network every workspace is refused
// (#1320), so a declaration hears at its admission and its launch what its node would refuse it at
// every connect (#1454): at every level a prefix the deny list or an internal range overlaps, since
// a limited ceiling's list may allow a network either carves out of. A name resolves on the node,
// beyond what this sees, and so do the networks its host is on; the node refuses what it resolves
// into.
func buildWithinRefusals(egress []string, deny []string) error {
	denied := make([]netip.Prefix, 0, len(deny))

	for _, raw := range deny {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return fmt.Errorf("server.workspaces.network.egress.deny's %q is not a network", raw)
		}

		denied = append(denied, p)
	}

	refused, err := workspacenet.RefusedRanges(nil, denied)
	if err != nil {
		return err
	}

	for _, raw := range egress {
		e, err := config.ParseEgressEntry(raw)
		if err != nil || !e.Prefix.IsValid() {
			continue
		}

		for _, r := range refused {
			if r.Overlaps(e.Prefix) {
				return fmt.Errorf("%s overlaps %s, which every workspace is refused", e.Prefix, r)
			}
		}
	}

	return nil
}

// deniedOf is cfg's server.workspaces.network.egress.deny, none for a configuration with no
// network.
func deniedOf(cfg *config.WorkspacesConfig) []string {
	if cfg == nil || cfg.Network == nil {
		return nil
	}

	return cfg.Network.Deny
}

// denied is server.workspaces.network.egress.deny, none for a controller with no network.
func (c *Requests) denied() []string {
	if c.cfg == nil || c.cfg.Network == nil {
		return nil
	}

	return c.cfg.Network.Deny
}

// resumeWire is the oldest node wire a create may be placed on for what it resumes:
// nothing beyond the usual for a create that resumes no conversation.
func resumeWire(resume string) int {
	if resume == "" {
		return 0
	}

	return ResumeWire
}

// ErrResumeNeedsRef is a create that resumes a conversation whose workspace's guest
// claimed no branch, naming no ref of its own.
var ErrResumeNeedsRef = errors.New("no checkout branch was recorded for the conversation's workspace")

// resumeFrom fills req's repository, organisation and ref from the newest of the
// asker's workspaces that held req.Resume (#1037). Only the asker's, by GitHub's id for
// them: another person's conversation is one none of theirs held. A conversation is
// keyed by the checkout's path, which is its repository's, so it resumes only there; the
// branch is its guest's claim, used only where the asker names no ref.
func (c *Requests) resumeFrom(ctx context.Context, req *CreateRequest) error {
	if err := workspace.CheckConversation(req.Resume); err != nil {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	if req.OwnerID <= 0 {
		return fmt.Errorf("%w: a conversation is resumed only by the person whose it is, and this create "+
			"names nobody by GitHub's id", alloc.ErrWorkspaceRefused)
	}

	latest, kept, err := c.alloc.ConversationHolders(ctx, req.OwnerID, req.Resume)
	if err != nil {
		return err
	}

	if latest == nil {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrConversationUnknown)
	}

	// THE NEWEST HOLDER MAY STILL RUN AN AGENT ON IT: refused before GitHub is asked.
	if latest.HoldsConversation() {
		return fmt.Errorf("%w: %w: workspace %s (%s) is %s; remove it first", alloc.ErrWorkspaceRefused,
			alloc.ErrConversationHeld, latest.Name, latest.ID, latest.State)
	}

	// THE NEWEST THAT PROVED IT KEPT THE CONVERSATION IN THE HOME decides: one that never
	// did (a resume ended before its start, or a workspace with no home, whose turns were
	// on its own disk and ended with it) leaves the home's conversation as the one before
	// it kept it, which is what an agent resumes. And only while the deployment's homes
	// are that backend still: another backend's home is another home.
	switch {
	case kept == nil:
		return fmt.Errorf("%w: %w (workspace %s)", alloc.ErrWorkspaceRefused, ErrConversationNotKept, latest.Name)
	case configuredHome(homesOf(c.cfg)) != kept.ConversationHome:
		return fmt.Errorf("%w: %w (it is kept in a %s home, and this deployment gives its workspaces %s)",
			alloc.ErrWorkspaceRefused, ErrConversationElsewhere, homeKind(kept.ConversationHome),
			homesGiven(homesOf(c.cfg)))
	}

	// THE HOME MAY LACK ITS LATEST TURNS (#1316): a holder stopped without its home settled,
	// the newest or the one that kept it (a newest that never ran its agent asked nothing of
	// its guest when it stopped), is resumed only on its owner's word.
	for _, holder := range []*workspace.Workspace{latest, kept} {
		if holder.HomeUnsettled != "" && !req.AcceptUnsettled {
			return fmt.Errorf("%w: %w (workspace %s: %s); resume it accepting what your home holds "+
				"(--accept-unsettled, or accept_unsettled) to go on from there", alloc.ErrWorkspaceRefused,
				ErrConversationUnsettled,
				holder.Name, workspace.DescribeHomeUnsettled(holder.HomeUnsettled))
		}
	}

	newest := kept
	req.resumeHome = kept.ConversationHome

	req.resumedRepository, req.resumedOrganisation = newest.RepositoryID, newest.OrganisationID

	switch {
	case req.Repository == "":
		req.Repository = newest.Repository
	case !strings.EqualFold(req.Repository, newest.Repository):
		return fmt.Errorf("%w: the conversation was held in %s, and a conversation resumes only in its own "+
			"repository's checkout", alloc.ErrWorkspaceRefused, newest.Repository)
	}

	if req.Organisation == "" {
		req.Organisation = newest.Organisation
	}

	// THE BRANCH THE CONVERSATION WAS LAST ON is its newest holder's own claim, and only
	// that: one that claimed none (a detached checkout, a read that did not answer, a resume
	// ended before it ran) may have moved it, so an older holder's claim is never taken for
	// it, and the person names the ref.
	if req.Ref == "" {
		if latest.CheckoutBranch == "" {
			return fmt.Errorf("%w: %w (workspace %s); give --ref to resume the conversation", alloc.ErrWorkspaceRefused,
				ErrResumeNeedsRef, latest.Name)
		}

		req.Ref = latest.CheckoutBranch
	}

	return nil
}

// configuredNetwork is server.workspaces.network as a workspace's: the most any
// workspace may reach, now.
func (c *Requests) configuredNetwork() (workspace.Network, error) {
	return configuredNetworkOf(c.cfg)
}

// omitAgentHosts are the coding agents whose hosts the configuration says billet does not
// add to a workspace's egress (#1230): none for a controller with no network configured.
func (c *Requests) omitAgentHosts() []config.ImageComponent {
	if c.cfg == nil || c.cfg.Network == nil {
		return nil
	}

	return c.cfg.Network.OmitAgentHosts
}

// goldenComponents are what golden carries, bounded by what this deployment accepts (#1446): a
// generation can hold no component outside images.accept, so one a capture's node named outside it
// is not believed and adds nothing, said once a golden. Within it, the capture's word stands: a
// capture can still name an accepted component its generation lacks. A record that does not read
// is the caller's could-not-tell.
func (c *Requests) goldenComponents(golden workspace.Golden) ([]config.ImageComponent, error) {
	components, _, err := golden.Components.Read()
	if err != nil {
		return nil, err
	}

	var kept, dropped []config.ImageComponent

	for _, component := range components {
		if slices.Contains(c.accepted, component) {
			kept = append(kept, component)
		} else {
			dropped = append(dropped, component)
		}
	}

	if len(dropped) > 0 {
		c.droppedMu.Lock()
		first := !c.dropped[golden.ID]

		if c.dropped == nil {
			c.dropped = map[string]bool{}
		}

		c.dropped[golden.ID] = true
		c.droppedMu.Unlock()

		if first {
			slog.Default().Warn("a golden's capture named image components this deployment does not accept, "+
				"which no generation of it can hold; their agents' hosts are not added", "golden", golden.ID,
				"components", dropped)
		}
	}

	return kept, nil
}

// knownComponents are the components a capture's node named, as this billet records them
// (#1230): nil, none recorded, for a node that named none or one that named any this billet
// does not know, since a list read past a name is not the list the node meant; the golden
// is recorded either way, and adds no agent's hosts.
func knownComponents(names *[]string) *[]config.ImageComponent {
	if names == nil {
		return nil
	}

	known := make([]config.ImageComponent, 0, len(*names))

	for _, n := range *names {
		if !config.IsImageComponent(n) {
			return nil
		}

		known = append(known, config.ImageComponent(n))
	}

	return &known
}

// configuredNetworkOf is cfg's network as a workspace's. A controller with no
// configuration only settles what is outstanding, and starts nothing.
func configuredNetworkOf(cfg *config.WorkspacesConfig) (workspace.Network, error) {
	if cfg == nil {
		return workspace.Network{}, ErrNotConfigured
	}

	if cfg.Network == nil || cfg.Network.Egress == nil {
		return workspace.Network{}, errors.New("server.workspaces.network names no egress list, and a " +
			"workspace's egress is always one")
	}

	return workspace.Configured(cfg.Network), nil
}

// withinConfigured refuses a recorded network wider than the configured one is now: a
// narrowed configuration reaches every VMM started after it, a fork's included, never
// only the workspaces created after it.
func (c *Requests) withinConfigured(raw string) (workspace.Network, error) {
	recorded, err := workspace.ParseNetwork(raw)
	if err != nil {
		return workspace.Network{}, err
	}

	configured, err := c.configuredNetwork()
	if err != nil {
		return workspace.Network{}, err
	}

	if err := recorded.Within(configured); err != nil {
		return workspace.Network{}, fmt.Errorf("its recorded network is wider than server.workspaces.network now: "+
			"%w", err)
	}

	return recorded, nil
}

// startNetwork is the network a start of ws applies, or the refusal that ends it (refused),
// or an error for a read that could not tell (err), which ends nothing: a golden that cannot
// be read, or whose record of its components does not read, among them. The workspace's own
// network, only while the configuration still allows it: one recorded with none (a row from
// before migration 91) is never started, its egress would be no list. And the hosts of every
// coding agent its golden carries (#1230), outside the configured ceiling, unless the
// operator omits them: added at every start from the golden's record, never recorded on the
// workspace, so omitting an agent reaches every VMM started after.
func (c *Controller) startNetwork(ctx context.Context, ws workspace.Workspace) (workspace.Network, error, error) {
	network, err := c.withinConfigured(ws.Network)
	if err != nil {
		return workspace.Network{}, err, nil
	}

	if ws.GoldenID == "" {
		return network, nil, nil
	}

	golden, err := c.alloc.Golden(ctx, ws.GoldenID)
	if err != nil {
		return workspace.Network{}, nil, err
	}

	components, err := c.goldenComponents(golden)
	if err != nil {
		return workspace.Network{}, nil, fmt.Errorf("what golden %s carries cannot be told: %w", golden.ID, err)
	}

	network, _, err = network.Effective(components, c.omitAgentHosts())
	if err != nil {
		return workspace.Network{}, err, nil
	}

	return network, nil, nil
}

// agentsFit refuses network as a workspace of golden's, before anything is charged, when its
// list and the hosts of the coding agents golden carries come to more than a node applies
// (#1230): only a list an earlier billet recorded past config.MaxWorkspaceEgressEntries can,
// and such a create or fork is refused rather than ended at its start. A golden whose record
// of its components does not read is could-not-tell, and refuses as that.
func (c *Requests) agentsFit(network workspace.Network, golden workspace.Golden) error {
	components, err := c.goldenComponents(golden)
	if err != nil {
		return fmt.Errorf("what golden %s carries cannot be told: %w", golden.ID, err)
	}

	if _, _, err := network.Effective(components, c.omitAgentHosts()); err != nil {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	return nil
}

// checkRequested refuses a network a request names that a node could not apply or the
// configured one does not cover, before anything else is asked; nil names none and is
// refused only when nothing is configured, which refuses every workspace.
func (c *Requests) checkRequested(requested *workspace.Network) error {
	return checkWithin(c.cfg, requested)
}

// checkWithin is checkRequested against cfg.
func checkWithin(cfg *config.WorkspacesConfig, requested *workspace.Network) error {
	configured, err := configuredNetworkOf(cfg)
	if err != nil {
		return err
	}

	if requested == nil {
		return nil
	}

	if err := requested.Check(); err != nil {
		return err
	}

	return requested.Within(configured)
}

// ErrGoldenNetworkWider is a create taking its golden's default network once the
// configured one no longer covers it: a narrowed configuration reaches every workspace
// created after it, and a default is never narrowed in silence.
var ErrGoldenNetworkWider = errors.New("the golden's default network is wider than server.workspaces.network now")

// resolveNetwork is the network a workspace is recorded with (#1013): the request's,
// checked by checkRequested, which replaces the golden's whole; else the golden's
// default, held to the configured one as it is now; else the configured one.
func (c *Requests) resolveNetwork(requested *workspace.Network, golden workspace.Golden) (workspace.Network, error) {
	if requested != nil {
		return *requested, nil
	}

	configured, err := c.configuredNetwork()
	if err != nil {
		return workspace.Network{}, err
	}

	if golden.Network == "" {
		return configured, nil
	}

	// THE LEDGER WROTE IT, so one that does not read is the ledger's fault, and taking the
	// configured network instead would start the workspace on a network nobody chose.
	declared, err := workspace.ParseNetwork(golden.Network)
	if err != nil {
		return workspace.Network{}, fmt.Errorf("golden %s's default network: %w", golden.ID, err)
	}

	// A DEFAULT AN EARLIER BILLET RECORDED PAST A WORKSPACE'S BOUND reads, and is never a new
	// workspace's list: room is kept in that for its coding agents' hosts (#1230).
	if err := declared.Check(); err != nil {
		return workspace.Network{}, fmt.Errorf("%w: golden %s's default network, recorded by an earlier billet: %w; "+
			"build the golden again", alloc.ErrWorkspaceRefused, golden.ID, err)
	}

	if err := declared.Within(configured); err != nil {
		return workspace.Network{}, fmt.Errorf("%w: golden %s: %w; an operator rebuilds it with a network within "+
			"server.workspaces.network", ErrGoldenNetworkWider, golden.ID, err)
	}

	return declared, nil
}

// ErrNoGolden is a create that names no golden, of a repository with none
// published.
var ErrNoGolden = errors.New("workspacectl: no golden of the repository is published")

// ErrNotAsked marks an admission refused because GitHub, through the workspaces App, did not answer
// what it was asked: its own definite answer (a ref or a file it refuses, a repository the App
// does not reach) or anything else, a local failure to ask it among them. AdmissionWaits says
// which.
var ErrNotAsked = errors.New("workspacectl: read through the workspaces App")

// definiteAnswers are GitHub's answers an admission is refused on for good.
var definiteAnswers = []error{github.ErrFileRefused, github.ErrRefNotFound, github.ErrRefRefused,
	github.ErrNotCovered, github.ErrOutsideTarget, github.ErrNoWriteAccess}

// AdmissionWaits says an admission's error is one to ask again rather than record as a refusal:
// GitHub's could-not-tell, a rename between two reads, or a failure to ask GitHub that is not one
// of its definite answers (a key file unreadable while it is replaced, say). GitHub's own 4xx
// answers are definite (a suspended installation's 403, a repository blocked, 451), but its 401,
// which a credential not yet in place answers. Could-not-tell is never recorded as no.
func AdmissionWaits(err error) bool {
	if err == nil {
		return false
	}

	if github.Undecided(err) || errors.Is(err, ErrReadElsewhere) {
		return true
	}

	if !errors.Is(err, ErrNotAsked) {
		return false
	}

	if answer, ok := errors.AsType[*github.APIError](err); ok && answer.Status >= 400 && answer.Status < 500 &&
		answer.Status != http.StatusUnauthorized {
		return false
	}

	for _, definite := range definiteAnswers {
		if errors.Is(err, definite) {
			return false
		}
	}

	return true
}

// ErrReadElsewhere is a declaration read from another repository than the one named by id, a
// rename between the two reads: refused, and answered again by asking again.
var ErrReadElsewhere = errors.New("workspacectl: the declaration was read from another repository")

// ErrNotTheOwner is a create whose owner's login GitHub resolves to somebody other
// than the person who asked.
var ErrNotTheOwner = errors.New("workspacectl: the owner's login names another GitHub user than the one asking")

// Create records a workspace from a published golden, its first compute placed and
// charged. The reconciler starts it.
func (c *Requests) Create(ctx context.Context, req CreateRequest) (workspace.Workspace, error) {
	if c.cfg == nil {
		return workspace.Workspace{}, ErrNotConfigured
	}

	if c.access == nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	// A RESUMED CONVERSATION'S REPOSITORY AND REF FIRST, from the ledger alone, so what
	// is proved below is the repository the conversation is resumed in.
	if req.Resume != "" {
		if err := c.resumeFrom(ctx, &req); err != nil {
			return workspace.Workspace{}, err
		}
	}

	// THE SHAPE FIRST, so a request GitHub could not name is refused before GitHub is
	// asked about it, and so is a network the configuration does not allow.
	if err := workspace.CheckOwner(req.Owner, req.Organisation, req.Repository); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	// THE GUEST'S GRAMMAR, the one rule a ref is held to here, on the wire and in the guest.
	if err := guestclone.CheckRef(req.Ref); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	if err := c.checkRequested(req.Network); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	// BEFORE THE LEDGER IS TOUCHED, because a proof asks GitHub and a write
	// transaction holds the single writer slot; and every refusal, could-not-tell
	// included, records nothing.
	proved, err := c.access.ProveNewOwner(ctx, req.Owner, req.Organisation, req.Repository)
	if err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w: %s may not be given a workspace of %s: %w",
			alloc.ErrWorkspaceRefused, ErrNotProved, req.Owner, req.Repository, err)
	}

	if req.OwnerID > 0 && proved.User != req.OwnerID {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNotTheOwner)
	}

	// A RESUMED CONVERSATION'S REPOSITORY IS THE ONE IT WAS HELD IN, by GitHub's ids, not
	// only its name: a repository renamed and its name given to another has another
	// checkout's history.
	if req.Resume != "" && (proved.Repository != req.resumedRepository ||
		proved.Organisation != req.resumedOrganisation) {
		return workspace.Workspace{}, fmt.Errorf("%w: %s is not the repository the conversation was held in, "+
			"by GitHub's ids", alloc.ErrWorkspaceRefused, req.Repository)
	}

	// A GOLDEN NAMED IS ITS OWN SIZE: a size beside it says nothing it does not (#519).
	if req.GoldenID != "" && req.Size != "" {
		return workspace.Workspace{}, fmt.Errorf("%w: a create names a golden or a size, not both",
			alloc.ErrWorkspaceRefused)
	}

	// THE GOLDEN IS CHOSEN, OR THE ONE NAMED IS READ, ONLY ONCE THE OWNER IS PROVED,
	// and only among the proved repository's: what goldens another repository has
	// is told to nobody, whatever id a request names.
	var golden workspace.Golden
	if req.GoldenID == "" {
		golden, err = c.newestGoldenIn(ctx, req.Repository, proved.Repository, sizeWant{Name: req.Size})
	} else {
		golden, err = c.ownGolden(ctx, req.GoldenID, req.Repository, proved.Repository)
	}

	if err != nil {
		return workspace.Workspace{}, err
	}

	req.GoldenID = golden.ID

	// THE GOLDEN'S DEFAULT ONLY ONCE THE GOLDEN IS KNOWN, which is only once the owner is
	// proved; a request's own network was refused above, before GitHub was asked. A default
	// the configuration no longer covers is a refusal; one the ledger cannot read is
	// could-not-tell, the ledger's fault, and refuses as that.
	network, err := c.resolveNetwork(req.Network, golden)
	if errors.Is(err, ErrGoldenNetworkWider) {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	if err != nil {
		return workspace.Workspace{}, err
	}

	if err := c.agentsFit(network, golden); err != nil {
		return workspace.Workspace{}, err
	}

	ws, _, err := c.alloc.CreateWorkspace(ctx, alloc.CreateRequest{
		Owner: req.Owner, Organisation: req.Organisation, OwnerID: proved.User, OrganisationID: proved.Organisation,
		Repository: req.Repository, RepositoryID: proved.Repository, Name: req.Name, GoldenID: req.GoldenID,
		CreatedBy: req.By, MaxPerOwner: c.cfg.MaxPerOwner, Network: network, Ref: req.Ref,
		Conversation: req.Resume, ConversationResumed: req.Resume != "",
		MinWire:    resumeWire(req.Resume),
		ResumeHome: req.resumeHome,
		BaseImage:  c.cfg.BaseImage,
		Task:       req.Task,
		Asked:      req.Asked,
		Host:       req.Host,
	})

	return ws, err
}

// Fork records a fork of a running workspace for the same owner, on branch (empty
// is billet/<name>).
func (c *Requests) Fork(ctx context.Context, sourceID, name, branch, by string) (workspace.Workspace, error) {
	if c.cfg == nil {
		return workspace.Workspace{}, ErrNotConfigured
	}

	if c.access == nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	source, err := c.alloc.Workspace(ctx, sourceID)
	if err != nil {
		return workspace.Workspace{}, err
	}

	// ITS BRANCH BY THE GRAMMAR ITS GUEST HOLDS IT TO (#1150), refused before anything is
	// recorded: one the guest would refuse would leave a fork asked for ever.
	effective := branch
	if effective == "" {
		effective = "billet/" + name
	}

	if err := guestclone.CheckBranch(effective); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	// A FORK REACHES WHAT ITS SOURCE DOES, and only while the configuration still allows
	// it, with its golden's coding agents' hosts: refused before GitHub is asked. ITS LIST IS
	// ADMITTED NOW, so it keeps room for those hosts (#1230): a source an earlier billet
	// recorded past a workspace's bound is not forked, whatever is omitted, since an omission
	// lifted before the fork starts would end it.
	network, err := c.withinConfigured(source.Network)
	if err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: a fork of %s: %w", alloc.ErrWorkspaceRefused, source.ID, err)
	}

	if err := network.Check(); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: a fork of %s, whose network an earlier billet recorded: %w",
			alloc.ErrWorkspaceRefused, source.ID, err)
	}

	if source.GoldenID != "" {
		golden, err := c.alloc.Golden(ctx, source.GoldenID)
		if err != nil {
			return workspace.Workspace{}, err
		}

		if err := c.agentsFit(network, golden); err != nil {
			return workspace.Workspace{}, fmt.Errorf("a fork of %s: %w", source.ID, err)
		}
	}

	proved := alloc.ProvedOwner{User: source.OwnerID, Organisation: source.OrganisationID,
		Repository: source.RepositoryID}

	if proved.User <= 0 || proved.Organisation <= 0 || proved.Repository <= 0 {
		return workspace.Workspace{}, fmt.Errorf("%w: workspace %s's owner was never recorded by GitHub's ids, so "+
			"nothing can prove they may still write to %s", alloc.ErrWorkspaceRefused, source.ID, source.Repository)
	}

	// A FORK IS A NEW WORKSPACE, so its owner is proved again, by the ids the
	// source recorded; the fork's transaction refuses a source that is not theirs.
	if err := c.access.ProveOwner(ctx, source.Repository, proved); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w: %s may not be given a fork of %s: %w",
			alloc.ErrWorkspaceRefused, ErrNotProved, source.Owner, source.ID, err)
	}

	ws, _, _, err := c.alloc.ForkWorkspace(ctx, sourceID, name, branch, by, c.cfg.MaxPerOwner, proved)

	return ws, err
}

// BaseImage is the image whose base golden a repository without one of its own starts from
// (server.workspaces.base_image), empty for none.
func (c *Requests) BaseImage() string {
	if c.cfg == nil {
		return ""
	}

	return c.cfg.BaseImage
}

// newestGolden is the golden a create on repository starts from: the most recently
// published golden built for it, by GitHub's id for it; else, where server.workspaces names
// a base image, the most recently published base golden of that image (#1588), from which
// the workspace clones its repository and runs its setup; else none, refused naming how
// either is made.
func (c *Requests) newestGolden(ctx context.Context, repository string, repositoryID int64) (workspace.Golden, error) {
	return c.newestGoldenIn(ctx, repository, repositoryID, sizeWant{})
}

// newestGoldenIn is newestGolden of the size want asks for (#519), read now.
func (c *Requests) newestGoldenIn(ctx context.Context, repository string, repositoryID int64, want sizeWant,
) (workspace.Golden, error) {
	published, err := c.alloc.PublishedGoldens(ctx)
	if err != nil {
		return workspace.Golden{}, err
	}

	return c.newestGoldenAmong(published, repository, repositoryID, "", want)
}

// newestGoldenAmong is newestGoldenIn over published, one read of the ledger a caller may have
// decided other things from too, among the goldens of store alone, any store's where it is empty: a
// recovery's, whose checkout is in one store (#1688).
func (c *Requests) newestGoldenAmong(published []workspace.Golden, repository string, repositoryID int64,
	store string, want sizeWant,
) (workspace.Golden, error) {
	var err error

	// base is the base golden a create or a recovery may take: of a kept shape, the newest of that
	// shape (#519), else the newest; anyBase the newest whatever its shape, which a refusal names.
	var (
		own           ownGoldens
		base, anyBase newestOf
	)

	for i := range published {
		g := &published[i]
		if store != "" && g.StoreID != store {
			continue
		}

		switch {
		case g.Kind == workspace.GoldenRepository && g.RepositoryID == repositoryID &&
			strings.EqualFold(g.Scope, repository):
			err = own.offer(g)
		// A BASE GOLDEN CARRYING A REPOSITORY'S ID is none, as the allocator holds a create to: one
		// so recorded is never chosen over a base golden that may be used.
		case g.Kind == workspace.GoldenBase && c.cfg.BaseImage != "" && g.Image == c.cfg.BaseImage &&
			g.Scope == workspace.BaseScope(g.Image) && g.RepositoryID == 0:
			err = anyBase.offer(g)
			if err == nil && (!want.Kept || want.VCPU <= 0 || (g.VCPU == want.VCPU && g.Memory == want.Memory)) {
				err = base.offer(g)
			}
		}

		if err != nil {
			return workspace.Golden{}, err
		}
	}

	// THE SIZE WANTED OF THE REPOSITORY'S OWN (#519), or, where it has none, the base, which is
	// no size's: a size named is refused there as one no golden is published of.
	chosen, err := own.choose(repository, want)
	if err != nil {
		return workspace.Golden{}, err
	}

	switch {
	case chosen != nil:
		return *chosen, nil
	case want.Kept && want.VCPU > 0 && base.golden != nil:
		// A KEPT SHAPE A BASE GOLDEN IS, where the repository has none of it here (#519).
		return *base.golden, nil
	case own.Newest() != nil && want.Kept:
		return workspace.Golden{}, fmt.Errorf("%w: %w: %w: no golden of %s of %d vCPU and %s, its workspace's size, "+
			"is published here", alloc.ErrWorkspaceRefused, ErrNoGolden, errShapeKept, repository, want.VCPU,
			want.Memory)
	case own.Newest() != nil:
		return workspace.Golden{}, fmt.Errorf("%w: %w: no golden of %s of the size its workspace has is published",
			alloc.ErrWorkspaceRefused, ErrNoGolden, repository)
	case want.Name != "":
		return workspace.Golden{}, fmt.Errorf("%w: %w: %w: %s has no golden of its own, so none of size %q",
			alloc.ErrWorkspaceRefused, ErrNoGolden, alloc.ErrNoGoldenOfSize, repository, want.Name)
	case want.Kept && want.VCPU > 0 && anyBase.golden != nil:
		// A SHAPE KEPT IS NEVER CHANGED BY THE BASE (#519): a workspace of a size its repository
		// declared is recovered at that size or not at all.
		return workspace.Golden{}, fmt.Errorf("%w: %w: %w: no golden of %s of %d vCPU and %s, its workspace's size, "+
			"is published here, and the base golden is %d vCPU and %s", alloc.ErrWorkspaceRefused, ErrNoGolden,
			errShapeKept, repository, want.VCPU, want.Memory, anyBase.golden.VCPU, anyBase.golden.Memory)
	case base.golden != nil:
		return *base.golden, nil
	case c.cfg.BaseImage == "":
		return workspace.Golden{}, fmt.Errorf("%w: %w: %s; an operator builds one (billet workspaces goldens build "+
			"--scope %s), or a base golden every repository without one starts from (billet workspaces goldens "+
			"build --base, and server.workspaces.base_image); a writer of it may ask for one (billet ws golden "+
			"request %s)", alloc.ErrWorkspaceRefused, ErrNoGolden, repository, repository, repository)
	default:
		return workspace.Golden{}, fmt.Errorf("%w: %w: %s, and no base golden of %s is published; an operator "+
			"builds it (billet workspaces goldens build --base --image %s)", alloc.ErrWorkspaceRefused, ErrNoGolden,
			repository, c.cfg.BaseImage, c.cfg.BaseImage)
	}
}

// NewerGolden is ws's repository's newest golden of its own when ws was not restored from it
// (#1588), with whether ws was restored from the deployment's base golden; nil when ws's golden
// is its repository's newest, or its repository has none. A fork is its source's copy and
// says what its source would.
func (c *Requests) NewerGolden(ctx context.Context, ws workspace.Workspace) (*workspace.Golden, bool, error) {
	if ws.GoldenID == "" || ws.RepositoryID <= 0 {
		return nil, false, nil
	}

	from, err := c.alloc.Golden(ctx, ws.GoldenID)
	if err != nil {
		return nil, false, err
	}

	published, err := c.alloc.PublishedGoldens(ctx)
	if err != nil {
		return nil, false, err
	}

	var own ownGoldens

	for i := range published {
		g := &published[i]
		if g.Kind == workspace.GoldenRepository && g.RepositoryID == ws.RepositoryID &&
			strings.EqualFold(g.Scope, ws.Repository) {
			if err := own.offer(g); err != nil {
				return nil, false, err
			}
		}
	}

	// OF THE WORKSPACE'S OWN SIZE where its golden recorded sizes or its repository declares them
	// (#519), a base golden's shape among them: another size is no newer version of what it runs.
	want := lineageOf(from)

	newer, err := own.choose(ws.Repository, want)
	if err != nil || newer == nil || newer.ID == ws.GoldenID {
		return nil, false, err
	}

	// A GOLDEN NEWER THAN THE NEWEST IS NOT OLDER: one published after it, retired since,
	// is still what the workspace was restored from and the newest it could have been.
	if from.Kind == workspace.GoldenRepository && from.PublishedAt >= newer.PublishedAt {
		return nil, false, nil
	}

	return newer, from.Kind == workspace.GoldenBase, nil
}

// newestOf keeps the most recently published of the goldens it is offered.
type newestOf struct {
	golden *workspace.Golden
	at     time.Time
}

// offer keeps g when it was published after the one kept. THE LEDGER WROTE ITS TIME, so one
// that does not read is the ledger's fault: skipping it could choose an older golden or say
// there is none.
func (n *newestOf) offer(g *workspace.Golden) error {
	when, err := time.Parse(time.RFC3339Nano, g.PublishedAt)
	if err != nil {
		return fmt.Errorf("workspacectl: golden %s's publication time %q: %w", g.ID, g.PublishedAt, err)
	}

	if n.golden == nil || when.After(n.at) {
		n.golden, n.at = g, when
	}

	return nil
}

// ownGolden reads a golden a request names, answering it only when it is a published
// golden of repository, by GitHub's id for it. One that does not exist, is another
// repository's, or is not published is refused in the same words, which name nothing
// of it.
func (c *Requests) ownGolden(ctx context.Context, id, repository string, repositoryID int64) (workspace.Golden, error) {
	g, err := c.alloc.Golden(ctx, id)
	switch {
	case errors.Is(err, alloc.ErrGoldenNotFound):
	case err != nil:
		return workspace.Golden{}, err
	case g.RepositoryID == repositoryID && strings.EqualFold(g.Scope, repository) &&
		g.State == workspace.GoldenPublished:
		return g, nil
	}

	return workspace.Golden{}, fmt.Errorf("%w: %w: golden %s is not a published golden of %s",
		alloc.ErrWorkspaceRefused, ErrNoGolden, id, repository)
}

// Request records an explicit request that names a workspace.
func (c *Requests) Request(ctx context.Context, id string, req workspace.Request, by string) error {
	return c.alloc.RequestWorkspace(ctx, id, req, by)
}

// Suspend records a suspend, asking, when endHolders, that the processes holding its owner's home
// be ended rather than the suspension refused for them (#514 (d)).
func (c *Requests) Suspend(ctx context.Context, id, by string, endHolders bool) error {
	return c.alloc.RequestSuspend(ctx, id, by, endHolders)
}

// Remove records a removal, guarded when it is its owner's without discard (#1039): the
// controller carries a guarded one out only once its guest, every write to its checkout
// held, reports the checkout saved.
func (c *Requests) Remove(ctx context.Context, id, by string, guarded bool) error {
	return c.alloc.RequestRemoval(ctx, id, by, guarded)
}

// RemoveOn is Remove fenced on compute (#1426): refused with alloc.ErrWorkspaceMoved unless the
// workspace still runs on it as the removal is recorded.
func (c *Requests) RemoveOn(ctx context.Context, id, compute, by string, guarded bool) error {
	return c.alloc.RequestRemovalOn(ctx, id, compute, by, guarded)
}

// SuspendOn is a suspend fenced on compute, as RemoveOn is (#1426).
func (c *Requests) SuspendOn(ctx context.Context, id, compute, by string) error {
	return c.alloc.RequestSuspendOn(ctx, id, compute, by, false)
}

// Resume records a resume of a suspended workspace once its owner is proved, by the
// ids it recorded, still able to write: a resume mints the guest a fresh repository
// token, so it grants access again, as a create does (#517). A workspace from
// before the ids were recorded cannot be proved, and an operator resumes it.
func (c *Requests) Resume(ctx context.Context, id, by string) error {
	if c.cfg == nil {
		return ErrNotConfigured
	}

	if c.access == nil {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	ws, err := c.alloc.Workspace(ctx, id)
	if err != nil {
		return err
	}

	if err := c.ProveOwner(ctx, ws, "resume"); err != nil {
		return err
	}

	return c.alloc.RequestWorkspace(ctx, id, workspace.RequestResume, by)
}

// Recover records its owner's recovery of a workspace that needs recovery (#1688, ADR-017's
// fallback) once its owner is proved, by the ids it recorded, still able to write: a recovery
// starts it again, minting its guest a fresh repository token, as a resume does. A workspace from
// before the ids were recorded cannot be proved, and an operator recovers it, from the base golden
// alone, since none of its repository's can be told its own.
func (c *Requests) Recover(ctx context.Context, id, by string) error {
	if c.cfg == nil {
		return ErrNotConfigured
	}

	ws, err := c.alloc.Workspace(ctx, id)
	if err != nil {
		return err
	}

	if err := c.ProveOwner(ctx, ws, "recover"); err != nil {
		return err
	}

	return c.alloc.RequestRecover(ctx, id, by)
}

// ProveOwner proves ws's owner, by the ids it recorded, still able to write to its
// repository, before what is done to it: a resume, or a terminal in it (#511), which
// is write access to its checkout. Nothing proves an owner whose ids were never
// recorded, or a control plane with no workspaces App to ask; ErrNotProved is GitHub's
// refusal, and any other error could-not-tell.
func (c *Requests) ProveOwner(ctx context.Context, ws workspace.Workspace, what string) error {
	if c.access == nil {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	proved := alloc.ProvedOwner{User: ws.OwnerID, Organisation: ws.OrganisationID, Repository: ws.RepositoryID}
	if proved.User <= 0 || proved.Organisation <= 0 || proved.Repository <= 0 {
		return fmt.Errorf("%w: workspace %s's owner was never recorded by GitHub's ids; an operator may %s it",
			alloc.ErrWorkspaceRefused, ws.ID, what)
	}

	if err := c.access.ProveOwner(ctx, ws.Repository, proved); err != nil {
		return fmt.Errorf("%w: %w: %s may not %s %s: %w", alloc.ErrWorkspaceRefused, ErrNotProved, ws.Owner, what,
			ws.ID, err)
	}

	return nil
}

// ResolveGrantee names login, a person ws's owner shares it with, by GitHub's id, read
// through the workspaces App serving ws's repository (#1322). Nothing names a grantee
// for a control plane with no App to ask; an error that is not ErrNotProved is
// could-not-tell.
func (c *Requests) ResolveGrantee(ctx context.Context, ws workspace.Workspace, login string) (int64, error) {
	grantees, ok := c.access.(GranteeAccess)
	if c.access == nil || !ok {
		return 0, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	id, err := grantees.ResolveGrantee(ctx, ws.Repository, login)
	if err != nil {
		return 0, fmt.Errorf("%w: %w: %s could not be named: %w", alloc.ErrWorkspaceRefused, ErrNotProved, login, err)
	}

	return id, nil
}

// ProveGrantee proves person, a GitHub id ws is shared with, still able to read ws's
// repository, or to write it when write: by ws's recorded ids, as its owner is proved
// (#1322). ErrNotProved is GitHub's refusal, and any other error could-not-tell.
func (c *Requests) ProveGrantee(ctx context.Context, ws workspace.Workspace, person int64, write bool) error {
	grantees, ok := c.access.(GranteeAccess)
	if c.access == nil || !ok {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	who := alloc.ProvedOwner{User: person, Organisation: ws.OrganisationID, Repository: ws.RepositoryID}
	if who.User <= 0 || who.Organisation <= 0 || who.Repository <= 0 {
		return fmt.Errorf("%w: workspace %s's repository was never recorded by GitHub's ids, so nobody it is "+
			"shared with can be proved", alloc.ErrWorkspaceRefused, ws.ID)
	}

	var err error
	if write {
		err = grantees.ProveGranteeWriter(ctx, ws.Repository, who)
	} else {
		err = grantees.ProveReader(ctx, ws.Repository, who)
	}

	if err != nil {
		return fmt.Errorf("%w: %w: GitHub user %d's access to %s: %w", alloc.ErrWorkspaceRefused, ErrNotProved, person,
			ws.Repository, err)
	}

	return nil
}

// Configured says this control plane runs workspaces.
func (c *Requests) Configured() bool { return c.cfg != nil }

// BuildGolden records a golden build of an allowed image within the configured
// shape, its builder placed and charged; the reconciler builds it. It is AdmitGoldenBuild
// and then the ledger's record of what it admitted, exactly what the operator's command
// does with the ledger opened between the two, so the harnesses build a golden as it does.
func (c *Requests) BuildGolden(ctx context.Context, req alloc.GoldenBuildRequest, read DeclarationRead) (
	workspace.Golden, error,
) {
	admitted, err := AdmitGoldenBuild(ctx, c.cfg, c.access, req, read)
	if err != nil {
		return workspace.Golden{}, err
	}

	g, _, err := c.alloc.RequestGoldenBuild(ctx, admitted)

	return g, err
}

// AdmitBaseGolden is everything a base golden's build is held to before the ledger records
// it (#1588): an image server.workspaces names, a shape within it, and a default network it
// covers, as a repository's golden is, and nothing of any repository's, so GitHub is not
// asked. It answers the request as a base golden's, its scope its image's.
func AdmitBaseGolden(cfg *config.WorkspacesConfig, req alloc.GoldenBuildRequest) (alloc.GoldenBuildRequest, error) {
	if cfg == nil {
		return alloc.GoldenBuildRequest{}, ErrNotConfigured
	}

	if req.Scope != "" || req.RepositoryID != 0 || req.Application != "" || req.ApplicationCommit != "" ||
		req.ApplicationDigest != "" {
		return alloc.GoldenBuildRequest{}, fmt.Errorf("%w: a base golden names no repository and reads no "+
			"declaration", alloc.ErrWorkspaceRefused)
	}

	if strings.TrimSpace(req.RequestedBy) == "" {
		return alloc.GoldenBuildRequest{}, fmt.Errorf("%w: a golden build names who asked for it",
			alloc.ErrWorkspaceRefused)
	}

	if !cfg.AllowsGoldenImage(req.Image) {
		return alloc.GoldenBuildRequest{}, fmt.Errorf("%w: image %q is not in server.workspaces.golden_images",
			alloc.ErrWorkspaceRefused, req.Image)
	}

	if err := cfg.FitsGoldenShape(req.VCPU, req.Memory); err != nil {
		return alloc.GoldenBuildRequest{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	if req.Network != nil {
		req.Network = &workspace.Network{Allow: slices.Clone(req.Network.Allow),
			PreviewPorts: slices.Clone(req.Network.PreviewPorts), Level: req.Network.Level,
			PackageManagers: req.Network.PackageManagers}
	}

	if err := checkWithin(cfg, req.Network); err != nil {
		return alloc.GoldenBuildRequest{}, fmt.Errorf("%w: the golden's default network: %w",
			alloc.ErrWorkspaceRefused, err)
	}

	req.Kind = workspace.GoldenBase

	return req, nil
}

// AdmitGoldenBuild is everything a golden build is held to before the ledger records it,
// and touches no ledger: an image server.workspaces names, a shape within it, a default
// network it covers (#1013), each refused before GitHub is asked; then the repository
// named by GitHub's id through access, which every workspace restored from it is compared
// with; then the repository's own declaration of its golden (#518), read at ref and held to
// every rule, unless read.Plain says the golden is its image alone, whose declaration is not
// read and which records no network but the request's (a ref is refused with it). It answers
// the request with that id, and the application its declaration describes, for
// alloc.RequestGoldenBuild to record. An operator's command admits before it opens the
// ledger, so a refused build opens nothing and a GitHub that is slow to answer holds no
// ledger.
//
// THE DECLARATION'S NETWORK IS THE GOLDEN'S DEFAULT unless the request names its own, which
// replaces it whole; either is held to server.workspaces.network, and so is the build's own
// egress. A repository without a declaration builds a golden of its image alone, as one
// always did; a ref names where a declaration is read, so a ref with none there is refused.
func AdmitGoldenBuild(ctx context.Context, cfg *config.WorkspacesConfig, access WriteAccess,
	req alloc.GoldenBuildRequest, read DeclarationRead,
) (alloc.GoldenBuildRequest, error) {
	admitted, err := admitGoldenBuilds(ctx, cfg, access, req, read, false)
	if err != nil {
		return alloc.GoldenBuildRequest{}, err
	}

	return admitted[0], nil
}

// AdmitGoldenBuilds is AdmitGoldenBuild of every size its repository declares (#519) where req names no
// shape (no vCPU and no memory) or read asks for every size: one admitted request a size, in the order
// declared, from one read of the declaration, so every size is built from the same commit. A repository
// that declares no sizes builds the shape req names, and is refused where it names none.
func AdmitGoldenBuilds(ctx context.Context, cfg *config.WorkspacesConfig, access WriteAccess,
	req alloc.GoldenBuildRequest, read DeclarationRead,
) ([]alloc.GoldenBuildRequest, error) {
	return admitGoldenBuilds(ctx, cfg, access, req, read, read.EverySize || (req.VCPU == 0 && req.Memory == 0))
}

// admitGoldenBuilds is AdmitGoldenBuild's body, every declared size where every is set.
func admitGoldenBuilds(ctx context.Context, cfg *config.WorkspacesConfig, access WriteAccess,
	req alloc.GoldenBuildRequest, read DeclarationRead, every bool,
) ([]alloc.GoldenBuildRequest, error) {
	if cfg == nil {
		return nil, ErrNotConfigured
	}

	if every && read.Plain {
		return nil, fmt.Errorf("%w: a plain build reads no declaration, so it names its vCPU and memory",
			alloc.ErrWorkspaceRefused)
	}

	// A PLAIN BUILD READS NO DECLARATION, so nothing names where one is read.
	if read.Plain && read.Ref != "" {
		return nil, fmt.Errorf("%w: a plain build reads no declaration, and a ref names "+
			"where one is read", alloc.ErrWorkspaceRefused)
	}

	// WHAT THE LEDGER WOULD REFUSE ANYWAY, refused here before GitHub is asked about it: a
	// repository's golden, of a repository GitHub could name, asked by somebody.
	if req.Kind != workspace.GoldenRepository {
		return nil, fmt.Errorf("%w: a workspace's golden is a repository's, not a %q golden",
			alloc.ErrWorkspaceRefused, req.Kind)
	}

	if err := config.CheckRepository(req.Scope); err != nil {
		return nil, fmt.Errorf("%w: the golden's scope: %w", alloc.ErrWorkspaceRefused, err)
	}

	if strings.TrimSpace(req.RequestedBy) == "" {
		return nil, fmt.Errorf("%w: a golden build names who asked for it",
			alloc.ErrWorkspaceRefused)
	}

	if !cfg.AllowsGoldenImage(req.Image) {
		return nil, fmt.Errorf("%w: image %q is not in server.workspaces.golden_images",
			alloc.ErrWorkspaceRefused, req.Image)
	}

	// EVERY SIZE IS HELD TO THE SHAPE ONCE IT IS READ, and a shape built where none is declared then
	// (sizedBuilds); a shape named for itself is held to it now.
	if !every && (req.VCPU != 0 || req.Memory != 0) {
		if err := cfg.FitsGoldenShape(req.VCPU, req.Memory); err != nil {
			return nil, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
		}
	}

	// THE NETWORK THE ADMISSION JUDGED IS THE ONE RECORDED: a copy of its own, so nothing the
	// caller still holds changes it between the two.
	if req.Network != nil {
		req.Network = &workspace.Network{Allow: slices.Clone(req.Network.Allow),
			PreviewPorts: slices.Clone(req.Network.PreviewPorts), Level: req.Network.Level,
			PackageManagers: req.Network.PackageManagers}
	}

	if err := checkWithin(cfg, req.Network); err != nil {
		return nil, fmt.Errorf("%w: the golden's default network: %w",
			alloc.ErrWorkspaceRefused, err)
	}

	// THE GOLDEN'S REPOSITORY BY ITS ID, read before the ledger is touched: every
	// workspace restored from it is compared with this, never with a name.
	if access == nil {
		return nil, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	id, err := access.ResolveRepository(ctx, req.Scope)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %s cannot be named by its id: %w",
			alloc.ErrWorkspaceRefused, ErrNotAsked, req.Scope, err)
	}

	req.RepositoryID = id

	// A PLAIN BUILD IS ITS IMAGE ALONE, on the operator's explicit word: its declaration is
	// not read, and it records no application and no default network but the request's.
	if read.Plain {
		req.Application, req.ApplicationCommit, req.ApplicationDigest, req.Rebuild, req.Sizes = "", "", "", "", ""

		return []alloc.GoldenBuildRequest{req}, nil
	}

	admitted, sizes, err := admitDeclaration(ctx, cfg, access, req, read.Ref)
	if err != nil {
		return nil, err
	}

	return sizedBuilds(cfg, admitted, sizes, every)
}

// sizedBuilds is the builds of admitted its declaration's sizes say (#519): with every, one for each
// size declared, in order; without, admitted itself, whose shape must be one of them where any are
// declared. Each size is held to the deployment's shape.
func sizedBuilds(cfg *config.WorkspacesConfig, admitted alloc.GoldenBuildRequest, sizes goldenspec.Sizes,
	every bool,
) ([]alloc.GoldenBuildRequest, error) {
	for _, z := range sizes {
		if err := cfg.FitsGoldenShape(z.VCPU, z.Memory); err != nil {
			return nil, fmt.Errorf("%w: %s's size %s: %w", alloc.ErrWorkspaceRefused, admitted.Scope, z.Name, err)
		}
	}

	switch {
	case every && len(sizes) == 0 && admitted.VCPU != 0:
		if err := cfg.FitsGoldenShape(admitted.VCPU, admitted.Memory); err != nil {
			return nil, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
		}

		return []alloc.GoldenBuildRequest{admitted}, nil
	case every && len(sizes) == 0:
		return nil, fmt.Errorf("%w: %s declares no sizes, so a build names its vCPU and memory",
			alloc.ErrWorkspaceRefused, admitted.Scope)
	case every:
		out := make([]alloc.GoldenBuildRequest, 0, len(sizes))
		for _, z := range sizes {
			one := admitted
			one.VCPU, one.Memory = z.VCPU, z.Memory
			out = append(out, one)
		}

		return out, nil
	case len(sizes) > 0:
		if _, ok := sizes.Shaped(admitted.VCPU, admitted.Memory); !ok {
			return nil, fmt.Errorf("%w: %s declares the sizes %s, and %d vCPU and %s is none of them",
				alloc.ErrWorkspaceRefused, admitted.Scope, sizeNames(sizes), admitted.VCPU, admitted.Memory)
		}
	}

	return []alloc.GoldenBuildRequest{admitted}, nil
}

// BuildOfSize is the one of builds, AdmitGoldenBuilds's every declared size, that is the size named
// (#519), by the sizes they were admitted with.
func BuildOfSize(builds []alloc.GoldenBuildRequest, name string) ([]alloc.GoldenBuildRequest, error) {
	if len(builds) == 0 || builds[0].Sizes == "" {
		return nil, fmt.Errorf("%w: the repository's .billet/golden.yaml declares no sizes, so none is named %q",
			alloc.ErrWorkspaceRefused, name)
	}

	sizes, err := goldenspec.DecodeSizes([]byte(builds[0].Sizes))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	z, ok := sizes.Named(name)
	if !ok {
		return nil, fmt.Errorf("%w: the repository declares the sizes %s, and none is named %q",
			alloc.ErrWorkspaceRefused, sizeNames(sizes), name)
	}

	for i := range builds {
		if builds[i].VCPU == z.VCPU && builds[i].Memory == z.Memory {
			return []alloc.GoldenBuildRequest{builds[i]}, nil
		}
	}

	return nil, fmt.Errorf("%w: size %s was declared and not admitted", alloc.ErrWorkspaceRefused, name)
}

// sizeNames is sizes' names, as a list is said.
func sizeNames(sizes goldenspec.Sizes) string {
	names := make([]string, 0, len(sizes))
	for _, z := range sizes {
		names = append(names, z.Name)
	}

	return strings.Join(names, ", ")
}

// DeclarationRead is how a golden build reads its repository's declaration (#518). The zero
// value reads it at the default branch.
type DeclarationRead struct {
	// Ref is the branch or the tag it is read at, the default branch when empty.
	Ref string
	// Plain builds the golden of its image alone, its declaration not read: an operator's
	// explicit choice, which a ref is refused with.
	Plain bool
	// EverySize builds every size the declaration declares (#519), the request's own shape only
	// where it declares none: an approval's, whatever shape it was asked with.
	EverySize bool
}

// admitDeclaration reads the repository's declaration at ref and holds it to the
// configuration: what the build may reach, and the default network it gives.
func admitDeclaration(ctx context.Context, cfg *config.WorkspacesConfig, access WriteAccess,
	req alloc.GoldenBuildRequest, ref string,
) (alloc.GoldenBuildRequest, goldenspec.Sizes, error) {
	// WHAT A GOLDEN IS BUILT FROM IS WHAT WAS READ, never what the caller brought: a request
	// naming an application of its own leaves with the repository's, or with none.
	req.Application, req.ApplicationCommit, req.ApplicationDigest, req.Rebuild, req.Sizes = "", "", "", "", ""

	file, err := access.ReadGoldenFile(ctx, req.Scope, ref)
	if err != nil {
		return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %w: %s's %s could not be read: %w",
			alloc.ErrWorkspaceRefused, ErrNotAsked, req.Scope, goldenspec.Path, err)
	}

	// THE REPOSITORY READ IS THE ONE NAMED: a rename between the two reads could give the
	// name to another.
	if file.RepositoryID != req.RepositoryID {
		return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %w: %s's declaration was read from repository %d, and "+
			"the golden is %d's; ask again", alloc.ErrWorkspaceRefused, ErrReadElsewhere, req.Scope, file.RepositoryID,
			req.RepositoryID)
	}

	if !file.Found {
		if ref != "" {
			return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %s holds no %s at %q, and a ref names where a "+
				"declaration is read", alloc.ErrWorkspaceRefused, req.Scope, goldenspec.Path, ref)
		}

		return req, nil, nil
	}

	spec, err := goldenspec.Parse(file.Raw)
	if err != nil {
		return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %s's %s at %s: %w", alloc.ErrWorkspaceRefused, req.Scope,
			goldenspec.Path, file.Commit, err)
	}

	// WHAT THE BUILD MAY REACH, its list and its registries' hosts (#1513), within what any
	// workspace may. Parse held it to a node's bound, not a workspace's: a build is given no
	// coding agent's hosts (#1230).
	configured, err := configuredNetworkOf(cfg)
	if err != nil {
		return alloc.GoldenBuildRequest{}, nil, err
	}

	if err := spec.Build.CheckReach(); err != nil {
		return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %s's %s: %w", alloc.ErrWorkspaceRefused, req.Scope,
			goldenspec.Path, err)
	}

	if err := workspace.BuildWithin(spec.Build.Egress, spec.Build.Registries, spec.Build.Level,
		spec.Build.PackageManagers, configured); err != nil {
		return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %s's build.egress: %w", alloc.ErrWorkspaceRefused,
			req.Scope, err)
	}

	if err := buildWithinRefusals(spec.Build.Egress, deniedOf(cfg)); err != nil {
		return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %s's build.egress: %w", alloc.ErrWorkspaceRefused,
			req.Scope, err)
	}

	// THE DECLARATION'S NETWORK IS HELD TO THE CEILING WHATEVER THE REQUEST NAMES: it is
	// recorded within the application either way, and nothing recorded goes unchecked.
	if spec.Network != nil {
		declared := &workspace.Network{Allow: slices.Clone(spec.Network.Egress),
			PreviewPorts: slices.Clone(spec.Network.PreviewPorts), Level: spec.Network.Level,
			PackageManagers: spec.Network.PackageManagers}

		if err := checkWithin(cfg, declared); err != nil {
			return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %s's network, the golden's default: %w",
				alloc.ErrWorkspaceRefused, req.Scope, err)
		}

		if req.Network == nil {
			req.Network = declared
		}
	}

	encoded, err := spec.Encode()
	if err != nil {
		return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	req.Application, req.ApplicationCommit = string(encoded), file.Commit
	req.ApplicationDigest = goldenspec.FileDigest(file.Raw)

	// THE OPT-IN TO A REBUILD IS RECORDED WITH WHAT IT WAS READ WITH (#1588), outside the
	// declaration a node and a guest are handed.
	if spec.Rebuild != nil {
		rebuild, err := spec.Rebuild.Encode()
		if err != nil {
			return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
		}

		req.Rebuild = string(rebuild)
	}

	// THE SIZES DECLARED ARE RECORDED WITH WHAT THEY WERE READ WITH (#519), outside the declaration a
	// node and a guest are handed.
	if spec.Sizes != nil {
		sizes, err := spec.Sizes.Encode()
		if err != nil {
			return alloc.GoldenBuildRequest{}, nil, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
		}

		req.Sizes = string(sizes)
	}

	return req, spec.Sizes, nil
}

// RetireGolden stops new workspaces starting from a golden; it is removed once
// nothing restored from it is still charged.
func (c *Controller) RetireGolden(ctx context.Context, id string) error {
	return c.alloc.RetireGolden(ctx, id)
}

// Run passes until ctx ends. A pass that fails is logged and the next one runs:
// every step is asked again until what it waits on is proved.
func (c *Controller) Run(ctx context.Context) {
	// A CONTROLLER THAT STOPS, ITS CLAIM LOST OR ITS PROCESS ENDING, revokes every token
	// it minted and never proved delivered, which no later pass of its own will carry out
	// (#1001); a token a guest holds is left, the window #1104 names.
	defer c.revokeUndelivered(context.WithoutCancel(ctx))

	passes(ctx, c.every, c.kick.woken(), func() {
		if err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("a workspace pass did not finish; the next one carries on", "error", err)
		}
	})
}

// passes runs pass at once, then at every tick of every and at every kick, until ctx ends. A kick
// that comes during a pass is a pass after it, never lost; several are one.
func passes(ctx context.Context, every time.Duration, kick <-chan struct{}, pass func()) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		pass()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-kick:
		}
	}
}

// Kick asks the workspace controller for a pass now (#2279): a node's accepted registration, so
// its fingerprints for the goldens it may restore are asked at the pass that follows it, once any
// pass under way has ended, rather than at the next tick, which a browser session's cold start
// waited on. Made before the
// node plane and given to the controller once it is built, so a registration before then is the
// controller's first pass anyway. The zero Kick and a nil one wake nothing.
type Kick struct {
	ch chan struct{}
}

// NewKick is a Kick that holds one pass asked.
func NewKick() *Kick { return &Kick{ch: make(chan struct{}, 1)} }

// Wake asks a pass, returning at once: one already asked is enough.
func (k *Kick) Wake() {
	if k == nil || k.ch == nil {
		return
	}

	select {
	case k.ch <- struct{}{}:
	default:
	}
}

// PendingForTest says whether a pass this kick asked is still waiting to be taken, for a test of
// whose loop takes it.
func (k *Kick) PendingForTest() bool { return k != nil && len(k.ch) > 0 }

// woken is what a pass waits on beside its ticker: nothing for a nil Kick, which never fires.
func (k *Kick) woken() <-chan struct{} {
	if k == nil {
		return nil
	}

	return k.ch
}

// WithKick gives the controller what asks it for a pass beside its interval (#2279).
func WithKick(k *Kick) Option { return func(c *Controller) { c.kick = k } }

// String, GoString, Format and LogValue render a Controller by name alone: it holds the
// repository tokens it minted, which nothing but the wire may carry.
func (c *Controller) String() string {
	return "workspacectl.Controller{[redacted]}"
}

func (c *Controller) GoString() string {
	return "workspacectl.Controller{[redacted]}"
}

func (c *Controller) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "workspacectl.Controller{[redacted]}"); err != nil {
		return
	}
}

func (c *Controller) LogValue() slog.Value {
	return slog.StringValue("workspacectl.Controller{[redacted]}")
}

// Pass carries every workspace and golden one step further, and answers every
// failure it met.
func (c *Controller) Pass(ctx context.Context) error {
	c.startMints, c.renewSpent, c.revokesLeft = 0, 0, tokenRevokesAPass
	c.homeStartSpent, c.homeRenewSpent, c.homeRevokeSpent = 0, 0, 0

	// GOLDENS FIRST, so a golden published in this pass has its hosts' fingerprints
	// asked in this pass too, and a workspace can be created from it at once.
	//
	// TOKENS BEFORE ANYTHING ELSE, AND AGAIN AFTER THE COMPUTES: the first renews what is due
	// before any other node is asked anything, so a host that stalls a command cannot hold a
	// running guest past its token's hour; the second revokes, in this pass, the tokens of a
	// compute proved gone or stopped by it. A HOME'S KEY IS REVOKED AFTER THE COMPUTES, so
	// one proved gone in this pass has its key revoked in this pass too (#1214), and one the
	// ledger forgot is recorded just before (#1279).
	errs := []error{
		c.renewTokens(ctx), c.renewHomes(ctx), c.goldens(ctx), c.fingerprints(ctx), c.workspaces(ctx),
		c.computes(ctx), c.renewTokens(ctx), c.renewHomes(ctx), c.sweepHomeKeys(ctx), c.revokeHomes(ctx),
		c.clones(ctx), c.views(ctx),
		c.idle(ctx), c.probeHomes(ctx), c.retrySuspends(ctx), c.discardLostRoots(ctx),
	}

	// THE SWEEP RUNS ON ITS OWN INTERVAL WHETHER OR NOT EVERY STORE ANSWERED, so a
	// store that always fails is not asked every pass.
	if c.lastSweep.IsZero() || c.now().Sub(c.lastSweep) >= c.sweepEvery {
		c.lastSweep = c.now()

		if err := c.reclaimSweep(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// fingerprints asks every host that may run a golden's workspaces its fingerprint for
// the golden's image, under its current registration, once.
func (c *Controller) fingerprints(ctx context.Context) error {
	goldens, err := c.neededGoldens(ctx)
	if err != nil {
		return err
	}

	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return err
	}

	var errs []error

	for idx := range goldens {
		g := &goldens[idx]

		// A SHARE THAT FAILED AT PUBLICATION IS ASKED AGAIN, until the golden can be
		// restored by every host of its store and not only where a copy is.
		if !g.Shared && g.State == workspace.GoldenPublished {
			if _, ok := c.wire.WorkspaceTargetOf(g.Node); ok {
				// IN THE STORE ITS DISK WAS RECORDED IN (#2397), which a node on another refuses.
				res, _, err := c.Ask(ctx, g.Node, nodeapi.CommandGoldenShare, nodeapi.WorkspaceCommand{
					Snapshot: g.Snapshot, Golden: goldenEvidence(*g), Store: g.StoreID,
				}, nodeplane.WorkspaceDispatch{})
				if err == nil && res.OK {
					errs = append(errs, c.alloc.MarkGoldenShared(ctx, g.ID))
				}
			}
		}

		// A GOLDEN OF AN ALIAS IMAGE (`<name>@verified`) BY ITS OWN GENERATION (#1781): the alias
		// moves, so each host is asked for the generation the golden's record names, under a key
		// of its own, and only a host that can say it.
		pinned, key := g.PinnedImage(), g.FingerprintKey()

		known, err := c.alloc.NodeFingerprints(ctx, key)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		// A RUNNER GOLDEN'S HOSTS ARE THOSE HOLDING ITS COPY (#939), which the runner-goldens loop puts
		// only on its tier's hosts, whether or not they run workspaces; and, once it is shared, those of its tier
		// that could be given one, since a host of another kernel refuses the copy and would never be asked (#2397).
		// No other host of its store: one without the tier's image could not answer, and would be asked every pass.
		var (
			copies map[string]workspace.CopyState
			tier   map[string]bool
		)

		if g.Kind == workspace.GoldenRunner {
			if copies, err = c.alloc.GoldenCopies(ctx, g.ID); err == nil && g.Shared {
				tier, err = c.alloc.RunnerGoldenHosts(ctx, *g)
			}

			if err != nil {
				errs = append(errs, err)

				continue
			}
		}

		for _, n := range nodes {
			// THE HOSTS THAT MAY RESTORE IT: a browser golden's run sessions, which a host
			// may without running workspaces (#1022), a runner golden's hold its copy, and a
			// repository's run workspaces.
			restores := n.Runs

			switch g.Kind {
			case workspace.GoldenBrowser:
				restores = n.Browsers && n.Wire >= nodeapi.VersionBrowserSessions
			case workspace.GoldenRunner:
				// NOR ONE THAT STARTS EVERY RUNNER COLD (#2498), whose copy is from before it said so.
				restores = !n.ColdRunners && (copies[n.Name] == workspace.CopyPresent ||
					tier[n.Name] && n.Wire >= nodeapi.RunnerGoldenWire(g.RootDisk))
			}

			if !restores || n.Store != g.StoreID || n.Provider != g.Provider || n.Wire < nodeapi.VersionWorkspaces {
				continue
			}

			if _, ok := known[n.Name]; ok {
				continue
			}

			// ONE THAT CAN READ THE GOLDEN'S RECORD: a node below the wire would fingerprint the
			// alias, which names no generation, and one without the golden, where it is not shared,
			// has no record to read.
			if !pinned && (n.Wire < nodeapi.VersionGoldenFingerprint || !g.Shared && n.Name != g.Node) {
				continue
			}

			target, ok := c.wire.WorkspaceTargetOf(n.Name)
			if !ok {
				continue
			}

			// OF THE STORE THE GOLDEN IS IN (#2397), which a node on another refuses rather than answer the kernel
			// another cluster pairs with the image, recorded and never asked again.
			ask := nodeapi.WorkspaceCommand{Image: g.Image, Store: g.StoreID}
			fence := nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation}

			// AND OF THE PROCESS THAT TAKES IT, not only the registration read above.
			if !pinned {
				ask.Snapshot, ask.Golden = g.Snapshot, goldenEvidence(*g)
				fence.MinWire = nodeapi.VersionGoldenFingerprint
			}

			res, _, err := c.Ask(ctx, n.Name, nodeapi.CommandNodeFingerprint, ask, fence)
			if err != nil || !res.OK {
				errs = append(errs, fmt.Errorf("fingerprint %s for %s: %w", n.Name, g.Image, resultErr(res, err)))

				continue
			}

			if err := c.alloc.RecordNodeFingerprint(ctx, n.Name, target.LedgerEpoch, key,
				res.Workspace.Fingerprint); err != nil {
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}

// neededGoldens is every golden a host's fingerprint is still asked for: each one
// published, and each one an open workspace was restored from, retired or not, since a
// suspended workspace resumes only on a host whose fingerprint for its image is known
// under its current registration.
func (c *Controller) neededGoldens(ctx context.Context) ([]workspace.Golden, error) {
	published, err := c.alloc.PublishedGoldens(ctx)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}

	out := make([]workspace.Golden, 0, len(published))

	for idx := range published {
		seen[published[idx].ID] = true
		out = append(out, published[idx])
	}

	open, err := c.alloc.OpenWorkspaces(ctx)
	if err != nil {
		return nil, err
	}

	for idx := range open {
		id := open[idx].GoldenID
		if seen[id] {
			continue
		}

		seen[id] = true

		g, err := c.alloc.Golden(ctx, id)
		if err != nil {
			return nil, err
		}

		// NOT ONE REMOVED OR BEING REMOVED (#1781): nothing restores or resumes from it, since its
		// computes and live generations hold its removal, and its record is gone or going.
		if g.State == workspace.GoldenRemoving || g.State == workspace.GoldenRemoved {
			continue
		}

		out = append(out, g)
	}

	return out, nil
}

// unattemptedRecordBudget bounds the write that records a start nothing acted on,
// which outlives a cancelled pass.
const unattemptedRecordBudget = 10 * time.Second

// resultErr is a command's failure as an error.
func resultErr(res nodeapi.CommandResult, err error) error {
	if err != nil {
		return err
	}

	if res.OK {
		return nil
	}

	return errors.New(res.Error)
}

func goldenEvidence(g workspace.Golden) *nodeapi.SnapshotEvidence {
	e := g.Evidence

	return &nodeapi.SnapshotEvidence{
		Deployment: e.Deployment, Builder: e.Builder, Scope: e.Scope, Disk: e.Disk,
		Fingerprint: e.Fingerprint, Record: e.Record, State: e.State, Memory: e.Memory,
	}
}

func generationEvidence(e workspace.GenerationEvidence) *nodeapi.GenerationEvidence {
	return &nodeapi.GenerationEvidence{
		Workspace: e.Workspace, Generation: e.Generation, Source: e.Source, Fingerprint: e.Fingerprint,
		Record: e.Record, State: e.State, Memory: e.Memory, SystemSnap: e.SystemSnap, VolumeSnap: e.VolumeSnap,
	}
}

// heldStart is when a held dispatched start's host was last asked what it became, and
// whether its hold has been said.
type heldStart struct {
	asked time.Time
	said  bool
}

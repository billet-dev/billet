// Package workspace is the vocabulary a workspace is described in (ADR-017): its
// states, the compute lease kind that runs it, a suspension's generation, a
// golden's ledger record and the evidence a restore is checked against.
//
// THE WORDS, NOT THE RULES, as internal/lease is for a job: the state machines,
// placement and every write stay in internal/alloc, which is the ledger's, and
// this package holds what the control plane, the node wire and the node runtime
// need to name a workspace without importing the ledger writer. It imports nothing
// of billet's but internal/config.
package workspace

import (
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/config"
)

// State is where a workspace is in its life. The vocabulary is closed in Go, for
// the reason migration 35 gives.
type State string

// GoldenTooOldDetail is what the control plane records as a workspace compute's detail when
// its node said the start's golden is too old for the scheduled task it was asked (#1321),
// billet's own words and never a node's, which a scheduled run reads to say why it failed.
const GoldenTooOldDetail = "golden_too_old: its golden is too old for a scheduled run: build the golden " +
	"again on a billet that has it"

// NodeTooOldDetail is what the control plane records as a workspace compute's detail when a
// scheduled run's start was placed on a host older than the wire that carries one (#1321), placed
// before an upgrade of the control plane, and ended rather than sent: upgrade the host.
const NodeTooOldDetail = "node_too_old: its host is older than the control plane, which carries no scheduled " +
	"run there: upgrade the host"

// EgressMismatchDetail and EgressUnmeasuredDetail are a strict context's session refused at its start
// (#1565): the refused compute's detail, closed, which its session's end reads as its reason.
const (
	EgressMismatchDetail   = "egress_mismatch: its measured address is not its strict context's pin"
	EgressUnmeasuredDetail = "egress_unmeasured: its strict context's session's address could not be measured"
)

// ModeUnsavedDetail is what the control plane records as a workspace compute's detail when a
// scheduled run's start, made before #1321's PR 3, asks its agent in the default mode, which no
// run is started in any more, and is ended rather than sent: its owner saves the schedule's mode.
const ModeUnsavedDetail = "mode_unsaved: its schedule was saved in the default permission mode: save it in auto, " +
	"acceptEdits or bypassPermissions"

const (
	// StateCreating means its compute is placed and charged, and the restore that
	// starts it has not been proved.
	StateCreating State = "creating"
	// StateRunning means a VMM runs it.
	StateRunning State = "running"
	// StateSuspending means an explicit request to suspend it is being carried out.
	StateSuspending State = "suspending"
	// StateSuspended means its generation is eligible and its compute proved gone.
	StateSuspended State = "suspended"
	// StateResuming means a generation is claimed and the resume that runs it has
	// not been proved.
	StateResuming State = "resuming"
	// StateDestroying means an explicit request to delete it is being carried out.
	StateDestroying State = "destroying"
	// StateDestroyed and StateFailed are terminal. Failed is a workspace that never
	// ran, every compute it had proved gone.
	StateDestroyed State = "destroyed"
	StateFailed    State = "failed"
	// StateNeedsRecovery means an outcome billet could not tell left it neither
	// running nor suspended. Its capacity stays charged, and only an explicit
	// request moves it on.
	StateNeedsRecovery State = "needs_recovery"
)

// States is every state a workspace may be in, in the order a life passes through them.
func States() []State {
	return []State{StateCreating, StateRunning, StateSuspending, StateSuspended, StateResuming, StateDestroying,
		StateDestroyed, StateFailed, StateNeedsRecovery}
}

// Valid reports whether s is one of the closed vocabulary.
func (s State) Valid() bool { return slices.Contains(States(), s) }

// Terminal reports whether s has no successor.
func (s State) Terminal() bool { return s == StateDestroyed || s == StateFailed }

// Request is an explicit request that names a workspace. Only one of these stops,
// suspends or deletes it; the empty value is no request.
type Request string

const (
	RequestNone    Request = ""
	RequestSuspend Request = "suspend"
	RequestResume  Request = "resume"
	RequestDestroy Request = "destroy"
	// RequestRecover is its owner's recovery of a workspace that needs recovery (#1688,
	// ADR-017's fallback): its VMM started again from a current golden with its old checkout,
	// its process memory, its old system disk and its suspensions given up.
	RequestRecover Request = "recover"
)

// Requests are every request a workspace may hold, none included (#2111), which the API's words are held to.
func Requests() []Request {
	return []Request{RequestNone, RequestSuspend, RequestResume, RequestDestroy, RequestRecover}
}

// Valid reports whether r is one of the closed vocabulary.
func (r Request) Valid() bool {
	switch r {
	case RequestNone, RequestSuspend, RequestResume, RequestDestroy, RequestRecover:
		return true
	default:
		return false
	}
}

// Kind is what a compute lease runs.
type Kind string

const (
	// KindWorkspace is a workspace's VMM.
	KindWorkspace Kind = "workspace"
	// KindGoldenBuild is the VMM a golden is captured from, which is never resumed.
	KindGoldenBuild Kind = "golden_build"
	// KindBrowserSession is an application's browser session's VMM (#1022): a restore of
	// a browser golden in a namespace of its own, with no checkout, never suspended,
	// destroyed when its session ends and released only on proof it is gone.
	KindBrowserSession Kind = "browser_session"
)

// Valid reports whether k is one of the closed vocabulary.
func (k Kind) Valid() bool {
	return k == KindWorkspace || k == KindGoldenBuild || k == KindBrowserSession
}

// Phase is where a compute lease is.
type Phase string

const (
	// PhasePlaced means its host's room is charged and nothing was asked of it.
	PhasePlaced Phase = "placed"
	// PhaseLaunching means the host was asked to start it, and a result that would
	// prove what happened has not been recorded.
	PhaseLaunching Phase = "launching"
	// PhaseRunning means the host said it runs.
	PhaseRunning Phase = "running"
	// PhaseStopping means the host was asked to stop it and has not proved it gone.
	PhaseStopping Phase = "stopping"
	// PhaseGone releases its charge, and is written only with a GoneProof.
	PhaseGone Phase = "gone"
	// PhaseRefused releases its charge, and is written only on a launch result that
	// proved nothing started.
	PhaseRefused Phase = "refused"
)

// Valid reports whether p is one of the closed vocabulary.
func (p Phase) Valid() bool {
	switch p {
	case PhasePlaced, PhaseLaunching, PhaseRunning, PhaseStopping, PhaseGone, PhaseRefused:
		return true
	default:
		return false
	}
}

// Charged reports whether a compute in phase p holds its host's room.
func (p Phase) Charged() bool { return p != PhaseGone && p != PhaseRefused }

// GoneProof is what proved a compute gone. The zero value proves nothing.
type GoneProof string

const (
	// ProofTeardownStopped is the backend's synchronous confirmation
	// (provider.TeardownStopped).
	ProofTeardownStopped GoneProof = "teardown_stopped"
	// ProofInventoryAbsent is the host positively finding no instance for it, twice,
	// the two observations spanning a grace, as a compute barrier's absence does: a
	// host that rebooted under a workspace.
	ProofInventoryAbsent GoneProof = "inventory_absent"
	// ProofOperatorForced is an operator asserting the compute of a decommissioned
	// host is gone, the one case proof can never arrive for.
	ProofOperatorForced GoneProof = "operator_forced"
)

// Valid reports whether g is a proof at all.
func (g GoneProof) Valid() bool {
	return g == ProofTeardownStopped || g == ProofInventoryAbsent || g == ProofOperatorForced
}

// GenerationState is where a suspension's generation is.
type GenerationState string

const (
	// GenerationWriting means a suspend is capturing it. At most one per workspace.
	GenerationWriting GenerationState = "writing"
	// GenerationComplete means it is durably written and its source compute has
	// not been proved gone, so it may not run.
	GenerationComplete GenerationState = "complete"
	// GenerationEligible means its source is proved gone and it may run once.
	GenerationEligible GenerationState = "eligible"
	// GenerationClaimed means a resume took it. A claim is never undone.
	GenerationClaimed GenerationState = "claimed"
	// GenerationConsumed means the resume that claimed it ran, or may have.
	GenerationConsumed GenerationState = "consumed"
	// GenerationInvalid means it must never be loaded.
	GenerationInvalid GenerationState = "invalid"
)

// GoldenState is where a golden is.
type GoldenState string

const (
	GoldenBuilding   GoldenState = "building"
	GoldenPublishing GoldenState = "publishing"
	GoldenPublished  GoldenState = "published"
	GoldenRetired    GoldenState = "retired"
	GoldenRemoving   GoldenState = "removing"
	GoldenRemoved    GoldenState = "removed"
	GoldenFailed     GoldenState = "failed"
)

// GoldenChrome is what a browser golden's builder said of Chrome's directory at its hold (#1109),
// the guest's word: a closed set, empty for nothing said.
type GoldenChrome string

const (
	// GoldenChromeVerified: the builder's guest said Chrome's directory matched the digest its
	// image's completion said, which its node gave it.
	GoldenChromeVerified GoldenChrome = "verified"
	// GoldenChromeUnverified: its node gave no digest to compare (a generation whose completion
	// said none), or an older node or guest checked nothing.
	GoldenChromeUnverified GoldenChrome = "unverified"
)

// GoldenPasskeys is whether a browser golden's Chrome refuses passkeys, as the engine of a session
// started from it answered (#2452): a closed set, empty for could-not-tell.
type GoldenPasskeys string

const (
	// GoldenPasskeysRefused: every passkey request is refused at once, before a dialog opens.
	GoldenPasskeysRefused GoldenPasskeys = "refused"
	// GoldenPasskeysNotRefused: a page's request may open a dialog no live view shows, which takes
	// the clicks and keys meant for the page.
	GoldenPasskeysNotRefused GoldenPasskeys = "not_refused"
	// GoldenPasskeysTooOld: the golden's engine is older than the question.
	GoldenPasskeysTooOld GoldenPasskeys = "engine_too_old"
)

// GoldenKind is what a golden is restored as. The zero value is a repository's, which
// every golden recorded before the kinds was.
type GoldenKind string

const (
	// GoldenRepository is a repository's golden, which its workspaces are restored from
	// and nothing else is.
	GoldenRepository GoldenKind = ""
	// GoldenBrowser is a browser golden (#1022), which an application's browser
	// sessions are restored from and no workspace ever is. Its scope is BrowserScope's.
	GoldenBrowser GoldenKind = "browser"
	// GoldenBase is a deployment's base golden (#1588): its image alone, the toolchain and
	// the coding agents, no repository's. A repository with no golden of its own has its
	// workspaces restored from it, each cloning its repository and running its setup in its
	// own guest. Its scope is BaseScope's.
	GoldenBase GoldenKind = "base"
	// GoldenRunner is a tier's runners' golden (#939): its image alone at the tier's shape and
	// trust, which the tier's runners are forked from and nothing else is. Its scope is
	// RunnerScope's.
	GoldenRunner GoldenKind = "runner"
)

// Valid reports whether k is one of the closed vocabulary.
func (k GoldenKind) Valid() bool {
	return k == GoldenRepository || k == GoldenBrowser || k == GoldenBase || k == GoldenRunner
}

// BrowserScope is the scope a browser golden of image is admitted for: what its
// builder's capture records, compared exactly, and never a repository's, which always
// names an owner and a repository.
func BrowserScope(image string) string { return "browser:" + image }

// BaseScope is the scope a base golden of image is admitted for (#1588), as BrowserScope is
// a browser golden's: no repository's, and no browser golden's.
func BaseScope(image string) string { return "base:" + image }

// UnrestorableRebuildBy is who asked for the rebuild the control plane asks of golden once no host can
// restore it any more (#1928), the one spelling: recorded on the rebuild, it is what durably says which
// golden the rebuild replaces, whose retirement waits for it to publish.
func UnrestorableRebuildBy(golden string) string { return unrestorableRebuild + golden }

// UnrestorableRebuildOf is the golden a rebuild replaces when requestedBy is UnrestorableRebuildBy's, and
// whether it is.
func UnrestorableRebuildOf(requestedBy string) (string, bool) {
	golden, ok := strings.CutPrefix(requestedBy, unrestorableRebuild)

	return golden, ok && golden != ""
}

// unrestorableRebuild begins what UnrestorableRebuildBy records.
const unrestorableRebuild = "billet: rebuild of a golden no host restores, "

// RunnerScope is the scope a runner golden of tier is admitted for (#939), config's one spelling:
// no repository's, browser golden's or base golden's, and the only one a node forks a runner from.
func RunnerScope(tier string) string { return config.RunnerGoldenScope(tier) }

// CopyState is where one node's published copy of a golden is.
type CopyState string

const (
	CopyPresent  CopyState = "present"
	CopyRemoving CopyState = "removing"
	CopyRemoved  CopyState = "removed"
)

// ViewState is where a fork's view of a checkout is.
type ViewState string

const (
	ViewTaking   ViewState = "taking"
	ViewReady    ViewState = "ready"
	ViewReleased ViewState = "released"
	ViewInvalid  ViewState = "invalid"
)

// Workspace is the resource.
type Workspace struct {
	ID           string
	Owner        string
	Organisation string
	// OwnerID and OrganisationID are the owner's and the organisation's GitHub ids,
	// resolved and proved when the workspace was created (#512): every later proof
	// that the owner may write is by these, never the logins, which can be renamed
	// and taken. Zero is a row from before they were recorded.
	OwnerID        int64
	OrganisationID int64
	Repository     string
	// RepositoryID is GitHub's id for Repository, read when the owner was proved
	// (#512): a renamed repository whose name is given to another is not this one.
	RepositoryID int64
	Name         string
	GoldenID     string
	// Volume is the block image holding the checkout, and VolumeHolder the one
	// compute or generation that may attach it.
	Volume       string
	VolumeHolder string
	// Network is the workspace's egress list and preview ports as the ledger records
	// them (ParseNetwork reads it); empty is a row from before they were recorded.
	Network string
	State   State
	// Epoch fences every write: a writer that read an older one is refused.
	Epoch          int64
	CurrentCompute string
	Request        Request
	RequestedBy    string
	RequestedAt    string
	ForkedFrom     string
	ForkView       string
	Branch         string
	Recovery       string
	LastActivityAt string
	IdleWarnedAt   string
	CreatedBy      string
	CreatedAt      string
	UpdatedAt      string
	DestroyedAt    string
	// DestroyProof is what a destroyed workspace's storage was settled on, empty for
	// one destroyed before it was recorded (migration 96).
	DestroyProof DestroyProof
	// TokenRefusal is why its running VMM has no repository token, empty when none was
	// refused (migration 97, #1001).
	TokenRefusal TokenRefusal
	// SecretsRefusal is why its running VMM holds none of its secrets, empty when a set
	// was applied or none was sent (migration 100, #1008).
	SecretsRefusal SecretsRefusal
	// Ref is the ref its owner asked its checkout be cloned at, empty for the
	// repository's default branch; Clone is what became of that clone, and
	// CloneRefusal why a refused one was (migration 106, #1150).
	Ref          string
	Clone        CloneState
	CloneRefusal CloneRefusal
	// RequestGuarded says a destroy request is its owner's removal without discard
	// (migration 103, #1039): carried out only once its guest, every write to its
	// checkout held, reports the checkout saved. It means something only beside
	// Request == RequestDestroy (GuardedRemoval).
	RequestGuarded bool
	// RequestEndHolders says a suspend request is its owner's asking that the processes holding
	// its home be ended rather than the suspension refused for them (migration 135, #514 (d)). It
	// means something only beside Request == RequestSuspend.
	RequestEndHolders bool
	// SuspendHolders are the holders of its home the last suspension was refused for, and
	// SuspendEnded those the last suspension ended at its owner's asking, the guest's words, nil
	// for none (migration 135, #514 (d)).
	SuspendHolders, SuspendEnded *Holders
	// RecoveredAt is when its last recovery was begun (migration 138, #1688), empty for one
	// never recovered: what tells a recovery's start from a first one (Recovering).
	RecoveredAt string
	// StartWaiting is its host's word on a resume it keeps not attempting, as it was when the resume
	// had waited past its threshold, and StartWaitingSince when that run of refusals began (#1687's
	// follow-up); or why a create's start, sent and its answer lost, is held while its VMM runs, and
	// since when (#1428): both empty for a start not waiting, cleared when a resume or a recovery
	// begins and when the start runs. Billet's word, which decides nothing.
	StartWaiting, StartWaitingSince string
	// EgressClosed is that its node closed it (#1484), a closed reason (EgressClosedWhy), since
	// EgressClosedSince, said of the compute EgressClosedCompute; empty when nothing is said.
	EgressClosed, EgressClosedSince, EgressClosedCompute string
	// VolumeBytes is the size its checkout is charged at (#516): the size a started launch or
	// fork read it at from its device, its ceiling, since the store allocates only what is
	// written and a checkout is never resized. 0 is a charge the ledger cannot tell, never one
	// of none.
	VolumeBytes int64
	// ReservedVolumeBytes is what was reserved for its checkout before it existed (#516): the
	// size the node of the VMM that may create it says it creates one at, or for a recovery the
	// most of that and what bounded the checkout before, where both are known. 0 is none.
	ReservedVolumeBytes int64
	// RemovalRefusal is why the last guarded removal was refused when it was carried out,
	// empty when none was, or a removal was recorded since.
	RemovalRefusal RemovalRefusal
	// SuspendRefusal is why its last suspend was answered without being carried out (#1430), empty
	// for none since a suspend was last asked.
	SuspendRefusal SuspendRefusal
	// Conversation is the conversation billet asked its agent to start on (migration 109,
	// #1037): a lower-case UUID billet made, begun under that id, or, where
	// ConversationResumed, one of its owner's earlier workspaces held, resumed. It is what
	// billet asked, never a proof the agent did it; empty for a workspace from before.
	Conversation        string
	ConversationResumed bool
	// CheckoutBranch is the branch its guest last said its checkout was on, read at a
	// removal: THE GUEST'S CLAIM, held to the ref grammar, empty for none claimed. It is
	// only ever the default ref of a create that resumes Conversation.
	CheckoutBranch string
	// ConversationHome is its owner's home that a launch or fork of it, accepted by its
	// node, carried beside Conversation (HomeIdentity), so its agent kept the conversation
	// there, not on its own disk (#1037): the proof a later create may resume it once it
	// is removed. Empty is never proved. ResumeHome is the home a create that resumes a
	// conversation needs, its source's proof, which its start is held to.
	ConversationHome string
	ResumeHome       string
	// HomeUnsettled is why the last stop of a VMM of it did not settle its owner's home
	// (#1316), one of the node's closed set, empty when it did or nothing was asked: what
	// the home holds of its guest's last writes, its agent's conversation among them, is
	// then could-not-tell, and a resume of that conversation says so.
	HomeUnsettled string
	// HomePersistRefusal is why its first start's guest was named none of the directories its
	// owner's home persists (server.workspaces.homes.persist), or reads none (migration 122,
	// #1339). Empty is no refusal recorded, never evidence each was linked: its guest says
	// that in its own log.
	HomePersistRefusal HomePersistRefusal
}

// HomePersistRefusal is why a workspace's home persists none of its directories (#1339):
// a closed set of reasons, never a path. The zero value is no refusal.
type HomePersistRefusal string

const (
	// HomePersistNodePredates is a start that carried no list, its node below the wire
	// that carries one (nodeapi.VersionHomePersist) when it was composed.
	HomePersistNodePredates HomePersistRefusal = "node_predates"
	// HomePersistGoldenPredates is a start whose guest's golden was built from an image
	// that predates the links, which reads no list.
	HomePersistGoldenPredates HomePersistRefusal = "golden_predates"
)

// Valid reports whether r is one of the reasons.
func (r HomePersistRefusal) Valid() bool {
	return r == HomePersistNodePredates || r == HomePersistGoldenPredates
}

// Describe is how a refusal is shown to the owner and an operator, naming the
// workspace's golden, or "" for none.
func (r HomePersistRefusal) Describe(golden string) string {
	switch r {
	case HomePersistNodePredates:
		return "home persists nothing: its start carried no list, its node older than the persisted directories " +
			"when the start was composed; a tool's sign-in here stays in this workspace until it is created again " +
			"on an upgraded node"
	case HomePersistGoldenPredates:
		return "home persists nothing: the golden " + golden + " predates the persisted directories; rebuild it " +
			"from a newer image and start the workspace from the new golden"
	}

	return ""
}

// DescribeHomeUnsettled is why a workspace's last stop did not settle its owner's home, in
// words for its owner, or "" when it did (#1316).
func DescribeHomeUnsettled(why string) string {
	switch why {
	case "":
		return ""
	case "too_old":
		return "it was stopped by a node or an image too old to settle a home, so whether its home was written back " +
			"was not checked"
	case "agent":
		return "its coding agent did not end in time"
	case "sync":
		return "its home could not be written back"
	case "no_agent":
		return "its guest had no agent to settle"
	case "pending":
		return "what its stop did was never answered"
	default:
		return "its guest did not answer"
	}
}

// HoldsConversation reports whether the workspace may still have an agent on its
// conversation: every state but the two whose computes are all proved gone (#1037).
func (ws *Workspace) HoldsConversation() bool {
	return ws.Conversation != "" && !ws.State.Terminal()
}

// GuardedRemoval reports whether the workspace carries its owner's removal without
// discard, which only a saved checkout lets go ahead.
func (ws *Workspace) GuardedRemoval() bool { return ws.Request == RequestDestroy && ws.RequestGuarded }

// WaitingStart is what ws's resume waits for, as its host said, or why its create's start is held
// (#1428), and since when (#1687's follow-up), both empty unless it is resuming or creating now.
func (ws *Workspace) WaitingStart() (string, string) {
	if ws.StartWaiting == "" || (ws.State != StateResuming && ws.State != StateCreating) {
		return "", ""
	}

	return ws.StartWaiting, ws.StartWaitingSince
}

// EgressClosedWhy is why a workspace's node closed it (#1484), the closed set a node reports.
type EgressClosedWhy string

const (
	// EgressRulesUnrestored is a workspace whose network rules something else removed and its node
	// could not put back.
	EgressRulesUnrestored EgressClosedWhy = "rules_unrestored"
	// EgressRecordUnread is a workspace whose node could not read what its network rules should be.
	EgressRecordUnread EgressClosedWhy = "record_unread"
	// EgressRulesUnproved is a workspace whose node could not prove its network rules in force, nor
	// write them.
	EgressRulesUnproved EgressClosedWhy = "rules_unproved"
)

// Valid says whether w is one of the closed set, which is wire 119's: a reason a later billet adds is
// carried only from a later version.
func (w EgressClosedWhy) Valid() bool {
	return w == EgressRulesUnrestored || w == EgressRecordUnread || w == EgressRulesUnproved
}

// Describe is w in words, empty for nothing said and for a reason this billet does not know.
func (w EgressClosedWhy) Describe() string {
	const reaches = "; it reaches nothing until its node can serve its rules again, and is not ended for it"

	switch w {
	case EgressRulesUnrestored:
		return "closed by its node: its network rules were removed by something else and could not be put back" +
			reaches
	case EgressRecordUnread:
		return "closed by its node: its node could not read what its network rules should be" + reaches
	case EgressRulesUnproved:
		return "closed by its node: its node could not prove its network rules in force, nor write them" +
			reaches
	default:
		return ""
	}
}

// ClosedEgress is what its node said closed it, in words, and since when, for a workspace running
// on the compute it was said of (#1484): nothing for any other, whose closure was another VMM's.
func (ws *Workspace) ClosedEgress() (string, string) {
	if ws.EgressClosed == "" || ws.State != StateRunning || ws.EgressClosedCompute != ws.CurrentCompute {
		return "", ""
	}

	return EgressClosedWhy(ws.EgressClosed).Describe(), ws.EgressClosedSince
}

// SuspendRefusal is why a suspend was answered without being carried out (#1430), a closed set: its
// request is cleared under the workspace's epoch and the workspace runs on, so its asker may ask
// again once what refused it has passed.
type SuspendRefusal string

const (
	// SuspendHostCannot is a host that registered, since the suspend was accepted, saying it no longer
	// suspends a workspace, or below the wire a suspend needs.
	SuspendHostCannot SuspendRefusal = "host_cannot"
	// SuspendHostCannotEndHolders is a host that suspends a workspace, but speaks below the wire that
	// ends the processes holding its owner's home first, which the suspend asked.
	SuspendHostCannotEndHolders SuspendRefusal = "host_cannot_end_holders"
	// SuspendUnsealable is a ledger with no sealing key, which no generation can be sealed under.
	SuspendUnsealable SuspendRefusal = "unsealable"
)

// Valid says whether r is one of the closed set.
func (r SuspendRefusal) Valid() bool {
	return r == SuspendHostCannot || r == SuspendHostCannotEndHolders || r == SuspendUnsealable
}

// Describe says r in an owner's words, empty for none.
func (r SuspendRefusal) Describe() string {
	switch r {
	case SuspendHostCannot:
		return "its host no longer suspends a workspace; ask again once it does"
	case SuspendHostCannotEndHolders:
		return "its host does not end the processes holding its owner's home when it suspends; suspend it " +
			"without ending them, or once its host is upgraded"
	case SuspendUnsealable:
		return "this deployment has no sealing key to seal its suspension under; an operator makes one " +
			"(billet sealing key init)"
	default:
		return ""
	}
}

// RemovalRefusal is why a guarded removal was refused when it was carried out (#1039): a
// closed set, never what the guest said. The zero value is no refusal.
type RemovalRefusal string

const (
	// RemovalUnsaved is a guest that reported, its checkout frozen, work that is nowhere
	// else.
	RemovalUnsaved RemovalRefusal = "unsaved"
	// RemovalUnread is a checkout that could not be read with its writes held.
	RemovalUnread RemovalRefusal = "unread"
	// RemovalNotRunning is a workspace that was not running when its removal was carried
	// out, so its guest could not be asked.
	RemovalNotRunning RemovalRefusal = "not_running"
	// RemovalUnsavedAgentRestarted and RemovalUnreadAgentRestarted are those refusals of a
	// workspace whose coding agent was ended to settle its home for the removal, and started
	// again on its conversation once the removal was refused (#1316).
	RemovalUnsavedAgentRestarted RemovalRefusal = "unsaved_agent_restarted"
	RemovalUnreadAgentRestarted  RemovalRefusal = "unread_agent_restarted"
	// RemovalUnsavedAgentStopped and RemovalUnreadAgentStopped are those whose agent could
	// not be started again: the workspace runs without it.
	RemovalUnsavedAgentStopped RemovalRefusal = "unsaved_agent_stopped"
	RemovalUnreadAgentStopped  RemovalRefusal = "unread_agent_stopped"
	// RemovalHomeUnreachable is a home whose storage did not answer, so what the workspace last
	// wrote there may be held in its guest alone (#1182).
	RemovalHomeUnreachable RemovalRefusal = "home_unreachable"
	// RemovalHomeUnsettled is a home its guest did not say was written back in the time a
	// removal waits for it.
	RemovalHomeUnsettled RemovalRefusal = "home_unsettled"
	// The home's refusals of a workspace whose coding agent was ended for the removal, as the
	// checkout's are.
	RemovalHomeUnreachableAgentRestarted RemovalRefusal = "home_unreachable_agent_restarted"
	RemovalHomeUnsettledAgentRestarted   RemovalRefusal = "home_unsettled_agent_restarted"
	RemovalHomeUnreachableAgentStopped   RemovalRefusal = "home_unreachable_agent_stopped"
	RemovalHomeUnsettledAgentStopped     RemovalRefusal = "home_unsettled_agent_stopped"
)

// What a refusal's word ends with when the removal ended the workspace's coding agent.
const (
	agentRestartedSuffix = "_agent_restarted"
	agentStoppedSuffix   = "_agent_stopped"
)

// AgentRestarted is r of a workspace whose agent, ended for the removal, was started again.
func (r RemovalRefusal) AgentRestarted() RemovalRefusal { return r + agentRestartedSuffix }

// AgentStopped is r of a workspace whose agent, ended for the removal, could not be.
func (r RemovalRefusal) AgentStopped() RemovalRefusal { return r + agentStoppedSuffix }

// OfHome says whether the removal was refused for its owner's home.
func (r RemovalRefusal) OfHome() bool { return strings.HasPrefix(string(r), "home_") }

// agentStartHint is how the owner starts a workspace's coding agent again by hand.
const agentStartHint = "start it again from the workspace's terminal with " +
	"`sudo systemctl restart billet-guest-coding-agent` once a minute has passed since its removal was refused"

// Valid reports whether r is one of the reasons.
func (r RemovalRefusal) Valid() bool { return slices.Contains(RemovalRefusals(), r) }

// RemovalRefusals are why a removal may be refused (#2111), the one list Valid and the API read.
func RemovalRefusals() []RemovalRefusal {
	return []RemovalRefusal{RemovalUnsaved, RemovalUnread, RemovalNotRunning, RemovalUnsavedAgentRestarted,
		RemovalUnreadAgentRestarted, RemovalUnsavedAgentStopped, RemovalUnreadAgentStopped,
		RemovalHomeUnreachable, RemovalHomeUnsettled, RemovalHomeUnreachableAgentRestarted,
		RemovalHomeUnsettledAgentRestarted, RemovalHomeUnreachableAgentStopped, RemovalHomeUnsettledAgentStopped}
}

// Describe is how a refusal is shown to the owner and an operator, or "" for none.
func (r RemovalRefusal) Describe() string {
	if !r.Valid() {
		return ""
	}

	if why, ok := strings.CutSuffix(string(r), agentRestartedSuffix); ok {
		return RemovalRefusal(why).Describe() + "; its coding agent, ended for the removal, was started again on its " +
			"conversation"
	}

	if why, ok := strings.CutSuffix(string(r), agentStoppedSuffix); ok {
		return RemovalRefusal(why).Describe() + "; billet could not start its coding agent again and cannot tell " +
			"whether it runs: where it does not, " + agentStartHint
	}

	switch r {
	case RemovalUnsaved:
		return "removal refused: when it was carried out, its checkout held work that is nowhere else; asking " +
			"again names it, and discard removes it anyway"
	case RemovalUnread:
		return "removal refused: when it was carried out, what its checkout holds could not be read with its " +
			"writes held; discard removes it anyway"
	case RemovalNotRunning:
		return "removal refused: the workspace was not running when its removal was carried out, so its " +
			"checkout could not be read; resume it, or remove it with discard"
	case RemovalHomeUnreachable:
		return "removal refused: your home's storage is not answering, so what this workspace last wrote there, " +
			"its agent's conversation included, may be nowhere else; ask again once the storage answers, or " +
			"remove it with discard, which gives those writes up"
	case RemovalHomeUnsettled:
		return "removal refused: billet could not confirm in time that what this workspace last wrote to your " +
			"home was written back, its agent's conversation included; ask again in a moment, or remove it with discard, which gives those " +
			"writes up"
	}

	return ""
}

// SecretsRefusal is why a running workspace holds none of its secrets (#1008): a closed
// set of reasons, never a value or a name. The zero value is no refusal.
type SecretsRefusal string

const (
	// SecretsGoldenPredates is a guest whose golden was built from an image that
	// predates the receiver of secrets, which is given none.
	SecretsGoldenPredates SecretsRefusal = "golden_predates"
	// SecretsRefusedWhole is a union the rules refuse whole (past its size, its count
	// or the environment's bound), delivered as the empty set.
	SecretsRefusedWhole SecretsRefusal = "refused_whole"
)

// Valid reports whether r is one of the reasons.
func (r SecretsRefusal) Valid() bool { return r == SecretsGoldenPredates || r == SecretsRefusedWhole }

// Describe is how a refusal is shown to the owner and an operator, naming the
// workspace's golden, or "" for none.
func (r SecretsRefusal) Describe(golden string) string {
	switch r {
	case SecretsGoldenPredates:
		return "secrets not delivered: the golden " + golden + " predates them; rebuild it from a newer image " +
			"and start the workspace from the new golden"
	case SecretsRefusedWhole:
		return "secrets not delivered: together they are past what a workspace receives (its size, its count " +
			"or its environment's bound)"
	}

	return ""
}

// TokenRefusal is why a running workspace was given no repository token (#1001): a
// closed set of reasons, never a token and never GitHub's words. The zero value is no
// refusal.
type TokenRefusal string

const (
	// TokenNoWriteAccess is GitHub saying the owner may not write to the repository.
	TokenNoWriteAccess TokenRefusal = "no_write_access"
	// TokenNotCovered is the workspaces App's installation not reaching the repository.
	TokenNotCovered TokenRefusal = "not_covered"
	// TokenOutsideTarget is the repository no longer inside the workspaces App's target.
	TokenOutsideTarget TokenRefusal = "outside_target"
	// TokenIDsUnrecorded is a workspace whose owner was never recorded by GitHub's ids
	// (a row from before migration 88), whom nothing can prove.
	TokenIDsUnrecorded TokenRefusal = "ids_unrecorded"
)

// Valid reports whether r is one of the reasons.
func (r TokenRefusal) Valid() bool {
	switch r {
	case TokenNoWriteAccess, TokenNotCovered, TokenOutsideTarget, TokenIDsUnrecorded:
		return true
	default:
		return false
	}
}

// Describe is how a refusal is shown to the owner and an operator, or "" for none.
func (r TokenRefusal) Describe() string {
	switch r {
	case TokenNoWriteAccess:
		return "GitHub says its owner may not write to the repository"
	case TokenNotCovered:
		return "the workspaces App's installation does not reach the repository"
	case TokenOutsideTarget:
		return "the repository is not inside the workspaces App's target"
	case TokenIDsUnrecorded:
		return "its owner was never recorded by GitHub's ids, so nothing can prove they may write"
	}

	return ""
}

// DestroyProof is what a destroyed workspace's storage was settled on (#1085). The zero
// value proves nothing.
type DestroyProof string

const (
	// DestroyDiscarded is a host of its checkout's store discarding the checkout.
	DestroyDiscarded DestroyProof = "discarded"
	// DestroyNeverDispatched is no start of any VMM of it ever handed to a host, so no
	// checkout of it can exist.
	DestroyNeverDispatched DestroyProof = "never_dispatched"
	// DestroyStoreLost is its checkout's store acknowledged lost by an operator: the
	// discard was never performed, and the workspace is never shown destroyed.
	DestroyStoreLost DestroyProof = "store_lost"
)

// StoreLostState is the state a workspace destroyed on its store's loss is shown in:
// never destroyed, since its checkout was never discarded.
const StoreLostState = "store_lost"

// ShownState is the state ws is shown in: StoreLostState for one destroyed on its
// store's loss, its own otherwise.
func (ws *Workspace) ShownState() string {
	if ws.State == StateDestroyed && ws.DestroyProof == DestroyStoreLost {
		return StoreLostState
	}

	return string(ws.State)
}

// Valid reports whether p is a proof at all.
func (p DestroyProof) Valid() bool {
	return p == DestroyDiscarded || p == DestroyNeverDispatched || p == DestroyStoreLost
}

// Describe is how a destroyed workspace's storage is shown, or "" when nothing was
// recorded.
func (p DestroyProof) Describe() string {
	switch p {
	case DestroyDiscarded:
		return "its checkout discarded"
	case DestroyNeverDispatched:
		return "nothing of it was ever started, so it had no checkout"
	case DestroyStoreLost:
		return "discard not performed: store acknowledged lost"
	}

	return ""
}

// Compute is one compute lease: one VMM a workspace or a golden build ran.
type Compute struct {
	ID           string
	Kind         Kind
	WorkspaceID  string
	GoldenID     string
	GenerationID string
	Node         string
	Site         string
	Provider     config.ProviderKind
	StoreID      string
	VCPU         int
	Memory       config.ByteSize
	Phase        Phase
	Epoch        int64
	// HolderIncarnation is the node process that took the launch, the only one
	// whose result about it is recorded.
	HolderIncarnation string
	CreatedAt         string
	LaunchedAt        string
	StoppingAt        string
	GoneAt            string
	GoneProof         GoneProof
	Operator          string
	Detail            string
}

// GoldenEvidence is a golden's manifest: what its builder's node reported and the
// ledger recorded, which every restore carries back and the node compares exactly
// (#508). Every field is required.
type GoldenEvidence struct {
	Deployment  string
	Builder     string
	Scope       string
	Disk        string
	Fingerprint string
	Record      string
	State       string
	Memory      string
}

// Complete reports which field is missing, or "" when none is.
func (e GoldenEvidence) Complete() string {
	for _, f := range []struct{ name, value string }{
		{"deployment", e.Deployment}, {"builder", e.Builder}, {"scope", e.Scope},
		{"disk", e.Disk}, {"fingerprint", e.Fingerprint}, {"record", e.Record},
		{"state", e.State}, {"memory", e.Memory},
	} {
		if f.value == "" {
			return f.name
		}
	}

	return ""
}

// Golden is a golden's ledger record.
type Golden struct {
	ID string
	// Kind says what may be restored from it: a repository's workspaces, or an
	// application's browser sessions.
	Kind  GoldenKind
	Scope string
	// RepositoryID is GitHub's id for Scope when the build was asked for (#512): a
	// workspace starts only from a golden of the repository its owner was proved
	// against by id, never by a name that was renamed and reused.
	RepositoryID   int64
	Image          string
	VCPU           int
	Memory         config.ByteSize
	Provider       config.ProviderKind
	BuilderCompute string
	Node           string
	StoreID        string
	Snapshot       string
	// RootDisk is the root size the golden's builder was launched at (#1895), which every
	// restore of it runs on; zero is the image's own size.
	RootDisk config.ByteSize
	// DiskBytes is the size of its disk as a find read it from the root of a VMM restored from it, or
	// of its build's (#516): every workspace of it is charged it for its root, a clone of its disk. 0 is
	// a size the ledger cannot tell.
	DiskBytes int64
	// ReservedBytes is what its build reserved against server.workspaces.max_storage at its placement (#516
	// stage 4c), and RootHeld whether its node holds the build's root to it, refusing one past it; a golden is
	// charged the larger of its read disk and its reservation. RefusedReason is why its node refused its build's
	// root, in the wire's closed words, on a golden failed so, and RefusedRootBytes the size it said that root
	// needs where it said one.
	ReservedBytes    int64
	RootHeld         bool
	RefusedReason    string
	RefusedRootBytes int64
	Evidence         GoldenEvidence
	State            GoldenState
	// Shared says the golden was made fetchable through its store; until it is, only
	// a host holding a copy restores it.
	Shared bool
	// Network is the default network of every workspace created from it that names none
	// of its own (#1013), as the ledger records it (ParseNetwork reads it): written once,
	// when the build is asked for, and never changed. Empty declares none, and such a
	// golden's workspaces take server.workspaces.network.
	Network string
	// Components are the image components billet installed into the generation the golden
	// was captured from (#1230), as its node read them from the store at the capture.
	Components GoldenComponents
	// BarrierRevision is the barrier revision every fork of the golden proves, as a node said
	// it (#1321): at its capture, or at a launch refused for a golden too old. Zero is
	// could-not-tell, which decides nothing; recorded once, never changed.
	BarrierRevision int
	// Chrome is what a browser golden's builder said of Chrome's directory at its hold, as its
	// node said it (#1109): GoldenChromeVerified, GoldenChromeUnverified, or empty where nothing
	// was said. The guest's word, never billet's proof; recorded once, never changed.
	Chrome GoldenChrome
	// Passkeys is whether a browser golden's Chrome refuses passkeys (#2452), and PasskeysProduct the
	// Chrome that answered, as "Chrome/<build>", empty where it said no build. The guest's word,
	// taken before anyone reaches its session; recorded once, until an operator has it asked again.
	Passkeys        GoldenPasskeys
	PasskeysProduct string
	// PasskeysRound counts the times an operator had the golden asked again: an answer is recorded only
	// in the round it was asked for in.
	PasskeysRound int64
	// Application is the application the golden was built from (#518): the canonical
	// encoding of its repository's .billet/golden.yaml (goldenspec), read at
	// ApplicationCommit, whose file's digest as read is ApplicationDigest. Written once,
	// when the build is asked for; empty for a golden that declares none.
	Application       string
	ApplicationCommit string
	ApplicationDigest string
	// Rebuild is the rebuild its declaration opted in to (#1588), goldenspec.Rebuild's
	// canonical encoding, recorded with the application and never apart from it; empty for
	// none.
	Rebuild string
	// Sizes is the sizes its declaration declared (#519), goldenspec.Sizes's canonical encoding,
	// recorded with the application and never apart from it, its own shape one of them; empty for
	// none.
	Sizes       string
	RequestedBy string
	CreatedAt   string
	PublishedAt string
	RetiredAt   string
	RemovedAt   string
	Detail      string
}

// PinnedImage says the golden's image names one exact generation, `<name>@<generation>`,
// which every golden of it was built from. An alias (`<name>@verified`, or a bare name)
// moves as generations are published, so each golden of one was built from the generation
// it named then, which only that golden's own record says.
//
// THE PROVIDER'S OWN RULE (firecracker's isAlias): whatever follows the first `@` names a
// generation unless it is empty or `verified`.
func (g *Golden) PinnedImage() bool {
	_, generation, found := strings.Cut(g.Image, "@")

	return found && generation != "" && generation != "verified"
}

// FingerprintKey is what hosts' fingerprints for the golden are recorded and read under: its
// image where it is pinned, which every golden of it shares; else its image and its snapshot,
// since a host's fingerprint for one golden of an alias is for the generation that golden's
// record names, which another of the same alias may not (#1781).
func (g *Golden) FingerprintKey() string {
	if g.PinnedImage() {
		return g.Image
	}

	return g.Image + "#" + g.Snapshot
}

// GenerationEvidence is what a suspend captured, which the resume carries back and
// the node compares exactly. Every field is required.
type GenerationEvidence struct {
	Workspace   string
	Generation  string
	Source      string
	Fingerprint string
	Record      string
	State       string
	Memory      string
	SystemSnap  string
	VolumeSnap  string
}

// Complete reports which field is missing, or "" when none is.
func (e GenerationEvidence) Complete() string {
	for _, f := range []struct{ name, value string }{
		{"workspace", e.Workspace}, {"generation", e.Generation}, {"source", e.Source},
		{"fingerprint", e.Fingerprint}, {"record", e.Record}, {"state", e.State},
		{"memory", e.Memory}, {"system snapshot", e.SystemSnap}, {"volume snapshot", e.VolumeSnap},
	} {
		if f.value == "" {
			return f.name
		}
	}

	return ""
}

// Generation is a suspension.
type Generation struct {
	ID            string
	WorkspaceID   string
	SourceCompute string
	Node          string
	StoreID       string
	Evidence      GenerationEvidence
	State         GenerationState
	ClaimedBy     string
	CreatedAt     string
	CompletedAt   string
	ClaimedAt     string
	Detail        string
	// Ended are the holders of its home its suspension ended at its owner's asking (migration
	// 135, #514 (d)), the guest's words, whether the suspension was carried out or undone; nil for
	// none.
	Ended *Holders
}

// View is the immutable view of a checkout a fork copies from.
type View struct {
	ID           string
	WorkspaceID  string
	ComputeID    string
	Node         string
	StoreID      string
	Snap         string
	ForWorkspace string
	State        ViewState
	CreatedAt    string
	ReleasedAt   string
}

// IDLength is the length of every id this package names: 32 lowercase hex digits,
// as a lease id is, because a compute's instance is named billet-<id> and every
// backend sizes its paths for exactly that.
const IDLength = 32

// ErrBadID is an id that is not 32 lowercase hex digits.
var ErrBadID = errors.New("workspace: an id is 32 lowercase hexadecimal digits")

// CheckID refuses anything but a 32-digit lowercase hex id.
func CheckID(id string) error {
	if len(id) != IDLength {
		return fmt.Errorf("%w, and %q is %d characters", ErrBadID, bounded(id), len(id))
	}

	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return fmt.Errorf("%w, and %q is not", ErrBadID, bounded(id))
		}
	}

	return nil
}

// nameRule is a workspace's name: a DNS label, because a workspace's preview
// hostnames carry it (ADR-017, "Each workspace has its own origin").
var nameRule = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// CheckName refuses a name that is not a lowercase DNS label.
func CheckName(name string) error {
	if !nameRule.MatchString(name) {
		return fmt.Errorf("workspace: a workspace's name is a lowercase DNS label of 1 to 63 "+
			"letters, digits and inner hyphens, and %q is not", bounded(name))
	}

	return nil
}

// CheckHost refuses a host a create asks for that is not a node's name as the configuration
// holds one (#519): the one rule, config.ValidateNodeName's, whatever host it names.
func CheckHost(host string) error {
	if err := config.ValidateNodeName("host", host); err != nil {
		return fmt.Errorf("workspace: a host is a node's name, a letter or digit then up to 63 letters, "+
			"digits, dots, underscores and hyphens, and %q is not", bounded(host))
	}

	return nil
}

// conversationRule is a conversation's id as the agent prints one and billet makes one:
// a UUID in lower case.
var conversationRule = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// CheckConversation refuses a conversation's id that is not a lower-case UUID.
func CheckConversation(id string) error {
	if !conversationRule.MatchString(id) {
		return fmt.Errorf("workspace: a conversation is named by its id, a UUID in lower case, and %q is not",
			bounded(id))
	}

	return nil
}

// NewConversation is a new conversation's id: a random (version 4) UUID in lower case.
func NewConversation() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("workspace: make a conversation's id: %w", err)
	}

	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// CheckOwner refuses an owner, organisation and repository that GitHub could not
// name: the organisation and the owner by the rule github.org is held to, and the
// repository by github.repository's, inside that organisation.
func CheckOwner(owner, organisation, repository string) error {
	if err := config.CheckOrg(owner); err != nil {
		return fmt.Errorf("workspace: the owner: %w", err)
	}

	if err := config.CheckOrg(organisation); err != nil {
		return fmt.Errorf("workspace: the organisation: %w", err)
	}

	if err := config.CheckRepository(repository); err != nil {
		return fmt.Errorf("workspace: the repository: %w", err)
	}

	repoOwner, _, _ := config.SplitRepository(repository)
	if !strings.EqualFold(repoOwner, organisation) {
		return fmt.Errorf("workspace: repository %q is not in organisation %q", repository, organisation)
	}

	// REFUSED HERE AS IT WOULD BE AT EVERY LAUNCH: a repository whose checkout has no
	// path is never created.
	if _, err := CheckoutDir(repository); err != nil {
		return fmt.Errorf("workspace: %w", err)
	}

	return nil
}

// CheckoutRoot is where every workspace's checkouts are mounted in its guest.
const CheckoutRoot = "/work"

// checkoutSegment is one half of a repository as a path segment: GitHub's characters,
// matched before the half is lower-cased, so no rune outside them folds into one; "."
// and ".." are refused apart.
var checkoutSegment = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// CheckoutDir is where a workspace's checkout is mounted in its guest:
// /work/<owner>/<name>, lower-cased, one path per repository and the same in every
// workspace of it, never one naming the workspace (decided 2026-12-01, #517). The
// agent in the guest keys its conversations and memory by the working directory, so a
// repository's build up across its workspaces, and a conversation resumes in any of
// them; GitHub's names are case-insensitive, so a repository written two ways is one
// path. A half of "." or "..", or outside GitHub's characters, has no path and is
// refused, at a create (CheckOwner) as at every launch. The full path begins with the
// root, so a half beginning with "." or "-" is a plain name in it.
func CheckoutDir(repository string) (string, error) {
	owner, name, found := strings.Cut(repository, "/")

	for _, half := range []string{owner, name} {
		if !found || !checkoutSegment.MatchString(half) || half == "." || half == ".." {
			return "", fmt.Errorf("the repository %q is not owner/name in GitHub's characters, so its "+
				"checkout has no path", repository)
		}
	}

	return CheckoutRoot + "/" + strings.ToLower(owner) + "/" + strings.ToLower(name), nil
}

// VolumeName is the block image a workspace's checkout lives on, derived from its
// id so nothing outside the ledger needs a side table to attribute it.
func VolumeName(workspaceID string) string { return "workspace-" + workspaceID }

// bounded keeps a value quoted in an error short.
func bounded(s string) string {
	const limit = 64
	if len(s) <= limit {
		return s
	}

	return s[:limit] + "..."
}

// CloneState is what became of a workspace's clone of its repository (#1150). The zero
// value is no clone asked: a fork, which copies its source's checkout, or a row from
// before migration 106.
type CloneState string

const (
	// ClonePending is a clone asked and not yet said to have ended, or one its guest
	// could not be asked about: never a failed one.
	ClonePending CloneState = "pending"
	// CloneCloned is a checkout its guest says holds the repository at the ref.
	CloneCloned CloneState = "cloned"
	// CloneRefused is a clone that ended without the repository, for its CloneRefusal.
	CloneRefused CloneState = "refused"
)

// CloneStates is every state a clone asked may be in; its zero value, no clone asked, is none of them.
func CloneStates() []CloneState { return []CloneState{ClonePending, CloneCloned, CloneRefused} }

// CloneRefusal is why a workspace's clone was refused (#1150): a closed set, never
// anything git or the guest wrote. The guest's own reasons are its word, and decide
// nothing; HostPredates and GoldenPredates are its host's.
type CloneRefusal string

// The guest's reasons, guestclone's closed set, spelled here because this leaf imports
// nothing of the guest's; a test on the controller's side holds the two equal.
const (
	// CloneRefNotFound is a ref the repository does not have.
	CloneRefNotFound CloneRefusal = "ref_not_found"
	// CloneUnreachable is a repository GitHub refused the guest, or one that does not
	// exist, which GitHub answers alike.
	CloneUnreachable CloneRefusal = "unreachable"
	// CloneNetwork is a GitHub the guest could not reach.
	CloneNetwork CloneRefusal = "network"
	// CloneNotEmpty is a checkout that already held something.
	CloneNotEmpty CloneRefusal = "not_empty"
	// CloneInterrupted is a checkout holding an earlier clone that never finished.
	CloneInterrupted CloneRefusal = "interrupted"
	// CloneTimedOut is a clone that ran past its bound.
	CloneTimedOut CloneRefusal = "timed_out"
	// CloneFailed is a clone that ended any other way.
	CloneFailed CloneRefusal = "failed"
)

// The host's reasons.
const (
	// CloneHostPredates is a workspace whose first VMM's host, or the process that
	// started it, predates the clone, so none was asked.
	CloneHostPredates CloneRefusal = "host_predates"
	// CloneGoldenPredates is a workspace whose golden was built from an image whose guest
	// clones nothing.
	CloneGoldenPredates CloneRefusal = "golden_predates"
	// CloneNoToken is a workspace started without a repository token, whose clone could
	// not prove it fetched the repository the workspace was created for, so none was asked.
	CloneNoToken CloneRefusal = "no_token"
	// CloneNotAsked is a workspace whose running VMM was started without its clone asked
	// for, by a process that asked none before it gave the guest its checkout.
	CloneNotAsked CloneRefusal = "not_asked"
)

// Valid reports whether r is one of the reasons.
func (r CloneRefusal) Valid() bool {
	switch r {
	case CloneRefNotFound, CloneUnreachable, CloneNetwork, CloneNotEmpty, CloneInterrupted, CloneTimedOut,
		CloneFailed, CloneHostPredates, CloneGoldenPredates, CloneNoToken, CloneNotAsked:
		return true
	default:
		return false
	}
}

// DescribeClone is a workspace's checkout as its owner and an operator are shown it: the
// clone pending or made, or refused, the refusal as Describe words it; "" when no clone
// was asked.
func DescribeClone(repository, ref string, state CloneState, refusal string) string {
	at := repository + "@" + ref
	if ref == "" {
		at = repository + " at its default branch"
	}

	switch state {
	case ClonePending:
		return "cloning " + at + " (not yet said to have ended)"
	case CloneCloned:
		return "cloned " + at
	case CloneRefused:
		return refusal
	}

	return ""
}

// Describe is how a refused clone is shown to its owner and an operator, naming what to
// clone by hand, or "" for none. A reason the guest gave is labelled as its own.
func (r CloneRefusal) Describe(repository, ref, golden string) string {
	at := repository
	if ref != "" {
		at += "@" + ref
	}

	const guest = "not cloned (the guest reports: "

	switch r {
	case CloneRefNotFound:
		return guest + "the ref is not in the repository); clone " + at + " by hand once it is"
	case CloneUnreachable:
		return guest + "GitHub refused the repository, or it does not exist); see the repository token's " +
			"state, and clone " + at + " by hand"
	case CloneNetwork:
		return guest + "GitHub could not be reached); clone " + at + " by hand"
	case CloneNotEmpty:
		return guest + "the checkout already held files); nothing in it was changed"
	case CloneInterrupted:
		return guest + "an earlier clone never finished); its partial clone is left in the checkout"
	case CloneTimedOut:
		return guest + "the clone ran past its time); clone " + at + " by hand"
	case CloneFailed:
		return guest + "the clone failed); clone " + at + " by hand"
	case CloneHostPredates:
		return "not cloned: its host's billet predates the clone; clone " + at + " by hand"
	case CloneGoldenPredates:
		return "not cloned: the golden " + golden + " predates the clone; rebuild it from a newer image, or clone " +
			at + " by hand"
	case CloneNoToken:
		return "not cloned: it was started without a repository token, so nothing proved the repository is the " +
			"one it was created for (see the repository token's state); clone " + at + " by hand"
	case CloneNotAsked:
		return "not cloned: its VMM was started without asking for the clone; clone " + at + " by hand"
	}

	return ""
}

// GoldenComponents is what a golden records of the image components billet installed into
// the generation it was captured from (#1230): none recorded, the zero value (a golden
// captured before they were recorded, by a node too old to say them, from a generation
// billet did not publish, or naming one this billet does not know), which adds no coding
// agent's hosts; a list; or a record that does not read, which is could-not-tell. Read is
// its one accessor, so no reader can take a record that does not read for one naming none.
type GoldenComponents struct {
	list     []config.ImageComponent
	recorded bool
	err      error
}

// RecordedComponents is a golden that records list, empty for a generation billet
// installed nothing into.
func RecordedComponents(list []config.ImageComponent) GoldenComponents {
	return GoldenComponents{list: append([]config.ImageComponent{}, list...), recorded: true}
}

// UnreadableComponents is a golden whose record of its components does not read, for err.
func UnreadableComponents(err error) GoldenComponents {
	if err == nil {
		err = errors.New("the golden's record of its components does not read")
	}

	return GoldenComponents{err: err}
}

// Read is the list a golden records and whether it records one, or the error of a record
// that does not read.
func (c GoldenComponents) Read() ([]config.ImageComponent, bool, error) {
	if c.err != nil {
		return nil, false, c.err
	}

	return slices.Clone(c.list), c.recorded, nil
}

// Recovering reports whether ws is starting again on its old checkout (#1688): a recovery's
// start, which is never a fork's, carries no scheduled run's prompt again, and runs no setup of
// its repository's over a checkout that holds one.
func (ws *Workspace) Recovering() bool {
	return ws.State == StateCreating && ws.RecoveredAt != ""
}

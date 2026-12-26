package nodeapi

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/lease"
	"github.com/billet-dev/billet/internal/workspacesecret"
)

// The workspace and golden commands (VersionWorkspaces, ADR-017). Each names a
// compute lease by its id, never a request id: a workspace's VMM has no job, and
// outlives the node process that started it. Every one is asked again whenever an
// answer is lost, so a node answers each idempotently by the ids it carries.
const (
	// CommandWorkspaceLaunch restores a golden into a workspace's new VMM.
	CommandWorkspaceLaunch CommandKind = "workspace_launch"
	// CommandWorkspaceSuspend captures a generation of a running workspace and then
	// stops its VMM, keeping its disks.
	CommandWorkspaceSuspend CommandKind = "workspace_suspend"
	// CommandWorkspaceResume runs a claimed generation in a workspace's new VMM.
	CommandWorkspaceResume CommandKind = "workspace_resume"
	// CommandWorkspaceView takes an immutable view of a running workspace's
	// checkout, on the source's host.
	CommandWorkspaceView CommandKind = "workspace_view"
	// CommandWorkspaceReleaseView drops a view.
	CommandWorkspaceReleaseView CommandKind = "workspace_release_view"
	// CommandWorkspaceFork restores a golden into a fork's new VMM and copies a
	// view's files into its volume.
	CommandWorkspaceFork CommandKind = "workspace_fork"
	// CommandWorkspaceDestroy stops a workspace compute's VMM and answers whether
	// that is proved.
	CommandWorkspaceDestroy CommandKind = "workspace_destroy"
	// CommandWorkspaceDiscard removes a destroyed workspace's storage on its host.
	CommandWorkspaceDiscard CommandKind = "workspace_discard"
	// CommandGoldenBuild starts the VMM a golden is captured from.
	CommandGoldenBuild CommandKind = "golden_build"
	// CommandGoldenCapture captures a golden build's VMM and answers its evidence.
	CommandGoldenCapture CommandKind = "golden_capture"
	// CommandGoldenShare makes a golden fetchable by the hosts of its store.
	CommandGoldenShare CommandKind = "golden_share"
	// CommandGoldenFetch publishes a golden on a host that does not hold it.
	CommandGoldenFetch CommandKind = "golden_fetch"
	// CommandGoldenRemove removes a host's copy of a golden.
	CommandGoldenRemove CommandKind = "golden_remove"
	// CommandGoldenDisks lists the golden families a host's store holds.
	CommandGoldenDisks CommandKind = "golden_disks"
	// CommandGoldenReclaim removes golden families from a host's store, on the
	// ledger's proof that nothing names them; from VersionGoldenStorage only from the
	// store its Store names, where it names one.
	CommandGoldenReclaim CommandKind = "golden_reclaim"
	// CommandNodeFingerprint asks a host its compatibility fingerprint for an image.
	CommandNodeFingerprint CommandKind = "node_fingerprint"
	// CommandWorkspaceFind asks a host whether a workspace compute's instance exists,
	// and does nothing to it: the question a host that rebooted under a workspace
	// answers with its absence.
	CommandWorkspaceFind CommandKind = "workspace_find"
	// CommandWorkspaceDeliver hands a running workspace's guest what its delivery stage
	// received again, renewed: the next repository token (VersionRepositoryToken, #1001).
	CommandWorkspaceDeliver CommandKind = "workspace_deliver"
	// CommandBrowserLaunch restores a browser golden into a browser session's new VMM and
	// starts its guest engine (#1022, VersionBrowserSessions). A session's VMM is stopped
	// and found by CommandWorkspaceDestroy and CommandWorkspaceFind, which name a compute
	// lease of any kind.
	CommandBrowserLaunch CommandKind = "browser_launch"
	// CommandBrowserSave stops a persisting browser session's browser with its profile
	// saved, and keeps the pack on the node for the plane to read over a
	// StreamBrowserProfile stream (#1023, VersionBrowserContexts). It never destroys the
	// session's VMM, which the plane stops afterwards.
	CommandBrowserSave CommandKind = "browser_save"
	// CommandWorkspaceDestroySaved stops a running workspace's VMM only once its guest, every
	// write to its checkout held, reports the checkout holds nothing that is nowhere else
	// (#1039, VersionWorkspaceCheckout): the removal its owner asked without discard.
	CommandWorkspaceDestroySaved CommandKind = "workspace_destroy_saved"
	// CommandWorkspaceClone asks a running workspace's host what became of the clone of
	// its repository into its checkout (VersionWorkspaceClone, #1150), as its guest says,
	// and does nothing to it.
	CommandWorkspaceClone CommandKind = "workspace_clone"
	// CommandHomesProbe asks a node that attaches EFS homes to prove its tunnel reaches
	// every mount target under billet's check access point's mount-only credential
	// (VersionHomesProbe, #1184), and touches no workspace.
	CommandHomesProbe CommandKind = "homes_probe"
	// CommandGoldenHeld asks a golden build's node, once and briefly, whether its guest is
	// at its hold, and hands an application build's guest its token (VersionApplicationGolden,
	// #518). It captures nothing.
	CommandGoldenHeld CommandKind = "golden_held"
	// CommandBrowserProbe asks a running browser session's engine whether its profile is
	// signed in to a site (VersionBrowserProbe, #1032): it opens the probe's URL in a page
	// of its own and reads which selector matches. It changes nothing but that page, which
	// it closes, and never stops the browser.
	CommandBrowserProbe CommandKind = "browser_probe"
	// CommandBrowserHosts asks a running browser session's engine for the hostnames its
	// requests named, for a session started recording them (VersionBrowserRecordHosts,
	// #1587): it changes nothing, and WorkspaceResult.Hosts carries the engine's record, the
	// guest's word.
	CommandBrowserHosts CommandKind = "browser_hosts"
	// CommandHomeEmpty asks a node that attaches EFS homes to empty one owner's home through
	// that owner's own access point (VersionHomeEmpty, #1465), the home a removal the ledger
	// admitted names: everything under its root removed, within the node's bound, and
	// WorkspaceResult.HomeEmptied says what became of it. It touches no workspace.
	CommandHomeEmpty CommandKind = "home_empty"
	// CommandLostRootDiscard asks a host to discard the root disk of a compute lost with another host of its
	// store (VersionLostRootDiscard, #2336): Compute names it, Store the store it is in, and Generations the
	// suspensions it may carry that the ledger says are finished with. The host refuses while anything has the
	// disk open or was cloned from it, or it carries anything else, and OK is its proof the disk is gone.
	CommandLostRootDiscard CommandKind = "lost_root_discard"
)

// IsWorkspaceCommand reports whether a kind is one of the workspace or golden
// commands, which only a node at VersionWorkspaces is sent.
func IsWorkspaceCommand(k CommandKind) bool {
	switch k {
	case CommandWorkspaceLaunch, CommandWorkspaceSuspend, CommandWorkspaceResume, CommandWorkspaceView,
		CommandWorkspaceReleaseView, CommandWorkspaceFork, CommandWorkspaceDestroy, CommandWorkspaceDiscard,
		CommandGoldenBuild, CommandGoldenCapture, CommandGoldenShare, CommandGoldenFetch,
		CommandGoldenRemove, CommandGoldenDisks, CommandGoldenReclaim, CommandNodeFingerprint,
		CommandWorkspaceFind, CommandWorkspaceDeliver, CommandBrowserLaunch, CommandBrowserSave,
		CommandWorkspaceDestroySaved, CommandWorkspaceClone, CommandHomesProbe, CommandGoldenHeld, CommandBrowserProbe,
		CommandBrowserHosts, CommandHomeEmpty, CommandLostRootDiscard:
		return true
	default:
		return false
	}
}

// WorkspaceCapability is what a node says it can do with workspaces, in its
// registration (VersionWorkspaces).
type WorkspaceCapability struct {
	// Runs says its provider starts workspaces and can now (WorkspaceReady).
	Runs bool `json:"runs,omitempty"`
	// Builds says its provider builds and captures goldens.
	Builds bool `json:"builds,omitempty"`
	// Store is the store its goldens share through, ceph:<fsid>/<pool>.
	Store string `json:"store,omitempty"`
	// DeclaredFSID is the cluster its operator declared its storage in (node.ceph.fsid), from
	// VersionDeclaredStore (#2398): the plane refuses a registration whose Store is in another. Absent, it
	// declares none, and Store is its configuration's word alone.
	DeclaredFSID string `json:"declared_fsid,omitempty"`
	// Suspends says its provider suspends and resumes a workspace, takes a view of its
	// checkout and forks one, the readiness a resume needs among it
	// (provider.WorkspaceSuspender), sent from VersionWorkspaceSuspends (#1070). It counts
	// for suspending only from VersionSealedSuspends (#514), and for forking from
	// VersionWorkspaceSuspends. Absent, a suspend of a workspace on it is refused before
	// anything is recorded, and below VersionWorkspaceForks a view or a fork too.
	Suspends bool `json:"suspends,omitempty"`
	// Forks says its provider takes a view of a workspace's checkout and forks one
	// (provider.WorkspaceForker), from VersionWorkspaceForks (#1150); a provider that
	// suspends forks too, and so sends Suspends alone. A view or a fork is placed on a node
	// that says either; absent both, one of a workspace on it is refused before anything
	// is recorded.
	Forks bool `json:"forks,omitempty"`
	// Browsers says its provider runs browser sessions and can now
	// (provider.BrowserHost's BrowserReady), from VersionBrowserSessions (#1022). Absent,
	// no session is placed on it.
	Browsers bool `json:"browsers,omitempty"`
	// Homes are the credential homes backends it attaches to a workspace's guest, from
	// VersionHomes (#513): each an object, so what a node proves of a backend (its reach,
	// #1154) is a field of its own beside the kind. Absent, it attaches none, and a
	// deployment whose workspaces have homes places none on it.
	Homes []HomeBackend `json:"homes,omitempty"`
	// OwnAddress says whether its node refuses its own public address to every workspace,
	// from VersionOwnAddress (#1437): OwnAddressRefused while it vouches for refusing the
	// one in use, or OwnAddressUnlearned while it learns one and cannot (none learned yet,
	// its probe silent past an hour, or its record unreadable: #1509). Absent, it learns
	// none.
	OwnAddress string `json:"own_address,omitempty"`
	// VolumeBytes is the size its node creates a workspace's checkout at, its
	// node.firecracker.workspace_volume rounded up to a whole MiB as the store creates it, from
	// VersionWorkspaceVolumeBytes (#516), which the plane records on the node. Absent or 0, it
	// says no size, which the plane records as one it cannot tell.
	VolumeBytes int64 `json:"volume_bytes,omitempty"`
	// ColdRunners says its host can start no runner from a snapshot, as one with no
	// node.firecracker.workspace_network cannot, from VersionColdRunners (#2498). Absent, it can, or
	// its node is too old to say.
	ColdRunners bool `json:"cold_runners,omitempty"`
}

// What a capability's OwnAddress says (#1437), spelled as the ledger records them
// (alloc.OwnAddressYes and alloc.OwnAddressCouldNotTell, which a test holds equal).
const (
	OwnAddressRefused   = "yes"
	OwnAddressUnlearned = "could-not-tell"
)

// HomeBackend is one credential homes backend a node attaches.
type HomeBackend struct {
	// Kind is the backend, as server.workspaces.homes.backend names it:
	// config.HomesCephFS or config.HomesEFS.
	Kind string `json:"kind"`
}

// ServesHome reports whether c lists the homes backend kind.
func (c WorkspaceCapability) ServesHome(kind string) bool {
	return slices.ContainsFunc(c.Homes, func(h HomeBackend) bool { return h.Kind == kind })
}

// SnapshotEvidence is a golden's manifest on the wire: what its capture published,
// recorded by the control plane and carried back by every restore (#508).
type SnapshotEvidence struct {
	Deployment  string `json:"deployment"`
	Builder     string `json:"builder"`
	Scope       string `json:"scope"`
	Disk        string `json:"disk"`
	Fingerprint string `json:"fingerprint"`
	Record      string `json:"record"`
	State       string `json:"state"`
	Memory      string `json:"memory"`
}

// GenerationEvidence is what a suspend captured, on the wire.
type GenerationEvidence struct {
	Workspace   string `json:"workspace"`
	Generation  string `json:"generation"`
	Source      string `json:"source"`
	Fingerprint string `json:"fingerprint"`
	Record      string `json:"record"`
	State       string `json:"state"`
	Memory      string `json:"memory"`
	SystemSnap  string `json:"system_snap"`
	VolumeSnap  string `json:"volume_snap"`
}

// WorkspaceCommand is what a workspace or golden command asks, every field meaning
// what its kind reads and nothing for the others.
type WorkspaceCommand struct {
	// Compute is the compute lease the command is about; its instance is
	// billet-<Compute>.
	Compute string `json:"compute,omitempty"`
	// Provider is the backend placement chose, refused by a node that runs another.
	Provider config.ProviderKind `json:"provider,omitempty"`
	// Workspace, Volume and the owner are the workspace a VMM runs.
	Workspace    string `json:"workspace,omitempty"`
	Volume       string `json:"volume,omitempty"`
	Owner        string `json:"owner,omitempty"`
	Organisation string `json:"organisation,omitempty"`
	Repository   string `json:"repository,omitempty"`
	// OwnerID, from VersionForkRefusals, is the owner's GitHub id, which a host records
	// with the VMM it starts and stamps on every view of its checkout, so a fork is given
	// only a view of its own owner's (#1150). Zero is none: a VMM started without one has no
	// view taken of it.
	OwnerID int64 `json:"owner_id,omitempty"`
	// Image, VCPU and Memory are the guest's shape: a golden's, at which every
	// restore of it runs.
	Image  string          `json:"image,omitempty"`
	VCPU   int             `json:"vcpu,omitempty"`
	Memory config.ByteSize `json:"memory,omitempty"`
	// Disk, from VersionGoldenDisk, is a golden build's root size (#1895): its builder's root is
	// cloned at it and its filesystem grown, which every restore of the golden then runs on.
	// Zero is the image's own size.
	Disk config.ByteSize `json:"disk,omitempty"`
	// Snapshot and Golden name a golden and its evidence.
	Snapshot string            `json:"snapshot,omitempty"`
	Golden   *SnapshotEvidence `json:"golden,omitempty"`
	// Scope is what a capture is admitted for.
	Scope string `json:"scope,omitempty"`
	// Generation names a suspension to write, and GenerationEvidence one to resume.
	Generation         string              `json:"generation,omitempty"`
	GenerationEvidence *GenerationEvidence `json:"generation_evidence,omitempty"`
	// GenerationKey, from VersionSealedSuspends, is the workspace's data key a suspend
	// seals its generation's memory and state under and a resume opens them with (#514),
	// base64, and GenerationKeyID the id the ledger knows it by, which the seal binds. Sent
	// on a suspend and a resume alone, a Credential held by pointer, so it renders redacted
	// everywhere but on the wire; a node keeps it only for the command.
	GenerationKey   *Credential `json:"generation_key,omitempty"`
	GenerationKeyID string      `json:"generation_key_id,omitempty"`
	// EndHolders, from VersionSuspendHolders, asks a suspend to end the processes holding its
	// owner's home rather than be refused for them (#514 (d)): its owner's asking, or an operator's.
	EndHolders bool `json:"end_holders,omitempty"`
	// KeepHome, from VersionHomeKept, asks a removal without discard to stop nothing while its
	// owner's home could not be written back (#1182). Only CommandWorkspaceDestroySaved carries it.
	KeepHome *KeepHome `json:"keep_home,omitempty"`
	// View, ViewWorkspace and ViewSnap name a fork's source view, and Branch the
	// branch the fork is left on.
	View          string `json:"view,omitempty"`
	ViewWorkspace string `json:"view_workspace,omitempty"`
	ViewSnap      string `json:"view_snap,omitempty"`
	Branch        string `json:"branch,omitempty"`
	// Generations are a destroyed workspace's generations to discard, or those a lost root may carry
	// (CommandLostRootDiscard).
	Generations []string `json:"generations,omitempty"`
	// KeepVolume, from VersionDiscardKeepVolume, says a discard discards only the generations
	// it names and keeps the workspace's checkout (#1688): a recovery's, whose workspace
	// starts again on it.
	KeepVolume bool `json:"keep_volume,omitempty"`
	// Store is the store a workspace's checkout is in, ceph:<fsid>/<pool>, on its start
	// and its discard from VersionWorkspaceStore (#1085): a node on another refuses
	// either. On a golden's build, share, fetch and fingerprint, and a browser session's start, the store the golden is in
	// (#2397), which a node binds each to; a node from before ignores it and answers as it did.
	Store string `json:"store,omitempty"`
	// RootHeld, from VersionGoldenRootHold, says a golden build's node holds its root to RootReserved bytes and
	// to the store Store names, refusing before anything is cloned a root past it or another store (#516 stage
	// 4c).
	RootHeld     bool  `json:"root_held,omitempty"`
	RootReserved int64 `json:"root_reserved,omitempty"`
	// Builders are the golden families a reclaim removes.
	Builders []string `json:"builders,omitempty"`
	// Network is a workspace's egress list and preview ports, which every launch,
	// fork and resume carries from VersionWorkspaceNetwork and a node refuses one
	// without (#976).
	Network *WorkspaceNetwork `json:"network,omitempty"`
	// Deliveries are what is handed to a workspace's guest at its delivery stage, the
	// one place a credential or a secret reaches it (#976): a credential home and model
	// credentials (#513), a repository token (#1001), workspace secrets (#1008). Each
	// kind's issue adds its own fields to WorkspaceDelivery, and its delivery to the
	// guest only after the fork is recorded proved unique and released (#938), since what
	// a fork is given before then every fork of its golden could read. A launch, a fork, a
	// resume and a deliver carry them; the plane, the node and the guest each refuse a
	// kind they do not define (WorkspaceDelivery.Check). The repository token is the one
	// kind defined (VersionRepositoryToken).
	Deliveries WorkspaceDeliveries `json:"deliveries,omitempty"`
	// Name is the workspace's name on a launch, fork or resume, from VersionHomes: what its
	// agent's Remote Control session is titled. AgentConversation is the agent's
	// conversation, its id always billet's (#1037), from VersionHomes, and AgentResume says
	// a start resumes it rather than beginning a new one under that id; AgentResume is
	// refused without a conversation. None is a credential.
	Name              string `json:"name,omitempty"`
	AgentConversation string `json:"agent_conversation,omitempty"`
	AgentResume       bool   `json:"agent_resume,omitempty"`
	// AgentPrompt is what a scheduled workspace's agent is asked to do when its
	// conversation begins (VersionAgentPrompt, #1321), and AgentPermissionMode how it asks
	// for a tool's permission, empty for Claude Code's own default. Only a create's launch
	// carries them, beside a conversation it begins, never a resume's: a conversation is
	// asked once (CheckAgentTask). The prompt is the owner's words, never a credential, and
	// never logged whole.
	AgentPrompt         string `json:"agent_prompt,omitempty"`
	AgentPermissionMode string `json:"agent_permission_mode,omitempty"`
	// Home is the home a destroy's or a removal's node lets go of once the VMM is proved
	// gone, from VersionHomes: its backend, its owner and, for EFS, its access point, never
	// a credential (HomeDelivery.CheckNamed). On a destroy or a removal without discard only.
	Home *HomeDelivery `json:"home,omitempty"`
	// Application is the application a golden_build brings up in its guest
	// (VersionApplicationGolden, #518), and golden_held's and golden_capture's of the same
	// build: absent, a golden of its image alone. A node captures a build its jail records
	// with an application only from a golden_capture naming the same one.
	Application *GoldenApplication `json:"application,omitempty"`
	// BrowserSession is the session a workspace_destroy of a browser session's compute stops
	// (VersionBrowserTeardown, #1138): a node whose backend can hold its teardown to it destroys
	// only that session's fork. Empty on any other command, and on a destroy of any other compute.
	BrowserSession string `json:"browser_session,omitempty"`
	// BrowserGolden says a golden_build builds a browser golden (VersionChromeCheck, #1109), whose guest
	// checks Chrome's directory at its hold. A node below the version ignores it and builds the
	// golden unchecked.
	BrowserGolden bool `json:"browser_golden,omitempty"`
	// ClearedTokens is what an application build's golden_capture clears (#518): every
	// token its node reported pushed to the guest, each proved revoked at GitHub or, the
	// controller says, past its expiry. A node captures such a build only when every token
	// its jail records is among them, and one cleared by expiry only once it is past that
	// expiry on the node's own clock too. Never logged.
	ClearedTokens []ClearedToken `json:"cleared_tokens,omitempty"`
	// Clone is a workspace's launch asking its guest to clone the workspace's repository
	// into its checkout at its owner's ref (VersionWorkspaceClone, #1150): only a create's
	// launch carries it, never a fork's, a resume's or a browser session's.
	Clone *WorkspaceClone `json:"clone,omitempty"`
	// Browser is what a browser session's launch starts in its guest
	// (CommandBrowserLaunch, VersionBrowserSessions): its engine's identity, and whether
	// the engine learns the guest's own fields.
	Browser *BrowserStart `json:"browser,omitempty"`
	// HomeProbe is what a CommandHomesProbe proves the node's tunnel with
	// (VersionHomesProbe): billet's check access point and its mount-only credential.
	// Only that command carries it.
	HomeProbe *HomeProbe `json:"home_probe,omitempty"`
	// HomeEmpty is the home a CommandHomeEmpty empties (VersionHomeEmpty, #1465): its owner's
	// access point and a credential minted for it alone. Only that command carries it.
	HomeEmpty *HomeEmpty `json:"home_empty,omitempty"`
}

// HomeEmpty is an owner's EFS home as a removal empties it (#1465): the file system, its
// mount targets, the owner's own access point and a credential its session policy confines
// to that access point, which the file system's policy lets reach nothing else.
type HomeEmpty struct {
	EFS *EFSHomeDelivery `json:"efs"`
	// NotAfter is when the node stops emptying, on the plane's clock, and a command it takes at or
	// after it is refused unstarted: the plane records it before it sends the command, so no
	// emptying is running past the window its removal's abandonment waits out.
	NotAfter time.Time `json:"not_after"`
}

// LogValue renders a home to empty without its credential.
func (h HomeEmpty) LogValue() slog.Value {
	if h.EFS == nil {
		return slog.GroupValue()
	}

	return slog.GroupValue(slog.Any("efs", *h.EFS))
}

// Check refuses a home a node could not empty as written. Its words name a field, never a
// credential.
func (h HomeEmpty) Check() error {
	switch {
	case h.EFS == nil:
		return errors.New("a home to empty names no EFS file system")
	case h.NotAfter.IsZero():
		return errors.New("a home to empty does not say when its emptying ends")
	}

	return h.EFS.check()
}

// What became of a home a node was asked to empty (HomeEmptied.Outcome): a closed set.
const (
	// HomeEmptyDone is a home whose root was read back holding nothing.
	HomeEmptyDone = "emptied"
	// HomeEmptyPartial is a home whose emptying ran out of its bound with more left: asked
	// again, it goes on.
	HomeEmptyPartial = "partial"
	// HomeEmptyStuck is a home holding an entry the node could not remove, which asked again
	// it would not either.
	HomeEmptyStuck = "stuck"
)

// HomeEmptiedAnswer is what a node answers a CommandHomeEmpty (#1465): one outcome of the
// closed set, and how many entries it removed. Anything the node could not tell (its
// tunnel, its mount, a read of the root) is the command's error, never an outcome.
type HomeEmptiedAnswer struct {
	Outcome string `json:"outcome"`
	Removed int64  `json:"removed"`
}

// Check refuses an answer outside the closed set.
func (a HomeEmptiedAnswer) Check() error {
	switch {
	case a.Outcome != HomeEmptyDone && a.Outcome != HomeEmptyPartial && a.Outcome != HomeEmptyStuck:
		return errors.New("a home's emptying answered an outcome billet does not define")
	case a.Removed < 0:
		return errors.New("a home's emptying answered a count below none")
	}

	return nil
}

// HomeProbe is a node's tunnel's proof as the plane asks it: the deployment's EFS file
// system, its mount targets, billet's own check access point and a credential that may
// mount it and write nothing (#1184).
type HomeProbe struct {
	EFS *EFSHomeDelivery `json:"efs"`
}

// LogValue renders a probe without its credential: a JSON handler given the probe itself
// would otherwise write the wire's encoding, which carries it.
func (p HomeProbe) LogValue() slog.Value {
	if p.EFS == nil {
		return slog.GroupValue()
	}

	return slog.GroupValue(slog.Any("efs", *p.EFS))
}

// Check refuses a probe a node could not make as written. Its words name a field, never a
// credential.
func (p HomeProbe) Check() error {
	if p.EFS == nil {
		return errors.New("a home probe names no EFS file system")
	}

	return p.EFS.check()
}

// The outcomes a mount target's probe is answered with (HomeProbeTarget.Reason): a closed
// set, so nothing a target or the network wrote reaches the plane.
const (
	// ProbeReached is a target that answered an NFS NULL call over the tunnel's TLS.
	ProbeReached = "reached"
	// ProbeUnreachable is a target no TCP connection reached.
	ProbeUnreachable = "unreachable"
	// ProbeTLS is a target whose TLS handshake failed.
	ProbeTLS = "tls"
	// ProbeRefused is a target that answered the NULL call with anything but success.
	ProbeRefused = "refused"
	// ProbeTimeout is a target that did not finish within the probe's bound.
	ProbeTimeout = "timeout"
)

// HomeProbeTarget is one mount target's outcome.
type HomeProbeTarget struct {
	// Target is the mount target's IPv4 address, one the probe named.
	Target string `json:"target"`
	// Outcome is one of the Probe* outcomes.
	Outcome string `json:"outcome"`
}

// CheckProbes refuses a node's answer that is not one outcome from the closed set for each
// target the probe named, in its order.
func CheckProbes(asked []string, got []HomeProbeTarget) error {
	if len(got) != len(asked) {
		return fmt.Errorf("the probe named %d mount targets, and the node answered %d", len(asked), len(got))
	}

	for i, g := range got {
		switch {
		case g.Target != asked[i]:
			return fmt.Errorf("the node answered mount target %d for another address than the probe named", i)
		case g.Outcome != ProbeReached && g.Outcome != ProbeUnreachable && g.Outcome != ProbeTLS &&
			g.Outcome != ProbeRefused && g.Outcome != ProbeTimeout:
			return fmt.Errorf("the node answered mount target %s with an outcome billet does not define", g.Target)
		}
	}

	return nil
}

// WorkspaceClone is a create's clone on the wire: the ref its owner asked for, empty for
// the repository's default branch. The repository is the workspace's own.
type WorkspaceClone struct {
	Ref string `json:"ref"`
	// Setup, from VersionWorkspaceSetup, asks the guest to run its repository's setup once
	// the checkout is cloned (#1588): what its .billet/golden.yaml declares, as the
	// workspace's account, in the workspace's own network. Only a launch from the
	// deployment's base golden asks it.
	Setup bool `json:"setup,omitempty"`
}

// CloneOutcome is what became of a workspace's clone, as its guest says
// (guestclone.Outcome): its State (pending, cloned or refused), a refusal's Reason from
// the guest's closed set, and the Commit a cloned checkout holds. GoldenPredates is a
// guest whose golden predates the clone, which never answers; NotAsked is a VMM its
// host never asked to clone. The guest's word, and it decides nothing.
type CloneOutcome struct {
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	Commit         string `json:"commit,omitempty"`
	GoldenPredates bool   `json:"golden_predates,omitempty"`
	NotAsked       bool   `json:"not_asked,omitempty"`
}

// BrowserStart is a browser session's start on the wire (#1022).
type BrowserStart struct {
	// Session names the session, which its namespace is named for too.
	Session string `json:"session"`
	// Identity is the engine's identity (guestbrowser.Identity) as one JSON object in a
	// string: whole when it is pinned, its chosen fields alone when Learn. A string, so
	// nothing on the wire reads it but the node, which decodes it strictly.
	Identity string `json:"identity"`
	// Learn asks the engine to read the guest's fields from its page. SAID, NEVER
	// INFERRED from fields left empty, so a pinned start (#1023's contexts) never becomes
	// one that learns.
	Learn bool `json:"learn,omitempty"`
	// Open is a session whose egress was said open before VersionBrowserPublic, which a
	// plane at it never sends: from it a session's start names its network instead
	// (WorkspaceCommand.Network, Public, with the operator's deny list), and an older node
	// refuses a start that does. A node at it runs a start said Open as a full workspace's
	// egress with no deny list, never open, and refuses one that says both or neither. A
	// list is not offered: the one a workspace takes adds GitHub's runner endpoints.
	Open bool `json:"open,omitempty"`
	// Profile is a saved profile the start restores (#1023, VersionBrowserContexts),
	// which the plane pushed to the node first over a StreamBrowserProfile stream and the
	// node verified: absent, the browser starts from a fresh one. A node holding no
	// verified profile of this size and digest for the session refuses the start
	// (BrowserProfileAbsent), and the plane pushes it again.
	Profile *BrowserProfile `json:"profile,omitempty"`
	// Launch is the engine's launch a save stops (CommandBrowserSave, from
	// VersionBrowserContexts), as the session's start recorded it: a node process that
	// replaced the one that started it asks the engine for that launch's pack, which a stop
	// already made keeps for it. Only a save carries it.
	Launch string `json:"launch,omitempty"`
	// SaveWithin is the time, in milliseconds, left to a save's bound when the plane sent it
	// (CommandBrowserSave, from VersionBrowserContexts): the node holds the engine's stop to
	// it, so a save the plane will have given up on never holds the node's command loop. Only
	// a save carries it; zero is no bound of the plane's.
	SaveWithin int64 `json:"save_within_ms,omitempty"`
	// Probe is a signed-in probe (CommandBrowserProbe, from VersionBrowserProbe, #1032), of
	// the launch Launch names; only a probe carries it.
	Probe *BrowserProbe `json:"probe,omitempty"`
	// RecordHosts asks a start to record the hostnames the session's requests name (#1587,
	// VersionBrowserRecordHosts); only a start carries it. An engine too old to record is
	// started without it, and the start's answer says so (BrowserStarted.HostsUnrecorded).
	RecordHosts bool `json:"record_hosts,omitempty"`
	// EgressProbe asks a start to measure the session's egress address (#1565,
	// VersionBrowserEgressProbe): the node dials it from the session's network namespace
	// before the guest exists. Only a start carries it; absent, the session's address is
	// unknown.
	EgressProbe *EgressProbe `json:"egress_probe,omitempty"`
	// StrictEgress is a strict context's session (#1565, VersionBrowserStrictEgress): its start is
	// refused before its guest's egress opens unless its EgressProbe is answered recorded and
	// matching its context's pin, a start carrying no probe among them.
	StrictEgress bool `json:"strict_egress,omitempty"`
	// Passkeys asks a start whether its Chrome refuses passkeys (#2452, VersionBrowserPasskeys),
	// once its engine has started it; only a start carries it. Its golden's other forks run the same
	// Chrome, so the plane asks only while the golden records no answer.
	Passkeys bool `json:"passkeys,omitempty"`
	// PasskeysRound is the golden's round Passkeys is asked in, which an operator's recheck moves: a
	// node repeats the answer it gave only within its round, and asks its engine again in another.
	PasskeysRound int64 `json:"passkeys_round,omitempty"`
}

// EgressProbe is where a session's start measures its egress (#1565): the edge's probe URL,
// https, verified by the system's roots, and the session's probe, a bearer credential whose
// only power is to record that session's address once. It never reaches the guest.
type EgressProbe struct {
	URL   string      `json:"url"`
	Probe *Credential `json:"probe"`
}

// BrowserProbe is a signed-in probe on the wire (#1032): the page the engine opens, the
// two selectors it reads, and how long it may take, in milliseconds. The node holds it to
// the engine's grammar (guestbrowser.CheckProbe) before anything is asked.
type BrowserProbe struct {
	URL       string `json:"url"`
	SignedIn  string `json:"signed_in"`
	SignedOut string `json:"signed_out"`
	Within    int64  `json:"within_ms"`
}

// BrowserProbed is what a signed-in probe answered (CommandBrowserProbe): signed_in,
// signed_out, or unknown with a reason, each from a closed set (guestbrowser.ProbeResult
// and ProbeReason). not_offered is a reason of the node's own: an engine older than the
// probe, which no asking again changes. It is the guest's word, and decides nothing but
// the keep-alive it is for.
type BrowserProbed struct {
	Answer string `json:"answer"`
	Reason string `json:"reason,omitempty"`
}

// ProbeNotOffered is BrowserProbed.Reason for a session whose engine does not know the
// probe.
const ProbeNotOffered = "not_offered"

// BrowserProfile is a saved browser profile on the wire: a pack's size and its SHA-256,
// never its bytes, which travel over a StreamBrowserProfile stream.
type BrowserProfile struct {
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

// MaxProfile is the largest pack a profile is, the guest engine's own bound
// (guestbrowser.MaxPack, held equal by a test).
const MaxProfile = 256 << 20

// ValidProfile says p names a pack the engine could have made: 1 to MaxProfile bytes,
// and a SHA-256 of 64 lowercase hexadecimal digits.
func ValidProfile(p BrowserProfile) bool {
	return p.Size > 0 && p.Size <= MaxProfile && len(p.Digest) == 64 &&
		strings.Trim(p.Digest, "0123456789abcdef") == ""
}

// BrowserSaved is what a browser session's save answers (CommandBrowserSave): the pack
// the node keeps for the plane to read, or that the engine kept nothing new.
type BrowserSaved struct {
	// Profile is the pack's size and SHA-256, absent when NothingKept.
	Profile *BrowserProfile `json:"profile,omitempty"`
	// NothingKept says the engine proved its save kept nothing new (a browser that exited
	// on its own, a pack that could not be made whole): asking again changes nothing, and
	// the context's READY version is kept.
	NothingKept bool `json:"nothing_kept,omitempty"`
}

// BrowserStarted is what a browser session's start answers.
type BrowserStarted struct {
	// Launch is the engine's launch, which a stop names.
	Launch string `json:"launch"`
	// Product is what Chrome reported, as "Chrome/<build>".
	Product string `json:"product"`
	// Identity is the identity the engine verified, as one JSON object in a string; a
	// learned one's guest fields are the guest's report.
	Identity string `json:"identity"`
	// RestoreMillis is how long the restore took to a released fork, and StartMillis how
	// long from then to the engine's answer, both of this command: the session's start
	// time, measured (#1022). A launch asked again that found its fork and its start
	// answers what this asking took, which is not the session's start.
	RestoreMillis int64 `json:"restore_ms,omitempty"`
	StartMillis   int64 `json:"start_ms,omitempty"`
	// HostsUnrecorded is a start asked to record its hostnames whose engine could not
	// (HostsUnrecordedEngineTooOld, #1587), started without; empty otherwise.
	HostsUnrecorded string `json:"hosts_unrecorded,omitempty"`
	// Passkeys is what a start that was asked whether its Chrome refuses passkeys found (#2452):
	// BrowserPasskeysRefused, BrowserPasskeysNotRefused or BrowserPasskeysEngineTooOld; empty for
	// could-not-tell, and for a start not asked.
	Passkeys string `json:"passkeys,omitempty"`
}

// Whether a session's Chrome refuses passkeys (BrowserStarted.Passkeys, #2452), a closed set this
// version fixes.
const (
	BrowserPasskeysRefused    = "refused"
	BrowserPasskeysNotRefused = "not_refused"
	// BrowserPasskeysEngineTooOld is an engine that cannot be asked, whose golden is from before it.
	BrowserPasskeysEngineTooOld = "engine_too_old"
)

// WorkspaceDeliveries are a command's deliveries. A named list so a list logged whole
// renders by its kinds (LogValue): slog's JSON handler encodes a plain slice with
// encoding/json, which writes each delivery's credential as the wire does.
type WorkspaceDeliveries []WorkspaceDelivery

// Kinds are the deliveries' kinds, in order.
func (ds WorkspaceDeliveries) Kinds() []string {
	kinds := make([]string, 0, len(ds))
	for _, d := range ds {
		kinds = append(kinds, d.Kind)
	}

	return kinds
}

// LogValue renders the deliveries by their kinds alone.
func (ds WorkspaceDeliveries) LogValue() slog.Value { return slog.AnyValue(ds.Kinds()) }

// Has reports whether one of ds is of kind.
func (ds WorkspaceDeliveries) Has(kind string) bool {
	for _, d := range ds {
		if d.Kind == kind {
			return true
		}
	}

	return false
}

// LogValue renders a workspace command by the ids it names and the kinds it delivers,
// never what it delivers: slog's JSON handler encodes a struct with encoding/json, which
// writes a delivery's credential as the wire does.
func (c WorkspaceCommand) LogValue() slog.Value {
	return slog.GroupValue(slog.String("compute", c.Compute), slog.String("workspace", c.Workspace),
		slog.Any("deliveries", c.Deliveries.Kinds()), slog.Bool("home", c.Home != nil),
		slog.Bool("home_probe", c.HomeProbe != nil), slog.Bool("home_empty", c.HomeEmpty != nil))
}

// DeliveryRepositoryToken is a workspace's repository token (#1001, ADR-017): an
// installation token of its target's workspaces App for its one repository, which the
// guest's credential helper hands git. Repository, Token and ExpiresAt carry it.
const DeliveryRepositoryToken = "repository-token"

// DeliveryGoldenBuildToken is a golden build's token (#518): an installation token of the
// repository's workspaces App for its contents, read, and nothing else, which the build's
// guest clones the commit its golden was admitted at with. It is handed to the guest's root
// receiver, never its metadata, only with golden_held for a build that carries an
// application, and revoked, proved at GitHub, before the guest is captured. Repository,
// Token and ExpiresAt carry it, as a repository token's do.
const DeliveryGoldenBuildToken = "golden-build-token"

// DeliveryWorkspaceSecrets is a workspace's secrets (#1008, ADR-043): the set its
// controller resolved for it, which the node pushes to the guest's receiver over vsock
// once the fork is recorded proved unique and released. Secrets carries it.
const DeliveryWorkspaceSecrets = "workspace-secrets"

// DeliveryHome is a workspace's owner's credential home (#513, #1176): its backend and
// its owner by GitHub's ids, and for an EFS home the access point and the credential the
// node's tunnel mounts it with. The node attaches it and hands the guest only what it
// mounts, once the fork is recorded proved unique and released. Home carries it.
const DeliveryHome = "home"

// HomeDelivery is a workspace's home as a delivery carries it.
type HomeDelivery struct {
	// Backend is config.HomesCephFS or config.HomesEFS.
	Backend string `json:"backend"`
	// Owner is whose home it is, by GitHub's numeric ids: never a login.
	Owner HomeOwner `json:"owner"`
	// EFS is an EFS home's, required for config.HomesEFS and refused otherwise.
	EFS *EFSHomeDelivery `json:"efs,omitempty"`
	// Ceph is a cephfs home's subvolume and the key its compute mounts it with, which the
	// control plane provisioned (VersionPlaneHomes, #1157): required for config.HomesCephFS
	// at a start and refused on anything a destroy or a removal names.
	Ceph *CephHomeDelivery `json:"ceph,omitempty"`
	// Persist are the directories under the workspace account's ~ the home keeps, from
	// VersionHomePersist (#1339): server.workspaces.homes.persist, held to
	// config.CheckHomePersist, on a launch or a fork alone, and refused on anything a destroy
	// or a removal names.
	Persist []string `json:"persist,omitempty"`
}

// CephHomeDelivery is what a guest needs to mount its owner's CephFS home (#513, #1157):
// the cluster by its fsid and msgr2 monitors, the volume, the subvolume's path, and the
// cephx entity and key the control plane authorized for this one compute and proved
// confined to that subvolume. The node hands it to the guest's root receiver and keeps
// no copy; nothing the node holds can make or revoke another.
type CephHomeDelivery struct {
	FSID string `json:"fsid"`
	// Monitors are the cluster's msgr2 monitor addresses, IPv4 address and port, which the
	// node holds to its own node.ceph.homes.public_network.
	Monitors []string `json:"monitors"`
	FS       string   `json:"fs"`
	Path     string   `json:"path"`
	Entity   string   `json:"entity"`
	// Key is the entity's cephx secret, a Credential held by pointer, so it renders
	// redacted everywhere but on the wire.
	Key *Credential `json:"key"`
}

// HomeOwner is a home's owner by GitHub's numeric ids.
type HomeOwner struct {
	Org  int64 `json:"org"`
	User int64 `json:"user"`
}

// EFSHomeDelivery is what a node's tunnel needs to mount an owner's EFS home (#1177,
// #1178): the file system, its region and mount targets, the owner's access point and
// the uid it forces, and a credential the control plane minted for that one access
// point. The node holds the credential in memory only and never hands it to the guest.
type EFSHomeDelivery struct {
	FileSystem string `json:"file_system"`
	Region     string `json:"region"`
	// AccessPoint is the access point's id, and AccessPointARN its ARN, which the
	// credential's session policy names.
	AccessPoint    string `json:"access_point"`
	AccessPointARN string `json:"access_point_arn"`
	// MountTargets are the file system's available mount targets' addresses, IPv4, in the
	// order the node tries them.
	MountTargets []string `json:"mount_targets"`
	// UID is the uid the access point forces, and its gid.
	UID int64 `json:"uid"`
	// AccessKeyID, SecretAccessKey and SessionToken are the credential, and ExpiresAt
	// when STS stops accepting it. The secret and the token are Credentials, held by
	// pointer, so they render redacted everywhere but on the wire.
	AccessKeyID     string      `json:"access_key_id"`
	SecretAccessKey *Credential `json:"secret_access_key"`
	SessionToken    *Credential `json:"session_token"`
	ExpiresAt       time.Time   `json:"expires_at"`
}

// The bounds a home's delivery is held to.
const (
	maxMountTargets = 16
	maxHomeField    = 256
)

var (
	homeFileSystemRe  = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	homeAccessPointRe = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)
	homeRegionRe      = regexp.MustCompile(`^[a-z]{2,}(-[a-z]+)+-\d+$`)
	homeAccessKeyRe   = regexp.MustCompile(`^[A-Z0-9]{16,128}$`)
	// homeAccessPointARNRe is an access point's ARN whole, its region captured: the one a
	// credential's session policy names.
	homeAccessPointARNRe = regexp.MustCompile(
		`^arn:aws(-cn|-us-gov)?:elasticfilesystem:([a-z]{2,}(-[a-z]+)+-\d+):\d{12}:access-point/(fsap-[0-9a-f]{8,40})$`)
)

// Check refuses a home a node could not attach as written. Its words name a field,
// never a credential.
func (h HomeDelivery) Check() error {
	if h.Owner.Org <= 0 || h.Owner.User <= 0 {
		return errors.New("a home's owner is not a GitHub organisation and user by positive ids")
	}

	if err := config.CheckHomePersist(h.Persist); err != nil {
		return fmt.Errorf("a home's persisted directories: %w", err)
	}

	switch h.Backend {
	case config.HomesCephFS:
		switch {
		case h.EFS != nil:
			return errors.New("a cephfs home carries an EFS home's fields")
		case h.Ceph == nil:
			// A HOME WITH NO KEY IS ONE ONLY A NODE THAT PROVISIONS COULD ATTACH, which none
			// does from VersionPlaneHomes (#1157).
			return fmt.Errorf("a cephfs home carries no subvolume or key, which the control plane provisions from "+
				"protocol %d; upgrade the control plane", VersionPlaneHomes)
		}

		return h.Ceph.check()
	case config.HomesEFS:
		switch {
		case h.EFS == nil:
			return errors.New("an EFS home carries no access point or credential")
		case h.Ceph != nil:
			return errors.New("an EFS home carries a cephfs home's fields")
		}

		return h.EFS.check()
	default:
		return fmt.Errorf("a home of backend %q, which nothing defines", boundedKind(h.Backend))
	}
}

func (e EFSHomeDelivery) check() error {
	switch {
	case !homeFileSystemRe.MatchString(e.FileSystem):
		return errors.New("an EFS home's file system is not one")
	case !homeRegionRe.MatchString(e.Region):
		return errors.New("an EFS home's region is not an AWS region")
	case !homeAccessPointRe.MatchString(e.AccessPoint):
		return errors.New("an EFS home's access point is not one")
	case !accessPointARNNames(e.AccessPointARN, e.AccessPoint, e.Region):
		return errors.New("an EFS home's access point ARN is not its access point's, in its region")
	case len(e.MountTargets) == 0 || len(e.MountTargets) > maxMountTargets:
		return fmt.Errorf("an EFS home names %d mount targets, and it needs 1 to %d", len(e.MountTargets),
			maxMountTargets)
	case e.UID <= 0:
		return errors.New("an EFS home's uid is not positive")
	case !homeAccessKeyRe.MatchString(e.AccessKeyID):
		return errors.New("an EFS home's credential has no access key id")
	case e.SecretAccessKey == nil || *e.SecretAccessKey == "" || len(*e.SecretAccessKey) > maxHomeField:
		return errors.New("an EFS home's credential has no secret")
	case e.SessionToken == nil || *e.SessionToken == "" || len(*e.SessionToken) > 4*maxDeliveredToken:
		return errors.New("an EFS home's credential has no session token, or one longer than STS mints")
	case e.ExpiresAt.IsZero():
		return errors.New("an EFS home's credential does not say when it expires")
	}

	for _, mt := range e.MountTargets {
		addr, err := netip.ParseAddr(mt)
		if err != nil || !addr.Is4() {
			return errors.New("an EFS home's mount target is not an IPv4 address")
		}
	}

	return nil
}

var (
	// homeFSIDRe is a cluster's fsid as `ceph fsid` prints it.
	homeFSIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// homeCephTokenRe is a volume or an entity that is one token of the kernel client's
	// mount source, as the guest's document holds it (agentauth.Home.Validate).
	homeCephTokenRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// The bounds a cephfs home is held to, as the guest's document holds them: a cluster's
// odd handful of monitors, and a cephx secret, which decodes to 28 bytes.
const (
	maxHomeMonitors = 16
	cephxKeyBytes   = 28
)

func (c CephHomeDelivery) check() error {
	switch {
	case !homeFSIDRe.MatchString(c.FSID):
		return errors.New("a cephfs home's fsid is not a cluster's")
	case len(c.Monitors) == 0 || len(c.Monitors) > maxHomeMonitors:
		return fmt.Errorf("a cephfs home names %d monitors, and it needs 1 to %d", len(c.Monitors), maxHomeMonitors)
	case !homeCephTokenRe.MatchString(c.FS):
		return errors.New("a cephfs home's volume is not one token of a mount source")
	case !homeCephTokenRe.MatchString(c.Entity):
		return errors.New("a cephfs home's entity is not one token of a mount source")
	case !strings.HasPrefix(c.Path, "/volumes/") || path.Clean(c.Path) != c.Path ||
		strings.ContainsAny(c.Path, "\x00,\n") || len(c.Path) > 4096:
		return errors.New("a cephfs home's path is not a subvolume's")
	case c.Key == nil:
		return errors.New("a cephfs home carries no key")
	}

	for _, m := range c.Monitors {
		addr, err := netip.ParseAddrPort(m)
		if err != nil || !addr.Addr().Is4() || addr.Port() == 0 {
			return errors.New("a cephfs home's monitor is not an IPv4 address and port")
		}
	}

	raw, err := base64.StdEncoding.Strict().DecodeString(c.Key.Reveal())
	if err != nil || len(raw) != cephxKeyBytes {
		return errors.New("a cephfs home's key is not a cephx secret")
	}

	return nil
}

// LogValue renders a cephfs home by its cluster, volume, path and entity, never its key.
func (c CephHomeDelivery) LogValue() slog.Value {
	return slog.GroupValue(slog.String("fsid", c.FSID), slog.String("fs", c.FS), slog.String("path", c.Path),
		slog.String("entity", c.Entity))
}

// accessPointARNNames reports whether arn is the access point id's, in region.
func accessPointARNNames(arn, id, region string) bool {
	m := homeAccessPointARNRe.FindStringSubmatch(arn)

	return len(m) > 4 && m[4] == id && m[2] == region
}

// CheckNamed refuses a home a destroy or a removal may not name: one Check would refuse
// but for its credential, or one that carries any of a credential, which neither ever does.
func (h HomeDelivery) CheckNamed() error {
	if h.Owner.Org <= 0 || h.Owner.User <= 0 {
		return errors.New("a home's owner is not a GitHub organisation and user by positive ids")
	}

	// A DESTROY'S HOME NAMES NO KEY, whatever its backend: a cephfs home's key is the
	// control plane's to revoke, and never travels where nothing would mount it.
	if h.Ceph != nil {
		return errors.New("a home a destroy names carries a cephfs home's subvolume or key")
	}

	// NOR WHAT A START LINKS: a destroy lets go of a home, and links nothing.
	if len(h.Persist) > 0 {
		return errors.New("a home a destroy names carries persisted directories")
	}

	switch h.Backend {
	case config.HomesCephFS:
		if h.EFS != nil {
			return errors.New("a cephfs home carries an EFS home's fields")
		}

		return nil
	case config.HomesEFS:
		// AN EFS HOME A DESTROY NAMES MAY NAME NO ACCESS POINT: its node lets go of what it
		// attached to the compute, whichever access point that was.
		if h.EFS == nil {
			return nil
		}

		switch {
		case h.EFS.AccessKeyID != "" || h.EFS.SecretAccessKey != nil || h.EFS.SessionToken != nil ||
			!h.EFS.ExpiresAt.IsZero():
			return errors.New("a home a destroy names carries a credential")
		case !homeFileSystemRe.MatchString(h.EFS.FileSystem) || !homeAccessPointRe.MatchString(h.EFS.AccessPoint):
			return errors.New("an EFS home a destroy names is not a file system's access point")
		}

		return nil
	default:
		return fmt.Errorf("a home of backend %q, which nothing defines", boundedKind(h.Backend))
	}
}

// LogValue renders a home by its backend, owner and access point, never its credential.
func (h HomeDelivery) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("backend", h.Backend), slog.Int64("org", h.Owner.Org),
		slog.Int64("user", h.Owner.User)}
	if h.EFS != nil {
		attrs = append(attrs, slog.String("access_point", h.EFS.AccessPoint),
			slog.Time("expires_at", h.EFS.ExpiresAt))
	}

	if h.Ceph != nil {
		attrs = append(attrs, slog.String("entity", h.Ceph.Entity))
	}

	return slog.GroupValue(attrs...)
}

// LogValue renders an EFS home by its access point and expiry, never its credential:
// slog's JSON handler encodes a struct with encoding/json, which writes the credential as
// the wire does.
func (e EFSHomeDelivery) LogValue() slog.Value {
	return slog.GroupValue(slog.String("file_system", e.FileSystem), slog.String("access_point", e.AccessPoint),
		slog.Time("expires_at", e.ExpiresAt))
}

// WorkspaceDelivery is one thing handed to a workspace's guest at its delivery stage:
// its kind, which says how the guest receives it and which issue defines it, and the
// fields that kind reads.
type WorkspaceDelivery struct {
	Kind string `json:"kind"`
	// Repository, Token and ExpiresAt are a repository token's (DeliveryRepositoryToken):
	// the owner/name it reaches, the token, and when GitHub stops accepting it.
	Repository string      `json:"repository,omitempty"`
	Token      *Credential `json:"token,omitempty"`
	ExpiresAt  time.Time   `json:"expires_at,omitzero"`
	// Secrets is a workspace's secrets (DeliveryWorkspaceSecrets), from
	// VersionWorkspaceSecrets: the whole set the guest holds once it is applied, an empty
	// one removing what it held.
	Secrets *SecretSet `json:"secrets,omitempty"`
	// Home is a workspace's owner's credential home (DeliveryHome), from VersionHomes.
	Home *HomeDelivery `json:"home,omitempty"`
}

// SecretSet is a workspace's whole set of secrets as one delivery carries it.
//
// IDENTIFIED BY THE CONTROLLER CLAIM'S EPOCH AND A SEQUENCE the controller allocates per
// compute after the set's read, so a set read later always carries the higher identity,
// a successor's above every set its predecessor sent, and a guest never applies a set
// over a newer one (Newer).
type SecretSet struct {
	Epoch    int64         `json:"epoch"`
	Sequence int64         `json:"sequence"`
	Entries  []SecretEntry `json:"entries"`
}

// SecretEntry is one secret of a set: an environment variable by its name, or a file
// by its declared path (workspacesecret.ParsePath's grammar), and its value.
type SecretEntry struct {
	Target string       `json:"target"`
	Name   string       `json:"name"`
	Value  *SecretBytes `json:"value"`
}

// Newer reports whether s is identified after other.
func (s SecretSet) Newer(other SecretSet) bool {
	if s.Epoch != other.Epoch {
		return s.Epoch > other.Epoch
	}

	return s.Sequence > other.Sequence
}

// LogValue renders a set by its identity and how many entries it holds, never a name's
// value.
func (s SecretSet) LogValue() slog.Value {
	return slog.GroupValue(slog.Int64("epoch", s.Epoch), slog.Int64("sequence", s.Sequence),
		slog.Int("entries", len(s.Entries)))
}

// LogValue renders an entry by its target and name alone.
func (e SecretEntry) LogValue() slog.Value {
	return slog.GroupValue(slog.String("target", e.Target), slog.String("name", e.Name))
}

// Check refuses a set a guest would refuse: an identity that is not one, or entries
// workspacesecret.CheckDelivered refuses. Its words name an entry by its place, never by
// what it holds.
func (s SecretSet) Check() error {
	if s.Epoch <= 0 || s.Sequence <= 0 {
		return errors.New("a set of secrets with no identity")
	}

	set, err := s.Delivered()
	if err != nil {
		return err
	}

	return workspacesecret.CheckDelivered(set)
}

// Delivered is s's entries as workspacesecret judges and the guest receives them.
func (s SecretSet) Delivered() ([]workspacesecret.Delivered, error) {
	if len(s.Entries) > workspacesecret.MaxEntries {
		return nil, fmt.Errorf("a set of %d secrets, more than the %d a workspace receives", len(s.Entries),
			workspacesecret.MaxEntries)
	}

	set := make([]workspacesecret.Delivered, 0, len(s.Entries))

	for i, e := range s.Entries {
		if e.Value == nil || e.Value.B == nil {
			return nil, fmt.Errorf("secret %d carries no value", i)
		}

		set = append(set, workspacesecret.Delivered{Target: workspacesecret.TargetKind(e.Target), Name: e.Name,
			Value: workspacesecret.NewValue(e.Value.Reveal())})
	}

	return set, nil
}

// SecretBytes is a secret's value as the wire carries it: {"b": base64}, an empty value
// an empty string and a value never made null, which Check refuses.
//
// EVERY RENDERING BUT THE WIRE'S IS REDACTED, and its bytes are two pointers deep, as
// workspacesecret.Value's are: fmt prints what it was given with every method off for a
// verb it refuses (%w, %t, %p), following one pointer to a struct and never a second, so
// a SecretBytes held by pointer shows an address where its bytes would be. No method of
// its own encodes it, so the wire's fixtures show what it sends.
type SecretBytes struct {
	B *[]byte `json:"b"`
}

// NewSecretBytes is a copy of value as the wire carries it.
func NewSecretBytes(value []byte) *SecretBytes {
	b := slices.Clone(value)
	if b == nil {
		b = []byte{}
	}

	return &SecretBytes{B: &b}
}

// Reveal is a copy of the value's bytes, nil for a value never made.
func (s SecretBytes) Reveal() []byte {
	if s.B == nil {
		return nil
	}

	return slices.Clone(*s.B)
}

// Len is the value's length, which is not secret.
func (s SecretBytes) Len() int {
	if s.B == nil {
		return 0
	}

	return len(*s.B)
}

// String covers %v and %s.
func (SecretBytes) String() string { return redactedSecret }

// GoString covers %#v.
func (SecretBytes) GoString() string { return redactedSecret }

// Format catches every other verb fmt consults a method for.
func (SecretBytes) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, redactedSecret); err != nil {
		return
	}
}

// LogValue is the slog-safe rendering.
func (SecretBytes) LogValue() slog.Value { return slog.StringValue(redactedSecret) }

// redactedSecret is how a secret's value renders anywhere but the wire.
const redactedSecret = "[redacted]"

// maxDeliveredToken bounds a delivered token, as the guest's document does.
const maxDeliveredToken = 4096

// Check refuses a delivery of a kind nothing defines, or one missing what its kind
// reads. It judges the shape alone (the guest's document checks the credential where
// it is made) and its words quote none of it.
func (d WorkspaceDelivery) Check() error {
	switch d.Kind {
	case DeliveryRepositoryToken:
		switch {
		case d.Repository == "":
			return errors.New("a repository token's delivery names no repository")
		case d.Token == nil || *d.Token == "" || len(*d.Token) > maxDeliveredToken:
			return errors.New("a repository token's delivery carries no token, or one longer than GitHub mints")
		case !printableToken(string(*d.Token)):
			return errors.New("a repository token's delivery carries a token with a space, a control character " +
				"or a byte outside ASCII, which git could not be given")
		case d.ExpiresAt.IsZero():
			return errors.New("a repository token's delivery does not say when it expires")
		case d.Secrets != nil:
			return errors.New("a repository token's delivery carries a set of secrets")
		case d.Home != nil:
			return errors.New("a repository token's delivery carries a home")
		}

		return nil
	case DeliveryGoldenBuildToken:
		switch {
		case d.Repository == "":
			return errors.New("a golden build's token names no repository")
		case d.Token == nil || *d.Token == "" || len(*d.Token) > maxDeliveredToken:
			return errors.New("a golden build's token carries no token, or one longer than GitHub mints")
		case !printableToken(string(*d.Token)):
			return errors.New("a golden build's token has a space, a control character or a byte outside " +
				"ASCII, which git could not be given")
		case d.ExpiresAt.IsZero():
			return errors.New("a golden build's token does not say when it expires")
		case d.Secrets != nil || d.Home != nil:
			return errors.New("a golden build's token carries another kind's fields")
		}

		return nil
	case DeliveryWorkspaceSecrets:
		switch {
		case d.Secrets == nil:
			return errors.New("a secrets delivery carries no set")
		case d.Repository != "" || d.Token != nil || !d.ExpiresAt.IsZero():
			return errors.New("a secrets delivery carries a repository token's fields")
		case d.Home != nil:
			return errors.New("a secrets delivery carries a home")
		}

		return d.Secrets.Check()
	case DeliveryHome:
		switch {
		case d.Home == nil:
			return errors.New("a home's delivery carries no home")
		case d.Repository != "" || d.Token != nil || !d.ExpiresAt.IsZero() || d.Secrets != nil:
			return errors.New("a home's delivery carries another kind's fields")
		}

		return d.Home.Check()
	default:
		return fmt.Errorf("a delivery of kind %q, which nothing defines", boundedKind(d.Kind))
	}
}

// LogValue renders a delivery by its kind, repository and expiry, never its credential.
func (d WorkspaceDelivery) LogValue() slog.Value {
	return slog.GroupValue(slog.String("kind", d.Kind), slog.String("repository", d.Repository),
		slog.Time("expires_at", d.ExpiresAt))
}

// printableToken says a token is printable ASCII with no space, as git's credential
// protocol carries one on a line of its own.
func printableToken(tok string) bool {
	for i := range len(tok) {
		if tok[i] <= ' ' || tok[i] >= 0x7f {
			return false
		}
	}

	return true
}

// boundedKind is a kind as an error may name it: short, since it is the sender's.
func boundedKind(kind string) string {
	const most = 40
	if len(kind) > most {
		return kind[:most] + "..."
	}

	return kind
}

// Credential is a secret the wire carries to a node: a workspace's repository token.
//
// EVERY RENDERING BUT THE WIRE'S IS REDACTED: String, GoString, Format and LogValue, on
// value receivers, so a credential reached through any field of a command prints
// "[redacted]". AND IT IS HELD BY POINTER (WorkspaceDelivery.Token), never as a value: a
// verb fmt refuses (%p, %w, %t) turns every method off and prints what it was given as
// it is, which for a string is the secret (measured 2026-12-01: a named string printed
// `%!p(nodeapi.Credential=<the token>)`), and for a pointer, at any depth, an address.
// encoding/json writes the string the pointer holds, because it is the wire's encoding
// and the node needs the value, as JITResponse.Config does; so Command,
// WorkspaceCommand, WorkspaceDelivery and WorkspaceDeliveries each render themselves to
// slog without it, since slog's JSON handler encodes what has no LogValue with
// encoding/json.
type Credential string

// NewCredential is secret as the wire carries it, nil for none.
func NewCredential(secret string) *Credential {
	if secret == "" {
		return nil
	}

	c := Credential(secret)

	return &c
}

// Reveal is the credential, for the one conversion into what the guest reads.
func (c Credential) Reveal() string { return string(c) }

func (c Credential) redacted() string {
	if c == "" {
		return ""
	}

	return "[redacted]"
}

// String covers %v and %s.
func (c Credential) String() string { return c.redacted() }

// GoString covers %#v.
func (c Credential) GoString() string { return c.redacted() }

// Format catches every other verb fmt consults a method for.
func (c Credential) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, c.redacted()); err != nil {
		return
	}
}

// LogValue is the slog-safe rendering.
func (c Credential) LogValue() slog.Value { return slog.StringValue(c.redacted()) }

// WorkspaceNetwork is a workspace's network on the wire: what its guest may reach, in
// a tier's egress grammar, and the ports the relay may open a connection to. Both are
// always present, an empty list being one that reaches only GitHub's runner endpoints.
// Previews, from VersionPreviewURLs, is each preview port's URL as a browser opens it,
// which the guest is told so its application can name its own; absent when the control
// plane serves no previews.
type WorkspaceNetwork struct {
	Allow        []string     `json:"allow"`
	PreviewPorts []uint16     `json:"preview_ports"`
	Previews     []PreviewURL `json:"previews,omitempty"`
	// Public, from VersionWorkspacePublic, is a workspace whose egress is full (#1320):
	// every public destination, with Allow empty. Deny is the operator's deny list, IPv4
	// networks no workspace reaches whatever its level or list. Neither is sent below it.
	// A browser session's start carries both from VersionBrowserPublic (#1469), always
	// Public, with no list and no preview port.
	Public bool     `json:"public,omitempty"`
	Deny   []string `json:"deny,omitempty"`
	// Hosts, from VersionBrowserHosts, is a browser session's list of allowed hosts (#1031): exact
	// DNS names, its only destinations, with Public false, Allow empty and its deny list still
	// refused. Never sent below it, nor for a workspace.
	Hosts []string `json:"hosts,omitempty"`
}

// PreviewURL is one preview port's URL.
type PreviewURL struct {
	Port uint16 `json:"port"`
	URL  string `json:"url"`
}

// LaunchesWorkspace reports whether kind starts a workspace's VMM, and so must carry
// its network.
func LaunchesWorkspace(kind CommandKind) bool {
	switch kind {
	case CommandWorkspaceLaunch, CommandWorkspaceFork, CommandWorkspaceResume:
		return true
	default:
		return false
	}
}

// GoldenDisk is one golden family a store holds, on the wire.
type GoldenDisk struct {
	Builder    string `json:"builder"`
	Deployment string `json:"deployment,omitempty"`
	Snapshot   string `json:"snapshot,omitempty"`
	Scope      string `json:"scope,omitempty"`
	Shared     bool   `json:"shared,omitempty"`
	// Bytes is the size of its disk's generation as the store provisioned it, 0 for none read
	// (VersionGoldenStorage, #516 stage 4).
	Bytes int64 `json:"bytes,omitempty"`
}

// RootRefusal is why a golden build's node refused its root before anything was cloned (VersionGoldenRootHold,
// #516 stage 4c).
type RootRefusal string

const (
	// RootOverReservation is a root, its image's generation grown to its requested size, past what the build
	// reserved.
	RootOverReservation RootRefusal = "root_over_reservation"
	// RootStoreMismatch is a node whose store is not the one the build was placed in.
	RootStoreMismatch RootRefusal = "store_mismatch"
	// RootUnmeasured is a root whose generation's size, or whose node's store, the node could not read: not
	// attempted, and asked again.
	RootUnmeasured RootRefusal = "root_unmeasured"
	// RootUnheld is a node whose provider holds no golden build's root.
	RootUnheld RootRefusal = "root_unheld"
)

// WorkspaceResult is what a workspace or golden command answers beyond OK.
//
// EACH OUTCOME THE PLANE BRANCHES ON HAS ITS OWN FIELD, for CommandResult's reason:
// an outcome read out of prose is how a reworded error releases capacity a VMM is
// still using.
type WorkspaceResult struct {
	// RootBytes, from VersionRootBytes, is the size of the root disk a found running VMM holds, read
	// from its device (#516): its golden's disk size, which the plane records on the golden. 0 where
	// none was read.
	RootBytes int64 `json:"root_bytes,omitempty"`
	// CheckoutBytes, from VersionWorkspaceVolumeBytes, is the size of a workspace's checkout as
	// a launch or a fork that started it, or a find of its VMM, read it from its device (#516):
	// the size it was created at, which the plane records as its charge. 0 where none was read.
	CheckoutBytes int64 `json:"checkout_bytes,omitempty"`
	// Hold is golden_held's answer (VersionApplicationGolden, #518).
	Hold *GoldenHold `json:"hold,omitempty"`
	// Stopped says a destroy or a suspend proved the VMM gone (provider.TeardownStopped),
	// or a failed workspace start proved it left no instance while its checkout may hold
	// a guest's writes (provider.WorkspaceHost.CheckoutMayHoldData, #976).
	// Absent, a stop was only requested and the compute stays charged.
	Stopped bool `json:"stopped,omitempty"`
	// NothingStarted says a failed launch, resume or fork proved no VMM exists for
	// its compute, which is the only answer that may release one never started.
	NothingStarted bool `json:"nothing_started,omitempty"`
	// EgressRefused is a strict session's start refused for its egress (#1565,
	// VersionBrowserStrictEgress), beside NothingStarted: egress_mismatch or egress_unmeasured.
	EgressRefused string `json:"egress_refused,omitempty"`
	// NotAttempted says nothing acted on the command: the node refused a start before
	// asking its provider for anything (draining, or unable to run a workspace now,
	// with no instance there), or the plane never delivered it to any node process.
	// The start may be asked again later, and a resume answered so keeps its
	// generation.
	NotAttempted bool `json:"not_attempted,omitempty"`
	// StorageDenied says a resume answered not attempted was refused because the operator's deny list
	// covers the storage network its owner's home is reached on, and which, from VersionStorageDenied
	// (#1470): the operator's own configuration, which the plane says on the workspace.
	StorageDenied *StorageDenial `json:"storage_denied,omitempty"`
	// Aborted says a failed suspend was undone and the original VMM runs on.
	Aborted bool `json:"aborted,omitempty"`
	// AbortedFor, from VersionSuspendAgentBusy, is why an aborted suspend's guest refused it,
	// from a closed set: AbortedForAgent (#1682), AbortedForGuest from VersionSuspendGuestNotReady
	// (#2186), or empty for any other reason.
	AbortedFor string `json:"aborted_for,omitempty"`
	// Holders, from VersionSuspendHolders, are the processes holding its owner's home that a
	// suspend's guest refused it for, and EndedHolders those it ended at its asking, whether or
	// not the suspend was then carried out (#514 (d)): the guest's words, bounded as it answers
	// them (workspace.Holders), shown labelled as its own and decided nothing from.
	Holders      *WorkspaceHolders `json:"holders,omitempty"`
	EndedHolders *WorkspaceHolders `json:"ended_holders,omitempty"`
	// Absent says a golden is not published on the host (provider.ErrGoldenAbsent).
	Absent bool `json:"absent,omitempty"`
	// GoldenTooOld, from VersionScheduledRuns, says a failed launch's fork was refused while
	// held because its golden's guest is too old for the scheduled task it was asked
	// (provider.ErrGoldenTooOld): nothing of the task ran, and building the golden again on
	// this billet is what changes it.
	GoldenTooOld bool `json:"golden_too_old,omitempty"`
	// GoldenRevision, from VersionGoldenRevision, is the barrier revision a golden's forks
	// prove: a capture's, as its builder's guest said it at its hold, or a launch's refused for
	// a golden too old, as its fork proved it. Zero when the node could not tell. The guest's
	// word, recorded on the golden, deciding a schedule's run only below the revision a
	// scheduled run needs; every fork is still judged by its own proof.
	GoldenRevision int `json:"golden_revision,omitempty"`
	// Found says a find saw the compute's instance; false on an OK find is a
	// positive observation that it is not there. Running says the instance found is
	// executing.
	Found   bool `json:"found,omitempty"`
	Running bool `json:"running,omitempty"`
	// Ended, from VersionVMMEnded, says the instance found has ended, its process proved exited
	// by its backend (provider.Instance.Ended, #1798), or, beside Aborted, that the suspend was
	// refused or undone because its VMM was proved ended (provider.ErrSuspendVMMEnded, #1800);
	// false is not proof of anything.
	Ended bool `json:"ended,omitempty"`
	// CaptureUnwound, from VersionCaptureUnwound, says a capture was refused because an earlier
	// capture of the build paused its guest and published nothing (provider.ErrCaptureUnwound,
	// #1434): its guest answers no hold, so no capture of it is ever made, and the golden fails.
	CaptureUnwound bool `json:"capture_unwound,omitempty"`
	// CaptureUnfit, from VersionCaptureUnfit, says a capture was refused because the build's guest
	// answered unfit at its hold (#2157), by golden_held's closed reasons (UnfitGuest for one of the
	// hold's own): the plane fails the golden once it is still unfit past its grace.
	CaptureUnfit string `json:"capture_unfit,omitempty"`
	// GoldenChrome, from VersionChromeCheck, is what a browser golden's builder said of Chrome's
	// directory at its hold, as its capture judged it (#1109): ChromeVerified, ChromeUnverified, or
	// empty where it said nothing or the golden is no browser golden. The guest's word.
	GoldenChrome string `json:"golden_chrome,omitempty"`
	// Evidence is a capture's, and Generation a suspend's.
	Evidence *SnapshotEvidence `json:"evidence,omitempty"`
	// GoldenComponents, from VersionGoldenComponents, is a capture's: the image components
	// billet installed into the generation the golden's builder booted, as the node read them
	// from the store (#1230). nil says nothing (a node that could not tell, or an older one).
	GoldenComponents *[]string           `json:"golden_components,omitempty"`
	Generation       *GenerationEvidence `json:"generation,omitempty"`
	// ViewSnap is a view's snapshot.
	ViewSnap string `json:"view_snap,omitempty"`
	// Fingerprint is a host's for the image asked.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Disks are the golden families a store holds.
	Disks []GoldenDisk `json:"disks,omitempty"`
	// Listed says a listing of golden families (CommandGoldenDisks) enumerated the store WorkspaceCommand.Store
	// named, whole, its store identity the same before and after (VersionGoldenListingProof, #516 stage 4b).
	Listed bool `json:"listed,omitempty"`
	// RootRefused is why a golden build's node refused its root before anything was cloned
	// (VersionGoldenRootHold, #516 stage 4c), from a closed set: RootOverReservation, RootStoreMismatch or
	// RootUnheld, beside NothingStarted, or RootUnmeasured, beside NotAttempted too. RootNeeded is what a root past its reservation needs, and
	// RootGeneration the generation its image resolved to.
	RootRefused    RootRefusal `json:"root_refused,omitempty"`
	RootNeeded     int64       `json:"root_needed,omitempty"`
	RootGeneration string      `json:"root_generation,omitempty"`
	// Reclaimed are the families a reclaim removed.
	Reclaimed []string `json:"reclaimed,omitempty"`
	// Browser is a browser session's start (CommandBrowserLaunch).
	Browser *BrowserStarted `json:"browser,omitempty"`
	// Saved is a browser session's save (CommandBrowserSave), from VersionBrowserContexts.
	Saved *BrowserSaved `json:"saved,omitempty"`
	// Probed is a browser session's signed-in probe (CommandBrowserProbe), from
	// VersionBrowserProbe (#1032).
	Probed *BrowserProbed `json:"probed,omitempty"`
	// Hosts is a browser session's record of the hostnames its requests named
	// (CommandBrowserHosts, #1587), the guest's word.
	Hosts *BrowserHosts `json:"hosts,omitempty"`
	// ProfileAbsent, from VersionBrowserContexts, is a browser start whose profile the
	// node holds no verified pack of: nothing was asked of the backend, and the plane
	// pushes the profile again.
	ProfileAbsent bool `json:"profile_absent,omitempty"`
	// SecretsNotReceived, from VersionWorkspaceSecrets, is a start or a deliver whose
	// set of secrets was not empty and whose guest runs no receiver: its golden predates
	// them, and the workspace goes on without them (#1008).
	SecretsNotReceived bool `json:"secrets_not_received,omitempty"`
	// SecretsHeld, from VersionWorkspaceSecrets, is the identity of a newer set the
	// guest holds and kept in place of the one this command carried.
	SecretsHeld *SecretSetIdentity `json:"secrets_held,omitempty"`
	// TokenUnsupported, from VersionTokenReceiver, is a deliver, a resume, or a start of a
	// fork an earlier billet marked, whose guest's golden predates the token's receiver
	// (#1191): its token was never handed over, and
	// never will be, while what else the command carried was; the workspace goes on
	// without a token, as only one created again from a golden built again holds one.
	TokenUnsupported bool `json:"token_unsupported,omitempty"`
	// HomePersistUnsupported, from VersionHomePersist, is a start whose home was to persist
	// directories (HomeDelivery.Persist) and whose guest's golden predates their links
	// (#1339): the home was handed over all the same, and the workspace runs with every
	// such directory on its own disk, as one created again from a golden built again would
	// not. Only a launch or a fork answers it.
	HomePersistUnsupported bool `json:"home_persist_unsupported,omitempty"`
	// CheckoutUnsaved, from VersionWorkspaceCheckout, is a CommandWorkspaceDestroySaved
	// whose guest reported its checkout holds work that is nowhere else: nothing was
	// stopped, and the removal is refused. Only that command answers it.
	CheckoutUnsaved bool `json:"checkout_unsaved,omitempty"`
	// CheckoutUnread, from VersionWorkspaceCheckout, is a CommandWorkspaceDestroySaved
	// whose checkout could not be read with its writes held: no VMM to ask, a guest that
	// did not answer, could not freeze or answered what cannot be read. Nothing was
	// stopped, and the removal is refused. Only that command answers it.
	CheckoutUnread bool `json:"checkout_unread,omitempty"`
	// HomeKept, from VersionHomeKept, is a removal that asked for its home to be kept
	// (WorkspaceCommand.KeepHome) and whose guest did not write it back: one of the HomeKept
	// reasons. Nothing was stopped, and the removal is refused.
	HomeKept string `json:"home_kept,omitempty"`
	// HomeWaiting is such a removal still waiting for its home, nothing of its guest's ended and
	// nothing stopped: asked again.
	HomeWaiting bool `json:"home_waiting,omitempty"`
	// Clone, from VersionWorkspaceClone, is what became of a workspace's clone, which
	// only CommandWorkspaceClone answers.
	Clone *CloneOutcome `json:"clone,omitempty"`
	// Probes, from VersionHomesProbe, is each mount target's outcome, in the order the
	// probe named them, which only CommandHomesProbe answers.
	Probes []HomeProbeTarget `json:"probes,omitempty"`
	// HomeEmptied, from VersionHomeEmpty, is what became of a home a node was asked to empty,
	// which only CommandHomeEmpty answers (#1465).
	HomeEmptied *HomeEmptiedAnswer `json:"home_emptied,omitempty"`
	// ForkRefused, from VersionForkRefusals, is a view or a fork the host refused for a
	// reason that will not pass if asked again, one of ForkRefusals (#1150): the control
	// plane ends the fork. Only CommandWorkspaceView and CommandWorkspaceFork answer it.
	ForkRefused ForkRefusal `json:"fork_refused,omitempty"`
	// HomeUnsettled, from VersionHomeSettle, is why the guest of a stopped or suspended VMM
	// with a home did not settle it, one of HomeUnsettledReasons, empty when it did or when
	// the compute has no home: what the home holds of the guest's last writes is then
	// could-not-tell (#1316). A destroy, a removal and a suspend answer it.
	HomeUnsettled string `json:"home_unsettled,omitempty"`
	// HomeSettled, from VersionHomeSettle, is a guest that settled its home (or synced it,
	// for a suspend) on this command: neither it nor HomeUnsettled is a command that asked
	// nothing of a guest (no home, or no VMM left to ask), which changes nothing recorded.
	HomeSettled bool `json:"home_settled,omitempty"`
	// AgentRestarted and AgentNotRestarted, from VersionHomeSettle, are a removal refused, or
	// not carried out, after its guest's settle may have ended its coding agent: started
	// again, or not, so the workspace runs without it. Neither is a removal whose agent was
	// never ended (no home, no backend or guest that settles one).
	AgentRestarted    bool `json:"agent_restarted,omitempty"`
	AgentNotRestarted bool `json:"agent_not_restarted,omitempty"`
}

// The reasons a home is unsettled that the control plane names itself: a guest that could
// not be asked or did not answer, and a node or an image too old to settle one.
const (
	HomeUnanswered = "unanswered"
	HomeTooOld     = "too_old"
	// HomePending is the control plane's own: a stop naming a home asked, whose answer has
	// not been read. Never a node's.
	HomePending = "pending"
)

// KeepHome is how a removal keeps its owner's home (WorkspaceCommand.KeepHome).
type KeepHome struct {
	// Owed says the control plane's ledger holds the workspace to a home, or could not tell,
	// whatever the command names and the node recorded.
	Owed bool `json:"owed,omitempty"`
	// Last says the removal has waited as long as it may, by its request's own time: a home still
	// not written back, asked a second time by the process, refuses it.
	Last bool `json:"last,omitempty"`
}

// Why a removal kept a workspace for its owner's home (WorkspaceResult.HomeKept).
const (
	// HomeKeptUnreachable is a home whose storage does not answer, as its guest's kernel says.
	HomeKeptUnreachable = "unreachable"
	// HomeKeptUnsettled is a home its guest did not say was written back in time.
	HomeKeptUnsettled = "unsettled"
)

// HomeUnsettledReasons are the reasons a home is unsettled, provider's closed set.
var HomeUnsettledReasons = map[string]bool{
	"agent": true, "sync": true, "no_agent": true, HomeUnanswered: true, HomeTooOld: true,
}

// StorageDenial is the deny list's entry, and the storage network it covers, that refused a
// resume (#1470), each a prefix.
type StorageDenial struct {
	Deny    string `json:"deny"`
	Storage string `json:"storage"`
}

// ForkRefusal is why a host refused a view of a workspace's checkout or a fork's copy of
// one, for good (#1150), a closed set: the fork's guest's own reasons for its copy, and
// the host's.
type ForkRefusal string

// The host's reasons; the guest's are guestclone's fork reasons, spelled the same.
const (
	// ForkGoldenPredates is a fork whose golden was captured before guests copied a view.
	ForkGoldenPredates ForkRefusal = "golden_predates"
	// ForkSourcePredates is a source whose guest holds no checkout for a view, or which
	// was started with no owner's id recorded.
	ForkSourcePredates ForkRefusal = "source_predates"
	// ForkNotSameOwner is a view that is not of a checkout of the fork's own owner.
	ForkNotSameOwner ForkRefusal = "not_same_owner"
	// ForkViewGone is a view whose snapshot is gone from the store.
	ForkViewGone ForkRefusal = "view_gone"
	// ForkSourceUnwritten is a source whose checkout lost writes its host could not write
	// back: no view of it is taken, since one taken later could hold what was lost.
	ForkSourceUnwritten ForkRefusal = "source_unwritten"
)

var forkRefusals = map[ForkRefusal]bool{
	ForkGoldenPredates: true, ForkSourcePredates: true, ForkNotSameOwner: true, ForkViewGone: true,
	ForkSourceUnwritten: true,
	"view_unreadable":   true, "view_no_repository": true, "view_unsafe": true, "view_incomplete": true,
	"not_empty": true, "interrupted": true, "timed_out": true, "failed": true,
}

// Valid reports whether r is one of the closed set.
func (r ForkRefusal) Valid() bool { return forkRefusals[r] }

// SecretSetIdentity is a set of secrets' identity alone.
type SecretSetIdentity struct {
	Epoch    int64 `json:"epoch"`
	Sequence int64 `json:"sequence"`
}

// OpenWorkspaceComputesResponse answers a node asking which workspace computes the
// ledger still charges to it, which it must never sweep or adopt as jobs.
type OpenWorkspaceComputesResponse struct {
	Computes []OpenWorkspaceCompute `json:"computes"`
}

// OpenWorkspaceCompute is one compute lease still charged to the asking node.
type OpenWorkspaceCompute struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// GoldenApplication is the application a golden is built from (#518), as golden_build
// carries it: the declaration's canonical encoding as the control plane recorded it, the
// commit it was read at and the file's digest, which the build's guest compares with the
// file it clones, and the repository by its name and GitHub's id.
type GoldenApplication struct {
	Declaration  string `json:"declaration"`
	Commit       string `json:"commit"`
	Digest       string `json:"digest"`
	Repository   string `json:"repository"`
	RepositoryID int64  `json:"repository_id"`
	// BuildHosts, from VersionBuildRegistries and on a golden_build of a declaration naming
	// build.registries, or from VersionBuildLevel the package managers' hosts (#1454), and only
	// below level full, is everything the build reaches by its declaration as the control plane
	// held it to its configured network when it launched it (#1513): its build.egress, then each
	// registry's host and then each of the package managers' no entry before it covers, each an
	// exact name. Its node compiles this list rather than expand them by its own billet's, so a
	// node from another release reaches nothing the plane did not check. Never empty where it is
	// carried: their hosts are listed or covered by an entry of build.egress.
	BuildHosts []string `json:"build_hosts,omitempty"`
	// Deny, from VersionBuildRefusal, is the operator's deny list
	// (server.workspaces.network.egress.deny), IPv4 networks its node refuses the build whatever
	// its list, beside the internal ranges, its host's networks and its own public addresses,
	// which it refuses whatever this holds (#1454). Empty for none.
	Deny []string `json:"deny,omitempty"`
}

// Wire is the oldest wire a command carrying a is sent at: an application's build's, for a
// declaration naming build.registries the wire that reads them (#1513), and for one naming
// build.level or build.package_managers the wire that reads those (#1454), each of which an
// older node refuses unread. A declaration that does not read is held to the newest, since no
// reader of an older wire builds it.
func (a GoldenApplication) Wire() int {
	spec, err := goldenspec.Decode([]byte(a.Declaration))

	switch {
	case err != nil || spec.Build.NamesLevel():
		// A BUILD'S OWN LEVEL OR ITS PACKAGE MANAGERS' HOSTS (#1454), and a declaration that does not
		// read, which no reader of an older wire builds.
		return VersionBuildLevel
	case a.NamesRegistries():
		return VersionBuildRegistries
	}

	return VersionApplicationStarts
}

// NamesLevel reports whether a's declaration, read, names its build's own level or the package
// managers' hosts (#1454).
func (a GoldenApplication) NamesLevel() bool {
	spec, err := goldenspec.Decode([]byte(a.Declaration))

	return err == nil && spec.Build.NamesLevel()
}

// NamesRegistries reports whether a reaches build.registries' hosts: its declaration, read,
// names one, or it carries the reach a build naming one is launched with.
func (a GoldenApplication) NamesRegistries() bool {
	if len(a.BuildHosts) > 0 {
		return true
	}

	spec, err := goldenspec.Decode([]byte(a.Declaration))

	return err == nil && len(spec.Build.Registries) > 0
}

var (
	goldenCommitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	goldenDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Check holds an application to what a build of it needs: a declaration the guest's rules
// read back (goldenspec.Decode), a whole commit, the file's digest, and the repository.
func (a GoldenApplication) Check() error {
	switch {
	case !goldenCommitRe.MatchString(a.Commit):
		return errors.New("a golden's application names no whole commit")
	case !goldenDigestRe.MatchString(a.Digest):
		return errors.New("a golden's application names no sha256 digest of its declaration")
	case a.Repository == "" || len(a.Repository) > 200 || a.RepositoryID <= 0:
		return errors.New("a golden's application names no repository")
	}

	spec, err := goldenspec.Decode([]byte(a.Declaration))
	if err != nil {
		return fmt.Errorf("a golden's application: %w", err)
	}

	if err := checkBuildDeny(a.Deny); err != nil {
		return err
	}

	if len(a.BuildHosts) == 0 {
		return nil
	}

	if len(spec.Build.Registries) == 0 && !spec.Build.PackageManagers {
		return errors.New("a golden's application carries what its build reaches, and its declaration names no " +
			"registry and no package managers' hosts")
	}

	if len(a.BuildHosts) > config.MaxEgressEntries {
		return fmt.Errorf("a golden's application reaches %d hosts, past the %d a build may", len(a.BuildHosts),
			config.MaxEgressEntries)
	}

	// ITS DECLARATION'S OWN LIST FIRST, AS WRITTEN; then registries' hosts and the package managers',
	// each one exact name and none twice. Nothing of a host is quoted: a refusal is logged.
	n := len(spec.Build.Egress)
	if len(a.BuildHosts) < n || !slices.Equal(a.BuildHosts[:n], spec.Build.Egress) {
		return errors.New("a golden's application reaches what its declaration's build.egress does not begin")
	}

	for i, h := range a.BuildHosts[n:] {
		e, err := config.ParseEgressEntry(h)
		if err != nil || e.Wildcard || e.Prefix.IsValid() || e.Name != h || slices.Contains(a.BuildHosts[:n+i], h) {
			return errors.New("a golden's application reaches a registry's or package manager's host that is no one " +
				"exact name, or one twice")
		}
	}

	return nil
}

// checkBuildDeny holds a build's deny list to what its node can refuse: masked IPv4 networks, none
// twice, at most config.MaxEgressDeny. Nothing of an entry is quoted.
func checkBuildDeny(deny []string) error {
	if len(deny) > config.MaxEgressDeny {
		return fmt.Errorf("a golden's application carries %d denied networks, past the %d a deny list may",
			len(deny), config.MaxEgressDeny)
	}

	for i, raw := range deny {
		p, err := netip.ParsePrefix(raw)
		if err != nil || !p.Addr().Is4() || p != p.Masked() || p.String() != raw || slices.Contains(deny[:i], raw) {
			return errors.New("a golden's application carries a denied network that is no masked IPv4 network, " +
				"or one twice")
		}
	}

	return nil
}

// The states a golden build's guest is answered in by golden_held.
const (
	// HoldHeld is a guest at its hold, its build ended well: for an application, claiming
	// the commit and the declaration it built, which the node held equal to the command's.
	HoldHeld = "held"
	// HoldNotYet is a guest not at its hold yet: booting, or still building.
	HoldNotYet = "not_yet"
	// HoldUnfit is a guest at its hold that can never be a golden, for Reason.
	HoldUnfit = "unfit"
)

// Why a build's guest is unfit, a closed set: the hold's own reasons, and the build's.
const (
	// UnfitBuild is an application's build that failed: its clone, its images or its
	// stack did not come up.
	UnfitBuild = "build"
	// UnfitUnclassified is a compose service the declaration does not class.
	UnfitUnclassified = "unclassified"
	// UnfitUnhealthy is a service not healthy within the build's timeout.
	UnfitUnhealthy = "unhealthy"
	// UnfitTimedOut is a build past its timeout.
	UnfitTimedOut = "timed_out"
	// UnfitToken is a build whose token never reached its guest within its bound, or
	// whose receiver was still running at the hold.
	UnfitToken = "token"
	// UnfitWarm is a warm service that runs as no fork may: privileged, in the host's
	// namespaces, with added capabilities or devices, or mounting what is no named volume.
	UnfitWarm = "warm"
	// UnfitClaim is a guest whose hold claimed no application, or another than the one the
	// command names: an image older than the application build, or a build of another.
	UnfitClaim = "claim"
	// UnfitGuest is a guest the hold refused for a reason of its own (guesthold's).
	UnfitGuest = "guest"
	// UnfitChrome is a browser golden's build whose Chrome's directory is not the one its image's
	// completion said, or could not be checked (#1109), from VersionChromeCheck.
	UnfitChrome = "chrome"
	// UnfitEgressUnrestored is a build its node closed, its network rules removed by something else
	// and not put back (#1450, #1487), from VersionBuildInterrupted: the node's word, not the guest's.
	UnfitEgressUnrestored = "egress_unrestored"
)

// NodeUnfit reports whether reason is one its node decided, not its guest's (#1487).
func NodeUnfit(reason string) bool { return reason == UnfitEgressUnrestored }

// ValidUnfit reports whether reason is one of the closed reasons a build's guest is unfit for.
func ValidUnfit(reason string) bool { return unfitReasons[reason] }

var unfitReasons = map[string]bool{
	UnfitBuild: true, UnfitUnclassified: true, UnfitUnhealthy: true, UnfitTimedOut: true, UnfitToken: true,
	UnfitWarm: true, UnfitClaim: true, UnfitGuest: true, UnfitEgressUnrestored: true, UnfitChrome: true,
}

// What a browser golden's builder said of Chrome's directory (WorkspaceResult.GoldenChrome, #1109).
const (
	ChromeVerified   = "verified"
	ChromeUnverified = "unverified"
)

// GoldenHold is what golden_held answers: where the build's guest is, and for an
// application held, the commit and the declaration's digest it claims.
type GoldenHold struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	Commit string `json:"commit,omitempty"`
	Digest string `json:"digest,omitempty"`
	// TokenHeld says the build's guest holds the token this command carried, or one before
	// it: the node pushed it and its receiver answered held.
	TokenHeld bool `json:"token_held,omitempty"`
	// Tokens is every token the build's jail recorded before it was pushed to the guest,
	// whether or not the guest took it: what a capture must clear.
	Tokens []PushedToken `json:"tokens,omitempty"`
	// Refused, from VersionBuildRegistries, is what an unfit build's resolver refused its
	// guest (#1513), read from its node's own record of the guest, a registry's host first,
	// at most MaxHoldRefused. THE GUEST CHOSE EVERY NAME by asking for it, so each is held to
	// the bytes a resolver keeps (lease.ValidEgressName) and nothing is decided from it.
	// RefusedIncomplete says the names are a lower bound: more were refused than are named,
	// or the record itself was.
	Refused           []string `json:"refused,omitempty"`
	RefusedIncomplete bool     `json:"refused_incomplete,omitempty"`
	// Output, from VersionBuildOutput, is what an unfit build said as it ran, as its guest
	// answered it at its hold: the last MaxHoldOutput bytes of its transcript, text held to
	// ValidOutput, the guest's own word, which nothing decides from.
	Output string `json:"output,omitempty"`
}

// MaxHoldOutput bounds what golden_held carries of an unfit build's output: what its guest may
// answer (guesthold.MaxOutput), as text.
const MaxHoldOutput = 8 << 10

// ValidOutput reports whether s is text an unfit build's output may be: valid UTF-8 within
// MaxHoldOutput bytes, holding no control character but a newline and a tab, so nothing a
// guest wrote moves a terminal it is shown on.
func ValidOutput(s string) bool {
	if len(s) > MaxHoldOutput || !utf8.ValidString(s) {
		return false
	}

	for _, r := range s {
		if outputControl(r) {
			return false
		}
	}

	return true
}

// outputControl reports whether r is a character an output may not hold: C0 but a newline and a
// tab, DEL, C1, and the format characters (a bidirectional override, a zero width), which reorder
// or hide what a line shows.
func outputControl(r rune) bool {
	return (r < 0x20 && r != '\n' && r != '\t') || (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r)
}

// OutputText is raw, a guest's answer, as an unfit build's output may carry it: each byte that
// is not valid UTF-8 and each control character ValidOutput refuses replaced by U+FFFD, and
// then its last MaxHoldOutput bytes, cut at a character's start.
func OutputText(raw []byte) string {
	var b strings.Builder

	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		if outputControl(r) {
			r = utf8.RuneError
		}

		b.WriteRune(r)
		raw = raw[size:]
	}

	s := b.String()

	for len(s) > MaxHoldOutput {
		_, size := utf8.DecodeRuneInString(s)
		s = s[size:]
	}

	return s
}

// MaxHoldRefused bounds the names golden_held says an unfit build's resolver refused: enough
// to name the one a build missed, few enough that a guest asking for noise fills nothing.
const MaxHoldRefused = 8

// MaxBuildTokens bounds the tokens a golden build's jail records pushed to its guest, and so
// what golden_held reports and golden_capture clears: a build is handed one, and another
// only when one expired untaken.
const MaxBuildTokens = 8

// PushedToken is a token a golden build's node recorded before it pushed it to the guest
// (#518): its fingerprint (agentauth.TokenFingerprint, never the bearer) and its expiry as
// GitHub gave it. Neither is ever logged.
type PushedToken struct {
	Fingerprint string    `json:"fingerprint"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// String keeps a fingerprint out of anything formatted with %v.
func (PushedToken) String() string { return "[pushed token]" }

// GoString keeps a fingerprint out of anything formatted with %#v.
func (PushedToken) GoString() string { return "[pushed token]" }

// LogValue keeps a fingerprint out of every log.
func (PushedToken) LogValue() slog.Value { return slog.StringValue("[pushed token]") }

// ClearedToken is one token a capture clears (#518): by its fingerprint, and whether the
// controller proved it revoked at GitHub, or clears it as past its expiry, which the node
// holds to its own clock as well. Never logged.
type ClearedToken struct {
	Fingerprint string `json:"fingerprint"`
	Revoked     bool   `json:"revoked,omitempty"`
}

// String keeps a fingerprint out of anything formatted with %v.
func (ClearedToken) String() string { return "[cleared token]" }

// GoString keeps a fingerprint out of anything formatted with %#v.
func (ClearedToken) GoString() string { return "[cleared token]" }

// LogValue keeps a fingerprint out of every log.
func (ClearedToken) LogValue() slog.Value { return slog.StringValue("[cleared token]") }

// Check holds a pushed token to a fingerprint's form and an expiry.
func (t PushedToken) Check() error {
	if !goldenDigestRe.MatchString(t.Fingerprint) || t.ExpiresAt.IsZero() {
		return errors.New("a pushed token names no sha256 fingerprint and expiry")
	}

	return nil
}

// CheckCleared holds a capture's cleared tokens to their bound and a fingerprint's form.
func CheckCleared(cleared []ClearedToken) error {
	if len(cleared) > MaxBuildTokens {
		return fmt.Errorf("a capture clears %d tokens, and a build is pushed at most %d", len(cleared),
			MaxBuildTokens)
	}

	for _, c := range cleared {
		if !goldenDigestRe.MatchString(c.Fingerprint) {
			return errors.New("a capture clears a token by no sha256 fingerprint")
		}
	}

	return nil
}

// LogValue says where a build's guest is and how many tokens its node recorded, never which.
func (h GoldenHold) LogValue() slog.Value {
	return slog.GroupValue(slog.String("state", h.State), slog.String("reason", h.Reason),
		slog.Bool("token_held", h.TokenHeld), slog.Int("tokens", len(h.Tokens)))
}

// Check holds an answer to its closed vocabulary.
func (h GoldenHold) Check() error {
	if len(h.Tokens) > MaxBuildTokens {
		return fmt.Errorf("a golden build's hold reports %d tokens pushed, past the %d a build is pushed",
			len(h.Tokens), MaxBuildTokens)
	}

	// A GUEST THAT HOLDS A TOKEN NONE WAS RECORDED FOR is a node that cannot say what a
	// capture must clear.
	if h.TokenHeld && len(h.Tokens) == 0 {
		return errors.New("a golden build's hold says its guest holds a token and reports none recorded")
	}

	for _, t := range h.Tokens {
		if err := t.Check(); err != nil {
			return err
		}
	}

	if h.State != HoldUnfit && (len(h.Refused) > 0 || h.RefusedIncomplete) {
		return errors.New("a golden build names what its resolver refused, and only an unfit one does")
	}

	// NOTHING OF IT IS QUOTED: the guest wrote it.
	if h.Output != "" && (h.State != HoldUnfit || !ValidOutput(h.Output)) {
		return errors.New("a golden build says what it said, and only an unfit one does, as text within its bound")
	}

	switch h.State {
	case HoldHeld:
		if h.Reason != "" {
			return errors.New("a held golden build names a reason")
		}

		if (h.Commit != "" || h.Digest != "") &&
			(!goldenCommitRe.MatchString(h.Commit) || !goldenDigestRe.MatchString(h.Digest)) {
			return errors.New("a held golden build claims no whole commit and digest")
		}
	case HoldNotYet:
		if h.Reason != "" || h.Commit != "" || h.Digest != "" {
			return errors.New("a golden build not yet held claims what only a held one does")
		}
	case HoldUnfit:
		if !unfitReasons[h.Reason] || h.Commit != "" || h.Digest != "" {
			return errors.New("an unfit golden build names no reason of the closed set")
		}

		// NOTHING OF A NAME IS QUOTED: the guest chose it.
		if len(h.Refused) > MaxHoldRefused {
			return fmt.Errorf("an unfit golden build names %d refused names, past %d", len(h.Refused), MaxHoldRefused)
		}

		for i, name := range h.Refused {
			if !lease.ValidEgressName(name) || slices.Contains(h.Refused[:i], name) {
				return errors.New("an unfit golden build names a refused name that is not one, or one twice")
			}
		}
	default:
		// NOTHING OF IT IS QUOTED: a poll that carried the build's token is answered with
		// this, so a state a node got wrong may be anything it held.
		return errors.New("a golden build's hold answered a state nothing defines")
	}

	return nil
}

// MaxAgentPrompt bounds a scheduled workspace's prompt on the wire (#1321): it rides the
// launch into the guest's metadata beside every other key.
const MaxAgentPrompt = 8 << 10

// The permission modes a launch may name for its agent, Claude Code's own words; empty is
// Claude Code's default, which a launch never names.
const (
	AgentAcceptEdits = "acceptEdits"
	AgentAuto        = "auto"
	AgentBypass      = "bypassPermissions"
)

// CheckAgentTask says a command's prompt and permission mode are ones a launch may carry:
// a prompt within MaxAgentPrompt, UTF-8, without a NUL; a mode of the closed set, named only
// beside a prompt; and either only beside a conversation the launch begins, never resumes.
// Its words quote neither.
func CheckAgentTask(conversation string, resume bool, prompt, mode string) error {
	switch {
	case prompt == "" && mode == "":
		return nil
	case prompt == "":
		return errors.New("nodeapi: an agent's permission mode is named only beside its prompt")
	case conversation == "" || resume:
		return errors.New("nodeapi: an agent's prompt begins a conversation the launch names, never a resumed one")
	case len(prompt) > MaxAgentPrompt:
		return fmt.Errorf("nodeapi: an agent's prompt is at most %d bytes, and this one is %d", MaxAgentPrompt,
			len(prompt))
	case !utf8.ValidString(prompt) || strings.ContainsRune(prompt, 0):
		return errors.New("nodeapi: an agent's prompt is UTF-8 with no NUL")
	case mode != "" && mode != AgentAcceptEdits && mode != AgentAuto && mode != AgentBypass:
		return errors.New("nodeapi: an agent's permission mode is acceptEdits, auto or bypassPermissions, or none")
	}

	return nil
}

// WorkspaceHolders are the processes holding a workspace's owner's home as its guest named them,
// at most eight, and how many more it counted (#514 (d)).
type WorkspaceHolders struct {
	Named []WorkspaceHolder `json:"named,omitempty"`
	More  int               `json:"more,omitempty"`
}

// WorkspaceHolder is one process holding a workspace's owner's home, as its guest named it.
type WorkspaceHolder struct {
	PID     int    `json:"pid"`
	User    string `json:"user"`
	Command string `json:"command"`
	Path    string `json:"path"`
}

// Why a recording session's engine answered no record (#1587), a closed set this version
// fixes, which a later reason widens only at a later version.
const (
	// HostsUnrecordedEngineTooOld is a session whose golden's engine cannot record: started
	// without recording, never refused for it.
	HostsUnrecordedEngineTooOld = "engine_too_old"
	// HostsUnrecordedNotRecording is a session whose running engine says its launch records
	// nothing (an engine started again without recording).
	HostsUnrecordedNotRecording = "not_recording"
)

// MaxBrowserHosts is the most hosts a session's record names (guestbrowser.MaxRecordedHosts,
// held equal by the version test); past it the engine counts them as dropped.
const MaxBrowserHosts = 256

// maxBrowserHostName is the longest name a record holds: a DNS name's 253 bytes.
const maxBrowserHostName = 253

// ValidBrowserHosts says whether h is a record the plane may read (#1587): within the
// engine's bound, each host named once with a count of at least one request and no more than
// a name's length, counters never negative, and an unrecorded answer one of the closed reasons
// with no host. It holds a host to its length alone; what the ledger keeps is held to the
// allowed-host grammar there.
func ValidBrowserHosts(h BrowserHosts) bool {
	switch {
	case h.NotHostnames < 0 || h.Dropped < 0 || len(h.Hosts) > MaxBrowserHosts:
		return false
	case h.Unrecorded != "":
		return (h.Unrecorded == HostsUnrecordedEngineTooOld || h.Unrecorded == HostsUnrecordedNotRecording) &&
			len(h.Hosts) == 0 && h.NotHostnames == 0 && h.Dropped == 0
	}

	seen := make(map[string]bool, len(h.Hosts))

	for _, host := range h.Hosts {
		if host.Host == "" || len(host.Host) > maxBrowserHostName || host.Requests < 1 || seen[host.Host] {
			return false
		}

		seen[host.Host] = true
	}

	return true
}

// BrowserHosts is a browser session's record of the hostnames its requests named (#1587),
// as its engine kept them (guestbrowser.RecordedHosts): each host once, sorted, with how many
// requests named it and whether any was answered; how many requests named no hostname; and
// how many hosts were past the engine's bound. Unrecorded is a session whose engine records
// none, from a closed set, with no hosts. The guest's word, which decides nothing.
type BrowserHosts struct {
	Hosts        []BrowserHost `json:"hosts"`
	NotHostnames int           `json:"not_hostnames,omitempty"`
	Dropped      int           `json:"dropped,omitempty"`
	Unrecorded   string        `json:"unrecorded,omitempty"`
}

// BrowserHost is one host a browser session's requests named.
type BrowserHost struct {
	Host     string `json:"host"`
	Requests int    `json:"requests"`
	Answered bool   `json:"answered,omitempty"`
}

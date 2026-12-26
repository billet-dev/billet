package node

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guestclone"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/guestsecrets"
	"github.com/billet-dev/billet/internal/lease"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// The node runtime's half of workspaces and goldens (ADR-017, #509). A workspace's
// VMM is not a job: it has no request, no runner, no TTL and no custody, and only
// an explicit request the control plane carries stops it. So nothing here renews
// it, and the sweep and recovery never destroy or adopt an instance whose id is a
// workspace compute the ledger still charges (workspaceComputes). One charged to
// another node is held by the plane: the sweep and recovery destroy an orphan only
// once it accepted their list, and it refuses a list naming one (#1081).

// The in-process allocator is a node's lease store; the wire's client asserts the same where
// it is declared.
var _ LeaseStore = (*alloc.Allocator)(nil)

// workspaceComputes is the set of instance ids the sweep and recovery must leave alone, and
// the only ones a relay stream reaches; a store that answers an error stops the caller.
func (r *Runner) workspaceComputes(ctx context.Context) (map[string]workspace.Kind, error) {
	open, err := r.alloc.OpenWorkspaceComputeIDs(ctx, r.node)
	if err != nil {
		return nil, fmt.Errorf("node: list the workspace computes the ledger charges to %s: %w", r.node, err)
	}

	return open, nil
}

// WorkspaceCommand runs one workspace or golden command and answers it whole.
func (r *Runner) WorkspaceCommand(
	ctx context.Context, kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand, draining bool,
) nodeapi.CommandResult {
	res := nodeapi.CommandResult{Workspace: &nodeapi.WorkspaceResult{}}

	starts := kind == nodeapi.CommandWorkspaceLaunch || kind == nodeapi.CommandWorkspaceResume ||
		kind == nodeapi.CommandWorkspaceFork || kind == nodeapi.CommandGoldenBuild ||
		kind == nodeapi.CommandBrowserLaunch

	// THE BACKEND IS FENCED FIRST: a node that runs another cannot say what the one the
	// command names holds, so no refusal below may claim its absence from this one's.
	if cmd.Provider != "" && cmd.Provider != r.provider.Kind() {
		res.Error = fmt.Sprintf("this node runs %s, and the command is for %s", r.provider.Kind(), cmd.Provider)
		// A WORKSPACE'S START IS ANSWERED NEITHER: a backend of another kind cannot say
		// what the one the command names left of it, its checkout included (#976). A
		// golden build has no checkout, and nothing it left is anyone's data. A browser
		// session is answered neither too: its capacity leaves only on proof its VMM is
		// gone, which a backend of another kind cannot give.
		res.Workspace.NothingStarted = starts && kind == nodeapi.CommandGoldenBuild

		return res
	}

	// NO START OF A COMPUTE WHOSE HOME IS HELD FOR AN OPERATOR (#513), with or without a
	// home of its own, before anything else answers it, a refusal of what it carries included: its key may be where no record says,
	// and nothing about it is to be read as settled, so the answer is could-not-tell.
	if nodeapi.LaunchesWorkspace(kind) {
		if err := r.homeHeldForOperator(cmd.Compute); err != nil {
			res.Error = err.Error()

			return res
		}
	}

	// A GOLDEN BUILD'S HOLD (#518) carries the build's token, which no workspace's command
	// may, so it is answered before a workspace's deliveries are read.
	if kind == nodeapi.CommandGoldenHeld {
		if err := r.goldenHeld(ctx, cmd, res.Workspace); err != nil {
			res.Error = err.Error()

			return res
		}

		res.OK = true

		return res
	}

	// A DELIVERY THIS NODE DOES NOT DEFINE, OR NOT WHOLE, is refused: each kind's issue
	// defines its own, delivered only once the fork is recorded proved unique and
	// released (#938), since every fork of a golden resumes the same memory and what one
	// is given before then another could read. Refused when the command is taken, before
	// anything is asked of the backend (a draining node's look for what is there
	// included) and before any answer a start gives itself (a resume or a launch found
	// running). The guest's delivery stage refuses a kind it does not receive too.
	deliveries, home, err := deliveriesOf(kind, cmd)
	if err == nil {
		err = r.checkStart(kind, cmd, home)
	}

	if err != nil {
		res.Error = err.Error()
		// NOT ATTEMPTED, AND SAID SO: nothing was asked of the backend, so a start the
		// plane had placed goes back to placed rather than read as one that may have run.
		res.Workspace.NotAttempted = true

		return res
	}

	// A CLONE ONLY ON A CREATE'S LAUNCH, at a ref the guest takes and beside its token
	// (#1150), refused as the deliveries are, before anything is asked of the backend (a
	// draining node's look for what is there included), as the plane refuses it.
	if err := checkClone(kind, cmd); err != nil {
		res.Error = err.Error()
		res.Workspace.NotAttempted = true

		return res
	}

	// NO NEW VMM ON A NODE THAT IS STOPPING, as for a launch. The refusal proves
	// nothing started only once the provider positively finds no instance: a start
	// asked again after its answer was lost may have started one the first time.
	if starts && draining {
		res.Error = "this node is draining and will not start new work"
		// NOT ATTEMPTED ONLY WHERE NOTHING IS THERE: an instance found, or one the
		// provider cannot say about, may be what the first attempt started.
		absent := r.provablyAbsent(ctx, cmd.Compute)
		res.Workspace.NothingStarted, res.Workspace.NotAttempted = absent, absent

		return res
	}

	// A GENERATION'S KEY RIDES A SUSPEND OR A RESUME ALONE (#514), as the plane sends it:
	// any other command carrying one is not what it says, and nothing of it is kept.
	if (cmd.GenerationKey != nil || cmd.GenerationKeyID != "") && kind != nodeapi.CommandWorkspaceSuspend &&
		kind != nodeapi.CommandWorkspaceResume {
		res.Error = fmt.Sprintf("the %s carries a workspace's generation key, which only a suspend or a resume does",
			kind)

		return res
	}

	// A BROWSER START ONLY ON A BROWSER SESSION'S LAUNCH, and a save naming its session, as
	// the plane refuses it: any other command carrying one is not what it says.
	if cmd.Browser != nil && kind != nodeapi.CommandBrowserLaunch && kind != nodeapi.CommandBrowserSave &&
		kind != nodeapi.CommandBrowserProbe && kind != nodeapi.CommandBrowserHosts {
		res.Error = fmt.Sprintf("the %s carries a browser session's start, which only a browser launch does", kind)

		return res
	}

	// A PROBE ONLY ON A PROBE (#1032): a start or a save carrying one is not what it says.
	if cmd.Browser != nil && cmd.Browser.Probe != nil && kind != nodeapi.CommandBrowserProbe {
		res.Error = fmt.Sprintf("the %s carries a signed-in probe, which only a browser probe does", kind)

		return res
	}

	switch kind {
	case nodeapi.CommandGoldenBuild:
		err = r.goldenBuild(ctx, cmd, res.Workspace)
	case nodeapi.CommandGoldenCapture:
		err = r.goldenCapture(ctx, cmd, res.Workspace)
	case nodeapi.CommandGoldenShare:
		err = r.goldenShare(ctx, cmd, res.Workspace)
	case nodeapi.CommandGoldenFetch:
		err = r.goldenFetch(ctx, cmd, res.Workspace)
	case nodeapi.CommandGoldenRemove:
		err = r.goldenRemove(ctx, cmd, res.Workspace)
	case nodeapi.CommandGoldenDisks:
		err = r.goldenDisks(ctx, cmd, res.Workspace)
	case nodeapi.CommandGoldenReclaim:
		err = r.goldenReclaim(ctx, cmd, res.Workspace)
	case nodeapi.CommandNodeFingerprint:
		err = r.fingerprint(ctx, cmd, res.Workspace)
	case nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFork:
		err = r.workspaceLaunch(ctx, kind, cmd, deliveries, home, res.Workspace)
		err = errors.Join(err, r.releaseFailedHome(ctx, cmd.Compute, err, res.Workspace))
	case nodeapi.CommandWorkspaceResume:
		err = r.workspaceResume(ctx, cmd, deliveries, home, res.Workspace)
		err = errors.Join(err, r.releaseFailedHome(ctx, cmd.Compute, err, res.Workspace))
	case nodeapi.CommandWorkspaceSuspend:
		err = r.workspaceSuspend(ctx, cmd, res.Workspace)
	case nodeapi.CommandWorkspaceView:
		err = r.workspaceView(ctx, cmd, res.Workspace)
	case nodeapi.CommandWorkspaceReleaseView:
		err = r.workspaceReleaseView(ctx, cmd)
	case nodeapi.CommandWorkspaceDestroy:
		err = r.workspaceDestroy(ctx, cmd, res.Workspace)
	case nodeapi.CommandWorkspaceDestroySaved:
		err = r.workspaceDestroySaved(ctx, cmd, res.Workspace)
	case nodeapi.CommandWorkspaceDiscard:
		err = r.workspaceDiscard(ctx, cmd)
	case nodeapi.CommandLostRootDiscard:
		err = r.lostRootDiscard(ctx, cmd)
	case nodeapi.CommandWorkspaceFind:
		err = r.workspaceFind(ctx, cmd, res.Workspace)
	case nodeapi.CommandBrowserLaunch:
		err = r.browserLaunch(ctx, cmd, res.Workspace)
	case nodeapi.CommandBrowserSave:
		err = r.browserSave(ctx, cmd, res.Workspace)
	case nodeapi.CommandBrowserHosts:
		err = r.browserHosts(ctx, cmd, res.Workspace)
	case nodeapi.CommandBrowserProbe:
		err = r.browserProbe(ctx, cmd, res.Workspace)
	case nodeapi.CommandWorkspaceDeliver:
		err = r.workspaceDeliver(ctx, cmd, deliveries, home, res.Workspace)
	case nodeapi.CommandWorkspaceClone:
		err = r.workspaceClone(ctx, cmd, res.Workspace)
	case nodeapi.CommandHomesProbe:
		err = r.homesProbe(ctx, cmd, res.Workspace)
	case nodeapi.CommandHomeEmpty:
		err = r.homeEmpty(ctx, cmd, res.Workspace)
	default:
		err = fmt.Errorf("unknown workspace command %q", kind)
	}

	if err != nil {
		res.Error = err.Error()

		return res
	}

	res.OK = true

	return res
}

// capability is the provider as one optional capability, or an error naming what
// this node's backend cannot do.
func capability[T any](p provider.Provider, what string) (T, error) {
	c, ok := p.(T)
	if !ok {
		var zero T

		return zero, fmt.Errorf("this node's %s backend cannot %s", p.Kind(), what)
	}

	return c, nil
}

// instanceOf is the instance a compute lease names, refusing an id that is not one.
func instanceOf(compute string) (string, error) {
	if err := workspace.CheckID(compute); err != nil {
		return "", fmt.Errorf("the command's compute: %w", err)
	}

	return provider.InstanceName(compute), nil
}

// provablyAbsent reports whether the provider positively finds no instance for a
// compute, which is the only ground a refused start may claim nothing started on.
// An unreadable answer, or a name that is not a compute's, is not absence.
func (r *Runner) provablyAbsent(ctx context.Context, compute string) bool {
	name, err := instanceOf(compute)
	if err != nil {
		return false
	}

	return r.nothingStarted(ctx, name)
}

// alreadyStarted reports whether a start asked again finds its instance running:
// the control plane asks again whenever an answer was lost, and the instance it
// asked for the first time is the answer. One found and not running, or running only
// as the backend's could-not-tell (#1403), is neither started nor absent, and is
// refused as could-not-tell.
func (r *Runner) alreadyStarted(ctx context.Context, name string) (bool, error) {
	inst, found, err := r.provider.Find(ctx, name)

	switch {
	case err != nil:
		return false, fmt.Errorf("find %s: %w", name, err)
	case !found:
		return false, nil
	case inst.Running && inst.RunningObserved:
		return true, nil
	case inst.Running:
		return false, fmt.Errorf("%s exists and whether it runs cannot be told, so it is neither started nor "+
			"absent", name)
	default:
		return false, fmt.Errorf("%w: %s", errFoundNotRunning, name)
	}
}

// errFoundNotRunning is an instance a start asked again finds there and, by its backend's word, not running:
// neither started nor absent.
var errFoundNotRunning = errors.New("the instance exists and is not running, so it is neither started nor absent")

// endNotRunning ends what a golden build's failed launch kept, which its start asked again finds there and
// not running (#2383): a launch that failed after its clone was asked keeps its jail, custody of what that
// clone may have left, while its store cannot discard it, and every start asked again met that jail and
// stopped. Only the backend ends it (provider.FailedBuildEnder), judging again under the hold its launches
// take that no VMM of it is there and no capture of it was asked, and discarding its root once its store
// answers; only its proof lets the start go on. A backend without it, or a refusal, is could-not-tell, asked
// again, as before.
func (r *Runner) endNotRunning(ctx context.Context, name string) error {
	ender, ok := r.provider.(provider.FailedBuildEnder)
	if !ok {
		return fmt.Errorf("%w: %s", errFoundNotRunning, name)
	}

	if err := ender.EndFailedBuild(ctx, name); err != nil {
		return fmt.Errorf("%w: %s, and what its launch kept could not be ended: %w", errFoundNotRunning, name, err)
	}

	r.log.Info("ended what a golden build's failed launch kept", "name", name)

	return nil
}

// resumeStarted reports whether a resume asked again finds the VMM it started released:
// running and released is started. Anything else is not, and is asked of the backend's
// resume again (#514): absent, it starts one; running and not yet released, it finishes the
// one it started; not running, it ends it, its disk given back, and says nothing started.
// Never started twice: the backend's claim on its generation is what refuses a second.
//
// Its second answer is whether a VMM of it is on this host, whatever it is doing: one found may
// hold its guest, so nothing before the backend is asked answers it nothing started.
func (r *Runner) resumeStarted(ctx context.Context, host provider.WorkspaceSuspender, name string,
) (bool, bool, error) {
	inst, found, err := r.provider.Find(ctx, name)

	switch {
	case err != nil:
		return false, false, fmt.Errorf("find %s: %w", name, err)
	case !found:
		return false, false, nil
	case !inst.Running:
		return false, true, nil
	}

	released, err := host.RestoredReleased(ctx, name)
	if err != nil {
		return false, true, fmt.Errorf("ask whether %s was released: %w", name, err)
	}

	return released, true, nil
}

// ownAddressLearned refuses a routed guest's start on a node that learns its own public address
// and has learned none (#1511): its egress host would refuse it, and a start that failed for that
// and was answered nothing started would be taken as final, ending a create or sending a resume to
// recovery. Asked before anything is asked of the backend: a start with no instance is answered
// not attempted, and one with an instance not running could-not-tell; one running is asked of the
// backend, which may end it and restore it afresh, and if that fails the start says nothing of
// what started (answerFailedStart, from what this said before the backend was asked and after it
// failed: an answer goes stale with the clock, #1509, so a start this lets through can be refused).
func ownAddressLearned(p provider.Provider) error {
	refuser, ok := p.(provider.OwnAddressRefuser)
	if !ok {
		return nil
	}

	if learns, refuses := refuser.OwnAddress(); learns && !refuses {
		return egress.ErrOwnAddressUnlearned
	}

	return nil
}

// answerFailedStart says what a failed start of a workspace proves, once the provider
// positively finds no instance of it: nothing started only when its checkout proves no
// guest was ever given it, and stopped (its compute gone, its checkout kept) when one
// may have been. A CHECKOUT THAT MAY HOLD WHAT A GUEST WROTE IS NEVER NOTHING STARTED,
// whatever is absent now: the plane destroys a creating workspace whose start started
// nothing, and discards its checkout with it, while a compute proved gone leaves the
// workspace for a person to recover. Anything unread answers neither, and the start is
// asked again.
//
// learning is whether the node was still learning its own address before the backend was asked
// (#1511): such a start says nothing of what started, since its egress refused whatever the
// backend restored afresh, and it is asked again. READ BEFORE, since the node may learn one while a
// refused restore unwinds; AND AFTER (#1509), since an answer goes stale with the clock, so a start
// begun while the node vouched for its address can be refused once it no longer does. A failure
// that has nothing to do with the address (a VMM that died between two reads, its checkout kept)
// is deferred with it, never lost.
func (r *Runner) answerFailedStart(ctx context.Context, host provider.WorkspaceHost, name, volume string,
	learning bool, out *nodeapi.WorkspaceResult,
) {
	if learning || ownAddressLearned(r.provider) != nil {
		r.log.Info("a start failed on a node still learning its own address, and is asked again",
			"instance", name)

		return
	}

	if !r.nothingStarted(ctx, name) {
		return
	}

	if volume == "" {
		out.NothingStarted = true

		return
	}

	held, err := host.CheckoutMayHoldData(ctx, volume)

	switch {
	case err != nil:
		r.log.Warn("a failed start left no instance, and whether its checkout holds a guest's writes "+
			"could not be read", "instance", name, "error", err)
	case held:
		out.Stopped = true
	default:
		out.NothingStarted = true
	}
}

// nothingStarted asks the provider whether a start that failed left an instance,
// and reports true only when it positively did not: a failed start does not prove
// nothing started (Provider.Find).
func (r *Runner) nothingStarted(ctx context.Context, name string) bool {
	if _, found, err := r.provider.Find(ctx, name); err == nil && !found {
		return true
	}

	return false
}

func (r *Runner) goldenBuild(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		out.NothingStarted = true

		return err
	}

	// AT ITS ROOT'S SIZE WHERE IT NAMES ONE (#1895): the builder's root cloned at it and its
	// filesystem grown before the guest boots, so every fork of the golden runs on it.
	spec := provider.Spec{
		Name: name, Image: cmd.Image, VCPU: cmd.VCPU, Memory: cmd.Memory, Disk: cmd.Disk,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
		// A BROWSER GOLDEN'S BUILD CHECKS CHROME'S DIRECTORY AT ITS HOLD (#1109).
		GoldenBrowser: cmd.BrowserGolden,
	}

	// ITS ROOT HELD TO WHAT IT RESERVED (VersionGoldenRootHold, #516 stage 4c).
	if cmd.RootHeld {
		spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, cmd.RootReserved, cmd.Store
	}

	// AN APPLICATION IS BUILT OR REFUSED, NEVER DROPPED (#518): a backend that brings none up
	// would build the image alone under a golden recording one, so the build is refused
	// before anything is asked of it, and answered as one that started nothing.
	if cmd.Application != nil {
		app, err := applicationOf(*cmd.Application)
		if err == nil {
			_, err = capability[provider.GoldenBuildHolder](r.provider, "build an application's golden")
		}

		// A REFUSAL HERE ASKS THE PROVIDER, never asserts: a command replayed to a node whose
		// rules have moved since its build was launched may find that build running.
		if err != nil {
			out.NothingStarted = r.nothingStarted(ctx, name)

			return err
		}

		spec.Application = &app

		// ITS BUILD'S NETWORK, AS ITS DECLARATION LISTS IT (#518): an application's build runs
		// only listed, on GitHub's runner endpoints and its build.egress, which the control
		// plane held to its ceiling, never open; an empty list is GitHub's endpoints alone.
		policy, timeout, err := buildOf(app, cmd.Application.BuildHosts, cmd.Application.Deny)
		if err != nil {
			out.NothingStarted = r.nothingStarted(ctx, name)

			return err
		}

		spec.Egress = policy
		spec.Application.BuildTimeout = timeout
	}

	// READ ONCE, BEFORE THE BACKEND IS ASKED (#1454, #1511): an application's build is refused its
	// node's own address as a workspace is, so a node still learning one starts none, and only what
	// it said before decides what a failure proves.
	learning := cmd.Application != nil && ownAddressLearned(r.provider) != nil

	started, err := r.alreadyStarted(ctx, name)

	// A LAUNCH THAT FAILED AND KEPT WHAT IT MAY HAVE LEFT (#2383) is finished here, once its backend can;
	// never while it cannot be proved gone, and then why that launch failed is said too, where it was read.
	if errors.Is(err, errFoundNotRunning) {
		err = r.endNotRunning(ctx, name)
	}

	// READ ONLY AFTER THAT END, which may have waited for the very launch that failed.
	failed := r.failedBuilds.of(cmd.Compute)

	if err != nil && failed != nil {
		err = fmt.Errorf("%w; its launch failed: %w", err, failed)
	}

	if err != nil || started {
		return err
	}

	// ONE WHOSE LAUNCH WAS READ AS FAILED IS NEVER LAUNCHED AGAIN (#2402): nothing of it is here now, so it is
	// answered as it would have been had its unwind left nothing, and again if that answer is lost.
	if failed != nil {
		sayRootRefused(failed, out)
		out.NothingStarted = r.nothingStarted(ctx, name)

		return fmt.Errorf("start golden build %s: %w", name, failed)
	}

	// NOT ATTEMPTED, AND ASKED AGAIN: an answer of nothing started alone would fail the golden for
	// an address the node has not learned yet.
	if learning {
		out.NothingStarted, out.NotAttempted = true, true

		return egress.ErrOwnAddressUnlearned
	}

	if err := r.provider.Accepts(spec.Trust); err != nil {
		out.NothingStarted = r.nothingStarted(ctx, name)

		return err
	}

	if cmd.RootHeld {
		pinned, err := r.rootHeldIn(ctx, cmd.Store, out)
		if err != nil {
			out.NothingStarted = r.nothingStarted(ctx, name)
			out.NotAttempted = out.NothingStarted && out.RootRefused == nodeapi.RootUnmeasured

			return err
		}

		// ITS CLONE BOUND TO THE STORE IT WAS PLACED IN (#2369), every command of its launch answered there.
		ctx = pinned
	} else if cmd.Store != "" {
		// AND ONE HOLDING NOTHING BOOTS FROM THE STORE IT WAS PLACED IN ALL THE SAME (#2397): a node registered since
		// on another cluster refuses it for good, and one that cannot read its cluster is asked again.
		pinned, err := r.storePinned(ctx, cmd.Store)
		if err != nil {
			out.NothingStarted = r.nothingStarted(ctx, name)
			out.NotAttempted = out.NothingStarted && !provider.IsStoreElsewhere(err)

			return err
		}

		ctx, spec.ExpectedStore = pinned, cmd.Store
	}

	if _, err := r.provider.Launch(ctx, spec); err != nil {
		// A ROOT REFUSED BEFORE ANYTHING WAS CLONED SAYS WHY, in the wire's closed words (#516 stage 4c).
		isRoot := sayRootRefused(err, out)
		r.failedBuilds.note(cmd.Compute, err)

		// A BUILD REFUSED FOR AN ADDRESS ITS NODE CANNOT VOUCH FOR SAYS NOTHING OF IT (#1509): its
		// answer goes stale with the clock, so a launch begun fresh can be refused for it, and the
		// build is asked again rather than ended.
		if cmd.Application == nil || (!errors.Is(err, egress.ErrOwnAddressUnlearned) &&
			ownAddressLearned(r.provider) == nil) {
			out.NothingStarted = r.nothingStarted(ctx, name)
		}

		// A SIZE OR A STORE IT COULD NOT READ IS COULD-NOT-TELL, asked again, never a refusal.
		out.NotAttempted = out.NotAttempted || (isRoot && out.NothingStarted &&
			out.RootRefused == nodeapi.RootUnmeasured)

		return fmt.Errorf("start golden build %s: %w", name, err)
	}

	return nil
}

// sayRootRefused says on out why err refused a build's root, and whether it did.
func sayRootRefused(err error, out *nodeapi.WorkspaceResult) bool {
	refused, ok := errors.AsType[*provider.RootRefused](err)
	if ok {
		out.RootRefused = nodeapi.RootRefusal(refused.Reason)
		out.RootNeeded, out.RootGeneration = refused.Bytes, refused.Generation
	}

	return ok
}

// applicationOf is an application as the wire carries it, in the words the backend builds
// it by, refused unless it is one a guest could build (nodeapi.GoldenApplication.Check).
func applicationOf(a nodeapi.GoldenApplication) (provider.GoldenApplication, error) {
	if err := a.Check(); err != nil {
		return provider.GoldenApplication{}, err
	}

	return provider.GoldenApplication{Declaration: a.Declaration, Commit: a.Commit, Digest: a.Digest,
		Repository: a.Repository, RepositoryID: a.RepositoryID}, nil
}

// buildOf is what an application's build runs on and within, as its declaration says: the
// network, its build.egress (with its build.registries' hosts, as its control plane checked
// them: buildHosts) and GitHub's runner endpoints, listed; and its build.timeout.
//
// A REGISTRY'S HOSTS ARE THE PLANE'S, never this billet's own (#1513): the plane held the ones
// it names to the operator's ceiling, and a node whose billet names others would reach what
// nobody checked. A declaration naming registries without them is refused, never built on its
// list alone.
//
// REFUSED WHAT A WORKSPACE IS, whatever its list (#1454): the internal ranges, the networks its
// host is on, its node's own public addresses and deny, the operator's deny list as its plane
// sent it, since its guest is on the node's bridge and not in a namespace of its own. A name it
// lists that resolves into one of them is refused at the connect.
func buildOf(app provider.GoldenApplication, buildHosts, deny []string) (*egress.Policy, time.Duration, error) {
	spec, err := goldenspec.Decode([]byte(app.Declaration))
	if err != nil {
		return nil, 0, fmt.Errorf("the application's declaration: %w", err)
	}

	hosts := spec.Build.Egress

	// ITS OWN LEVEL (#1454): full is every public destination, refused below what a workspace is;
	// none is GitHub's runner endpoints alone; limited, or none named, its list.
	level := spec.Build.Level.Effective()

	if level == config.EgressLimited && (len(spec.Build.Registries) > 0 || spec.Build.PackageManagers) {
		if len(buildHosts) == 0 {
			return nil, 0, errors.New("the application's declaration names build.registries or the package " +
				"managers' hosts, and its control plane sent none of the hosts it checked")
		}

		hosts = buildHosts
	}

	var policy *egress.Policy

	switch level {
	case config.EgressFull:
		policy = egress.Public()
	case config.EgressNone:
		policy, err = egress.Compile(nil)
	default:
		policy, err = egress.Compile(hosts)
	}

	if err != nil {
		return nil, 0, fmt.Errorf("the application's build.egress: %w", err)
	}

	denied := make([]netip.Prefix, 0, len(deny))

	for _, raw := range deny {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, 0, errors.New("the deny list its control plane sent names a network that is not one")
		}

		denied = append(denied, p)
	}

	if policy, err = policy.Refusing(denied); err != nil {
		return nil, 0, fmt.Errorf("the application's build's refusal: %w", err)
	}

	return policy, spec.Build.Timeout, nil
}

// holdReasons maps the hold's closed refusals to the wire's: a build's own by name, and
// any other the hold refuses a guest for as the guest's.
var holdReasons = map[string]string{
	guesthold.RefusedBuild: nodeapi.UnfitBuild, guesthold.RefusedUnclassified: nodeapi.UnfitUnclassified,
	guesthold.RefusedUnhealthy: nodeapi.UnfitUnhealthy, guesthold.RefusedTimedOut: nodeapi.UnfitTimedOut,
	guesthold.RefusedToken: nodeapi.UnfitToken, guesthold.RefusedWarm: nodeapi.UnfitWarm,
	guesthold.RefusedChrome: nodeapi.UnfitChrome,
}

// captureUnfit is the reason a capture's error says its guest answered unfit at its hold, in
// golden_held's words, empty for any other error.
func captureUnfit(err error) string {
	if !errors.Is(err, guesthold.ErrUnfit) {
		return ""
	}

	// ONE WITH NO REASON OF THE HOLD'S (an application's claim of another build) is the guest's.
	if refusal, ok := errors.AsType[*guesthold.RefusalError](err); ok {
		if reason := holdReasons[refusal.Reason]; reason != "" {
			return reason
		}
	}

	return nodeapi.UnfitGuest
}

// goldenHeld answers where a golden build's guest is (#518), asked once and briefly, and
// hands an application build's guest its token first when the command carries one.
//
// A HELD APPLICATION CLAIMS WHAT IT BUILT: the commit and the declaration's digest the
// command names, or it is unfit (nodeapi.UnfitClaim). A guest that claims none, an image
// older than the application's build among them, built the image alone, and is never
// captured as the application's.
func (r *Runner) goldenHeld(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	// A BUILD ITS NODE CLOSED IS UNFIT FOR IT, whatever its guest would say (#1487): one whose rules
	// were removed ran open meanwhile, and one whose root pool filled lost its writes. Nothing more is
	// asked of the guest or pushed to it.
	if unfit := r.interruptedFor(name); unfit != "" {
		out.Hold = &nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: unfit}

		return nil
	}

	holder, err := capability[provider.GoldenBuildHolder](r.provider, "ask a golden build where its guest is")
	if err != nil {
		return err
	}

	var app *provider.GoldenApplication

	if cmd.Application != nil {
		a, err := applicationOf(*cmd.Application)
		if err != nil {
			return err
		}

		app = &a
	}

	tok, err := buildTokenOf(cmd, app)
	if err != nil {
		return err
	}

	// AN EXPIRY A TOKEN COULD HAVE, what it is cleared by at the capture: one outside it is
	// never pushed, and the guest's place is read all the same.
	if now := r.now(); tok != nil &&
		(!tok.Expiration.After(now) || tok.Expiration.After(now.Add(maxBuildTokenLife))) {
		r.log.Warn("a golden build's token expires already, or later than any token GitHub mints, so it is not "+
			"pushed; its hold is read all the same", "instance", name)

		tok = nil
	}

	// THE TOKEN FIRST, while the guest waits for it, and the guest's place read whatever
	// became of it: a receiver not yet listening is asked again by the next poll, and a push
	// refused or unanswered is logged and the hold read all the same, so a guest that gave up
	// waiting is answered unfit rather than never read. Its answer says the token is not held.
	if tok != nil {
		if err := holder.PushBuildToken(ctx, name, app.RepositoryID, *tok); err != nil &&
			!errors.Is(err, provider.ErrBuildTokenNotYet) {
			r.log.Warn("a golden build's guest was not handed its token; its hold is read all the same",
				"instance", name, "error", err)
		}
	}

	hold, err := holder.GoldenHold(ctx, name)
	if err != nil {
		return fmt.Errorf("ask %s where its guest is: %w", name, err)
	}

	answer := nodeapi.GoldenHold{State: hold.State, TokenHeld: hold.TokenHeld}

	// EVERY TOKEN ITS JAIL RECORDED PUSHED, which a capture of the build must clear.
	for _, t := range hold.Tokens {
		answer.Tokens = append(answer.Tokens, nodeapi.PushedToken{Fingerprint: t.Fingerprint, ExpiresAt: t.ExpiresAt})
	}

	switch hold.State {
	case provider.HoldHeld:
		answer.Commit, answer.Digest = hold.Commit, hold.Digest

		// A HELD APPLICATION CLAIMS THE ONE THE COMMAND NAMES, or none was built.
		if app != nil && (hold.Commit != app.Commit || hold.Digest != app.Digest) {
			answer = nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitClaim, TokenHeld: hold.TokenHeld,
				Tokens: answer.Tokens}
		}
	case provider.HoldUnfit:
		answer.Reason = holdReasons[hold.Reason]
		if answer.Reason == "" {
			answer.Reason = nodeapi.UnfitGuest
		}

		// WHAT ITS RESOLVER REFUSED IT (#1513), from this node's own record of the build's
		// guest, so a host its build.egress missed is named rather than discovered. A record this
		// node could not read is a lower bound of nothing, never nothing refused, said only where
		// a refused name could explain the failure: a build's own, or one past its timeout.
		read := false

		if r.egress != nil {
			if refused, incomplete, ok := r.egress.Refused(name); ok {
				answer.Refused, answer.RefusedIncomplete = heldRefusals(refused, incomplete)
				read = true
			}
		}

		if !read && (answer.Reason == nodeapi.UnfitBuild || answer.Reason == nodeapi.UnfitTimedOut) {
			answer.RefusedIncomplete = true
		}

		// WHAT ITS BUILD SAID, as its guest answered it, made text the wire carries: the guest's
		// own word, never logged here, which decides nothing.
		answer.Output = nodeapi.OutputText(hold.Output)
	}

	if err := answer.Check(); err != nil {
		return fmt.Errorf("%s's hold: %w", name, err)
	}

	out.Hold = &answer

	return nil
}

// heldRefusals is what golden_held names of the names a build's resolver refused: those a
// resolver keeps as themselves (lease.ValidEgressName), a registry's host first, since that is
// the one a build's declaration missed, and then the rest as the record orders them, most
// asked first; at most nodeapi.MaxHoldRefused. Incomplete says they are a lower bound: the
// record was one, or a name was left out.
func heldRefusals(refused []egress.Refused, incomplete bool) ([]string, bool) {
	var registries, rest []string

	for _, r := range refused {
		switch _, ok := config.RegistryOf(r.Name); {
		case !lease.ValidEgressName(r.Name):
			incomplete = true
		case ok:
			registries = append(registries, r.Name)
		default:
			rest = append(rest, r.Name)
		}
	}

	names := slices.Concat(registries, rest)
	if len(names) > nodeapi.MaxHoldRefused {
		names, incomplete = names[:nodeapi.MaxHoldRefused], true
	}

	return names, incomplete
}

// captureApplication captures an application's build, its application and the tokens its
// capture clears checked before its backend is asked.
func (r *Runner) captureApplication(ctx context.Context, name string, cmd nodeapi.WorkspaceCommand) (
	provider.SnapshotEvidence, error,
) {
	holder, err := capability[provider.GoldenBuildHolder](r.provider, "capture an application's golden build")
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	app, err := applicationOf(*cmd.Application)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if err := nodeapi.CheckCleared(cmd.ClearedTokens); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	cleared := make([]provider.ClearedToken, 0, len(cmd.ClearedTokens))
	for _, c := range cmd.ClearedTokens {
		cleared = append(cleared, provider.ClearedToken{Fingerprint: c.Fingerprint, Revoked: c.Revoked})
	}

	return holder.CaptureApplication(ctx, name, cmd.Snapshot, cmd.Scope, app, cleared)
}

// buildTokenOf is the build's token a golden_held carries, refused unless it is one token,
// for the application's repository, and whole.
// maxBuildTokenLife is the furthest a build token's expiry may lie ahead: what GitHub mints
// an installation token for, and the skew either clock may be off by. The expiry a token
// arrives with is the one every capture clears it by, so one outside it is refused.
const maxBuildTokenLife = time.Hour + 10*time.Minute

func buildTokenOf(cmd nodeapi.WorkspaceCommand, app *provider.GoldenApplication) (
	*agentauth.RepositoryToken, error,
) {
	var tok *agentauth.RepositoryToken

	for _, d := range cmd.Deliveries {
		if err := d.Check(); err != nil {
			return nil, fmt.Errorf("a delivery to the golden build is refused: %w", err)
		}

		switch {
		case d.Kind != nodeapi.DeliveryGoldenBuildToken:
			return nil, fmt.Errorf("a golden build's hold takes its token alone, never a delivery of kind %q", d.Kind)
		case app == nil:
			return nil, errors.New("a golden build's token names no application, and only an application's " +
				"build is given one")
		case tok != nil:
			return nil, errors.New("the hold delivers two build tokens")
		case !strings.EqualFold(d.Repository, app.Repository):
			return nil, fmt.Errorf("a build token for %s was delivered to a build of %s", d.Repository,
				app.Repository)
		}

		t := agentauth.RepositoryToken{Repository: d.Repository, Token: agentauth.Secret(d.Token.Reveal()),
			Expiration: d.ExpiresAt}
		if err := t.Validate(); err != nil {
			return nil, fmt.Errorf("a delivery to the golden build is refused: %w", err)
		}

		tok = &t
	}

	return tok, nil
}

func (r *Runner) goldenCapture(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	capturer, err := capability[provider.GoldenCapturer](r.provider, "capture a golden")
	if err != nil {
		return err
	}

	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	var ev provider.SnapshotEvidence

	// AN APPLICATION'S BUILD BY ITS BACKEND'S OWN CAPTURE OF ONE (#518), which holds the
	// application and the tokens cleared to what the build's jail recorded; a build of its
	// image alone clears none.
	switch {
	case cmd.Application != nil:
		ev, err = r.captureApplication(ctx, name, cmd)
	case len(cmd.ClearedTokens) > 0:
		return errors.New("a capture clears tokens and names no application, and only an application's build " +
			"is pushed any")
	default:
		ev, err = capturer.Capture(ctx, name, cmd.Snapshot, cmd.Scope)
	}

	// A CAPTURE THAT CAN NEVER BE MADE (#1434), said as such so the plane fails the golden rather
	// than ask again for ever.
	out.CaptureUnwound = errors.Is(err, provider.ErrCaptureUnwound)

	// NOR ONE WHOSE GUEST ANSWERED UNFIT AT ITS HOLD (#2157), by its closed reason: the plane fails
	// its golden once it is still unfit past its grace.
	out.CaptureUnfit = captureUnfit(err)

	// PUBLISHED AND NOT YET DURABLE IS STILL PUBLISHED: a restore can already find
	// it, so its evidence travels with the error and the plane records it.
	if err == nil || errors.Is(err, provider.ErrGoldenNotDurable) {
		wire := wireSnapshotEvidence(ev)
		out.Evidence = &wire

		// WHAT THE GENERATION CARRIES, beside its evidence (#1230), and the revision its
		// forks prove, as its builder's guest said it (#1321).
		if ev.Components != nil {
			components := append([]string{}, *ev.Components...)
			out.GoldenComponents = &components
		}

		out.GoldenRevision = ev.BarrierRevision

		// WHAT A BROWSER GOLDEN'S BUILDER SAID OF CHROME'S DIRECTORY, as its capture judged it
		// (#1109): the guest's word.
		out.GoldenChrome = ev.Chrome

		// THE SIZE OF ITS BUILDER'S ROOT, the golden's disk, as its capture read it (#516), so a golden
		// is measured before it is published.
		out.RootBytes = max(ev.RootBytes, 0)
	}

	if err != nil {
		return fmt.Errorf("capture golden build %s: %w", name, err)
	}

	return nil
}

func (r *Runner) goldenShare(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	sharer, err := capability[provider.GoldenSharer](r.provider, "share a golden")
	if err != nil {
		return err
	}

	// BOUND TO THE STORE THE PLANE RECORDED THE GOLDEN'S DISK IN (#2397), where it names one: its files are shared
	// in that cluster alone, and a node on another refuses rather than share them where no host of the golden's
	// store would find them.
	ctx, err = r.storeBound(ctx, cmd.Store)
	if err != nil {
		return err
	}

	return r.goldenCall(cmd, out, func(want provider.SnapshotEvidence) error {
		return sharer.ShareGolden(ctx, cmd.Snapshot, want)
	})
}

func (r *Runner) goldenFetch(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	fetcher, err := capability[provider.GoldenFetcher](r.provider, "fetch a golden")
	if err != nil {
		return err
	}

	// EVERY FILE OF IT FROM THE STORE THE PLANE NAMES (#2397).
	ctx, err = r.storeBound(ctx, cmd.Store)
	if err != nil {
		return err
	}

	return r.goldenCall(cmd, out, func(want provider.SnapshotEvidence) error {
		return fetcher.FetchGolden(ctx, cmd.Snapshot, want)
	})
}

func (r *Runner) goldenRemove(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	remover, err := capability[provider.GoldenRemover](r.provider, "remove a golden")
	if err != nil {
		return err
	}

	return r.goldenCall(cmd, out, func(want provider.SnapshotEvidence) error {
		return remover.RemoveGolden(ctx, cmd.Snapshot, want)
	})
}

// goldenCall runs one call that names a golden by its evidence, and reports an
// absent golden in its own field.
func (r *Runner) goldenCall(cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult,
	call func(provider.SnapshotEvidence) error,
) error {
	if cmd.Golden == nil {
		return errors.New("the command names no golden evidence")
	}

	err := call(providerSnapshotEvidence(*cmd.Golden))
	if errors.Is(err, provider.ErrGoldenAbsent) {
		out.Absent = true
	}

	return err
}

func (r *Runner) goldenDisks(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	reclaimer, err := capability[provider.GoldenReclaimer](r.provider, "list golden disks")
	if err != nil {
		return err
	}

	// HELD TO THE STORE THE PLANE NAMES, before and after the enumeration (VersionGoldenListingProof, #516 stage
	// 4b): a listing of another store, or of one that changed under it, says nothing of the named one's families.
	// AND BOUND TO IT (#2369): its two reads of the store and the enumeration between them are answered by one
	// cluster.
	if cmd.Store != "" {
		pinned, err := r.storePinned(ctx, cmd.Store)
		if err != nil {
			return err
		}

		ctx = pinned

		if err := r.listingStore(ctx, cmd.Store); err != nil {
			return err
		}
	}

	disks, err := reclaimer.GoldenDisks(ctx)
	if err != nil {
		return err
	}

	if cmd.Store != "" {
		if err := r.listingStore(ctx, cmd.Store); err != nil {
			return err
		}

		out.Listed = true
	}

	for idx := range disks {
		d := &disks[idx]
		out.Disks = append(out.Disks, nodeapi.GoldenDisk{
			Builder: d.Builder, Deployment: d.Deployment, Snapshot: d.Snapshot, Scope: d.Scope, Shared: d.Shared,
			Bytes: max(d.Bytes, 0),
		})
	}

	return nil
}

// storePinned is ctx bound to the one cluster store is (#2369), where this node's provider binds its store
// operations, so that what an operation held to store reads and what it removes are answered by that cluster
// alone, however the host's configuration moves while it runs; a provider that binds none has nothing to move.
// A binding to another store is refused, and one that cannot be read is could-not-tell.
func (r *Runner) storePinned(ctx context.Context, store string) (context.Context, error) {
	pinner, ok := r.provider.(provider.StorePinner)
	if !ok {
		return ctx, nil
	}

	pinned, id, err := pinner.PinStore(ctx, store)
	if err != nil {
		return ctx, fmt.Errorf("bind this node's store operations to %s: %w", store, err)
	}

	if id != store {
		return ctx, fmt.Errorf("this node is on store %s, not %s, so nothing of that store is done here", id, store)
	}

	return pinned, nil
}

// storeBound is storePinned for a command whose plane may name no store, being older than the field (#2397): such a
// command is bound to the one store this node's provider is on, so that all it reads is of one cluster, and never of
// one the configuration moved to.
func (r *Runner) storeBound(ctx context.Context, store string) (context.Context, error) {
	if store != "" {
		return r.storePinned(ctx, store)
	}

	pinner, ok := r.provider.(provider.StorePinner)
	if !ok {
		return ctx, nil
	}

	pinned, _, err := pinner.PinStore(ctx, "")
	if err != nil {
		return ctx, fmt.Errorf("bind this node's store operations to its store: %w", err)
	}

	return pinned, nil
}

// listingStore refuses unless this node's provider says it is on store.
func (r *Runner) listingStore(ctx context.Context, store string) error {
	ids, err := capability[provider.GoldenStore](r.provider, "say which store it is on")
	if err != nil {
		return err
	}

	id, err := ids.StoreID(ctx)
	if err != nil {
		return fmt.Errorf("read which store this node is on, so its golden families are not listed as %s's: %w",
			store, err)
	}

	if id != store {
		return fmt.Errorf("this node is on store %s, not %s, so its golden families are not listed as that store's",
			id, store)
	}

	return nil
}

func (r *Runner) goldenReclaim(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	reclaimer, err := capability[provider.GoldenReclaimer](r.provider, "reclaim a golden")
	if err != nil {
		return err
	}

	// ONLY FROM THE STORE THE PLANE NAMES (VersionGoldenStorage, #516 stage 4): a family absent from another
	// store says nothing of the one the golden's disk is in, and its removal would end the golden's charge.
	if cmd.Store != "" {
		// BOUND TO IT (#2369): every family is read and removed in the cluster the plane named.
		pinned, err := r.storePinned(ctx, cmd.Store)
		if err != nil {
			return err
		}

		ctx = pinned

		ids, err := capability[provider.GoldenStore](r.provider, "say which store it is on")
		if err != nil {
			return err
		}

		id, err := ids.StoreID(ctx)
		if err != nil {
			return fmt.Errorf("read which store this node is on, so no golden family of %s is reclaimed here: %w",
				cmd.Store, err)
		}

		if id != cmd.Store {
			return fmt.Errorf("this node is on store %s, not %s, so no golden family of that store is reclaimed here",
				id, cmd.Store)
		}
	}

	var errs []error

	for _, builder := range cmd.Builders {
		if err := reclaimer.ReclaimGolden(ctx, builder); err != nil {
			errs = append(errs, fmt.Errorf("reclaim golden family of %s: %w", builder, err))

			continue
		}

		out.Reclaimed = append(out.Reclaimed, builder)
	}

	return errors.Join(errs...)
}

// fingerprint answers this host's fingerprint for the command's image, or, where the command
// names a golden (nodeapi.VersionGoldenFingerprint, #1781), for the exact generation that
// golden's record names, never the image the command names.
func (r *Runner) fingerprint(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	var got string

	// BOUND TO THE STORE THE PLANE NAMES (#2397): the kernel the image is paired with, which the fingerprint holds, is
	// that cluster's.
	ctx, err := r.storeBound(ctx, cmd.Store)
	if err != nil {
		return err
	}

	if cmd.Snapshot != "" {
		fp, err := capability[provider.GoldenFingerprinter](r.provider, "fingerprint this host for a golden")
		if err != nil {
			return err
		}

		if err := r.goldenCall(cmd, out, func(want provider.SnapshotEvidence) error {
			got, err = fp.GoldenFingerprint(ctx, cmd.Snapshot, want)

			return err
		}); err != nil {
			return err
		}
	} else {
		fp, err := capability[provider.HostFingerprinter](r.provider, "fingerprint this host")
		if err != nil {
			return err
		}

		if got, err = fp.Fingerprint(ctx, cmd.Image); err != nil {
			return err
		}
	}

	if got == "" {
		return errors.New("this host answered an empty fingerprint, which is none")
	}

	out.Fingerprint = got

	return nil
}

// withDeny is policy refusing the operator's deny list (#1320) as the wire carries it, for
// what names (a workspace, a browser session): one that does not read is an error, never a
// list dropped. None is policy as it is.
func withDeny(policy *egress.Policy, raw []string, what string) (*egress.Policy, error) {
	if len(raw) == 0 {
		return policy, nil
	}

	deny := make([]netip.Prefix, 0, len(raw))

	for _, r := range raw {
		p, err := netip.ParsePrefix(r)
		if err != nil {
			return nil, fmt.Errorf("the %s's deny list's %q is not a network", what, r)
		}

		deny = append(deny, p)
	}

	out, err := policy.WithDeny(deny)
	if err != nil {
		return nil, fmt.Errorf("the %s's deny list: %w", what, err)
	}

	return out, nil
}

// workspaceSpec is the spec a workspace's VMM is started from, with home its owner's
// home attached for it, or nil for none.
//
// ITS NETWORK OR NOTHING: a workspace's egress is always a list (ADR-017), so a command
// that names none, or one whose list does not compile, starts nothing. A workspace with a
// home reaches its storage network too, by the mark the host's guard admits (#513).
func workspaceSpec(name string, cmd nodeapi.WorkspaceCommand, deliveries provider.WorkspaceDeliveries,
	home HomeAttachment, fork *provider.CheckoutFork,
) (provider.Spec, error) {
	if cmd.Network == nil {
		return provider.Spec{}, errors.New("a workspace's command names its network, and this one names none")
	}

	// A LIST OF ALLOWED HOSTS IS A BROWSER SESSION'S (#1031): a workspace naming one says something
	// the plane did not mean, and starts nothing rather than running without it.
	if len(cmd.Network.Hosts) > 0 {
		return provider.Spec{}, errors.New("the workspace's network names a browser session's list of allowed hosts")
	}

	policy, err := egress.Compile(cmd.Network.Allow)
	if err != nil {
		return provider.Spec{}, fmt.Errorf("the workspace's egress list: %w", err)
	}

	// FULL IS EVERY PUBLIC DESTINATION AND NOTHING ELSE (#1320): a list beside it says
	// something the plane did not mean, and starts nothing.
	if cmd.Network.Public {
		if len(cmd.Network.Allow) > 0 {
			return provider.Spec{}, errors.New("the workspace's egress is every public destination and names a list " +
				"as well")
		}

		policy = egress.Public()
	}

	// THE OPERATOR'S DENY LIST, at every level: one that does not read starts nothing.
	if policy, err = withDeny(policy, cmd.Network.Deny, "workspace"); err != nil {
		return provider.Spec{}, err
	}

	if home.Guest.Kind != "" {
		guest := home.Guest
		deliveries.Home = &guest
		deliveries.HomeTunnel, deliveries.HomeServed = home.Tunnel, home.Commit

		// AN NFS HOME IS REACHED ON THE GUEST'S OWN GATEWAY, which its namespace admits, and
		// its egress is given no storage network.
		if len(home.Storage) > 0 {
			if policy, err = policy.WithStorage(home.Storage); err != nil {
				return provider.Spec{}, fmt.Errorf("the workspace's egress to its home: %w", err)
			}
		}
	}

	ws := &provider.WorkspaceSpec{
		WorkspaceID: cmd.Workspace, Volume: cmd.Volume, Owner: cmd.Owner,
		Organisation: cmd.Organisation, Repository: cmd.Repository, OwnerID: cmd.OwnerID,
		PreviewPorts: slices.Clone(cmd.Network.PreviewPorts),
		Deliveries:   deliveries,
		Name:         cmd.Name, AgentConversation: cmd.AgentConversation, AgentResume: cmd.AgentResume,
		AgentPrompt: cmd.AgentPrompt, AgentPermissionMode: cmd.AgentPermissionMode,
		Fork: fork,
	}

	// THE DIRECTORIES ITS HOME PERSISTS, only beside a home attached (#1339): kept only in a
	// home, so a start without one names none to its guest.
	if home.Guest.Kind != "" {
		for _, d := range cmd.Deliveries {
			if d.Kind == nodeapi.DeliveryHome && d.Home != nil {
				ws.HomePersist = slices.Clone(d.Home.Persist)
			}
		}
	}

	// THE GOLDEN A LAUNCH OR A FORK RESTORES, by its snapshot's name, which is the golden's
	// id (alloc.RequestGoldenBuild); a resume names none, and a snapshot that is no id names
	// none either, since its guest would refuse to say which workspace it is over it.
	if workspace.CheckID(cmd.Snapshot) == nil {
		ws.GoldenID = cmd.Snapshot
	}

	if cmd.Clone != nil {
		ws.Clone = &provider.CheckoutClone{Ref: cmd.Clone.Ref, Setup: cmd.Clone.Setup}
	}

	for _, p := range cmd.Network.Previews {
		ws.PreviewURLs = append(ws.PreviewURLs, provider.PreviewURL{Port: p.Port, URL: p.URL})
	}

	if err := ws.CheckPreviewPorts(); err != nil {
		return provider.Spec{}, fmt.Errorf("the workspace's preview ports: %w", err)
	}

	if err := ws.CheckPreviewURLs(); err != nil {
		return provider.Spec{}, fmt.Errorf("the workspace's preview URLs: %w", err)
	}

	return provider.Spec{
		Name: name, Image: cmd.Image, VCPU: cmd.VCPU, Memory: cmd.Memory, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadWorkspace, Egress: policy, Workspace: ws,
	}, nil
}

func (r *Runner) workspaceLaunch(
	ctx context.Context, kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand,
	deliveries provider.WorkspaceDeliveries, home *agentauth.HomeRequest, out *nodeapi.WorkspaceResult,
) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		out.NothingStarted = true

		return err
	}

	// WHETHER AN INSTANCE IS THERE IS ASKED FIRST: a refusal below may claim nothing
	// started only for a compute the provider finds no instance of. One there and not
	// running is not refused here, but on a node still learning its own address (#1511),
	// where it is could-not-tell: the provider reconciles it (a fork whose VMM ended is
	// torn down on proof, its checkout kept), and only then can nothing started be said
	// of it.
	inst, started, err := r.provider.Find(ctx, name)
	if err != nil {
		return fmt.Errorf("find %s: %w", name, err)
	}

	running := started && inst != nil && inst.Running
	learning := ownAddressLearned(r.provider) != nil

	host, err := capability[provider.WorkspaceHost](r.provider, "run a workspace")
	if err != nil {
		// NO WORKSPACE EVER RAN ON A BACKEND THAT CANNOT RUN ONE, so absence is enough.
		out.NothingStarted = !started

		return err
	}

	if !started {
		if err := host.WorkspaceReady(ctx); err != nil {
			out.NothingStarted, out.NotAttempted = true, true

			return err
		}

		if err := ownAddressLearned(r.provider); err != nil {
			out.NothingStarted, out.NotAttempted = true, true

			return err
		}
	} else if !running {
		// ONE THERE AND NOT RUNNING IS RESTORED AGAIN BY THE PROVIDER, which its egress would refuse
		// while the address is unlearned and which might then answer stopped: could-not-tell, so it
		// is asked again (#1511).
		if err := ownAddressLearned(r.provider); err != nil {
			return err
		}
	}

	// ITS CHECKOUT ONLY IN THE STORE IT NAMES (#1085): a node now on another store would
	// claim the checkout there while the ledger names the first, and a later discard
	// would prove the wrong one gone. Nothing is started for it here, and the start
	// NEVER ANSWERS THAT NOTHING STARTED: an earlier attempt may have attached the
	// checkout and its guest written to it, and this node cannot read the mark that says
	// so in a store it is not on. With no instance there its VMM is proved gone and the
	// checkout is kept for a person to recover; with one, it cannot tell.
	if cmd.Store != "" {
		pinned, err := r.onStore(ctx, cmd.Store, "claimed")
		if err != nil {
			out.Stopped = !started

			return err
		}

		ctx = pinned
	}

	// A FORK ONLY WHERE ITS COPY CAN BE MADE, AND ONLY OF A VIEW IT NAMES WHOLE, refused
	// before anything is restored: a backend that cannot fork would restore a VMM that is
	// never a workspace (#1070), and one whose guest copies the view is given it with its
	// launch (#1150).
	var (
		copier provider.WorkspaceForker
		fork   *provider.CheckoutFork
	)

	if kind == nodeapi.CommandWorkspaceFork {
		if copier, err = capability[provider.WorkspaceForker](r.provider, "fork a workspace"); err != nil {
			out.NothingStarted, out.NotAttempted = !started, !started

			return err
		}

		if cmd.View == "" || cmd.ViewSnap == "" || cmd.ViewWorkspace == "" || guestclone.CheckBranch(cmd.Branch) != nil {
			out.NothingStarted, out.NotAttempted = !started, !started

			return errors.New("a fork names its view, the view's snapshot and workspace, and a branch git takes")
		}

		fork = &provider.CheckoutFork{
			View:   provider.CheckoutView{ID: cmd.View, Workspace: cmd.ViewWorkspace, Snap: cmd.ViewSnap},
			Branch: cmd.Branch,
		}
	}

	if cmd.Golden == nil {
		r.answerFailedStart(ctx, host, name, cmd.Volume, learning, out)

		return errors.New("a workspace starts from a golden, and the command names none")
	}

	// WHENEVER IT IS NOT FOUND RUNNING, since the provider may restore afresh (a fork it
	// tears down, or one gone since this Find); asking again costs nothing.
	if !running && r.power != nil {
		r.power.RestoreBeforeLaunch(ctx, cmd.Compute)
	}

	// WHETHER A SCHEDULED RUN'S CHECKOUT WAS EVER ATTACHED BEFORE THIS ATTEMPT (#1321), read
	// before it restores: a fork this attempt refuses for a golden too old never mounted it, but
	// an earlier attempt of the same compute may have released a guest that wrote to it, so only a
	// checkout fresh before this attempt may be answered as one nothing started on.
	fresh := false
	if kind == nodeapi.CommandWorkspaceLaunch && cmd.AgentPrompt != "" && cmd.Volume != "" {
		held, err := host.CheckoutMayHoldData(ctx, cmd.Volume)
		fresh = err == nil && !held
	}

	// THE OWNER'S HOME, ATTACHED FOR THIS COMPUTE BEFORE ANYTHING IS RESTORED (#513), and
	// asked again of one that runs as the rest is: provisioning is idempotent, and a fork
	// whose home was never mounted is held at its checkout until it is. An attach that
	// fails is could-not-tell, and the start is asked again.
	attached, err := r.attachStartHome(ctx, cmd.Compute, home)
	if err != nil {
		r.answerFailedStart(ctx, host, name, cmd.Volume, learning, out)

		return r.homeNotAttached(ctx, cmd.Compute, err, out)
	}

	// ASKED EVEN OF ONE THAT RUNS, because a launch is idempotent by its instance name
	// and finishes what an earlier one did not: a restore whose checkout was never
	// attached runs, and is no workspace until it is (#976).
	spec, err := workspaceSpec(name, cmd, deliveries, attached, fork)
	if err != nil {
		r.answerFailedStart(ctx, host, name, cmd.Volume, learning, out)

		return err
	}

	launched, err := host.LaunchWorkspace(ctx, spec, cmd.Snapshot, providerSnapshotEvidence(*cmd.Golden))
	if err != nil {
		out.Absent = errors.Is(err, provider.ErrGoldenAbsent)
		out.GoldenTooOld = errors.Is(err, provider.ErrGoldenTooOld)
		out.GoldenRevision, _ = provider.TooOldRevision(err)

		if kind == nodeapi.CommandWorkspaceFork {
			forkRefused(err, out)
		}

		// A CREATE REFUSED WHILE HELD FOR A GOLDEN TOO OLD (#1321) never released its fork, so its
		// guest never mounted its checkout: one fresh before this attempt holds nothing of its
		// owner's, and nothing started, once its instance is proved gone, so its storage is
		// discarded rather than kept for a recovery nobody needs. Anything else is judged as any
		// failed start is, its checkout kept where an earlier attempt may have written to it.
		//
		// AND A START ITS EGRESS REFUSED FOR THE OWN ADDRESS (#1509) is one on a node that could not
		// vouch for it, whatever is read after: a probe that answers between the refusal and that read
		// would otherwise make a refused restore read as nothing started.
		if out.GoldenTooOld && fresh && r.nothingStarted(ctx, name) {
			out.NothingStarted = true
		} else {
			r.answerFailedStart(ctx, host, name, cmd.Volume, learning || errors.Is(err, egress.ErrOwnAddressUnlearned),
				out)
		}

		return fmt.Errorf("start workspace %s from golden snapshot %s: %w", cmd.Workspace, cmd.Snapshot, err)
	}

	if launched != nil {
		secretsResult(launched.Secrets, out)
		out.TokenUnsupported = launched.TokenUnsupported
		out.HomePersistUnsupported = launched.HomePersistUnsupported
		out.CheckoutBytes = max(launched.CheckoutBytes, 0)
	}

	if kind != nodeapi.CommandWorkspaceFork {
		return nil
	}

	// THE COPY, AFTER THE RESTORE AND BEFORE ANYTHING IS PUBLISHED: a fork whose copy
	// fails is answered as a start that did not finish, its VMM still charged, and the
	// plane asks again, the restore found running and the copy run once more; it is
	// never a workspace until a copy succeeds, and a destroy request ends it. A copy that
	// will never be made says why, and the plane ends the fork.
	if err := copier.ForkCheckout(ctx, name, fork.View, fork.Branch); err != nil {
		forkRefused(err, out)

		return err
	}

	return nil
}

// forkRefused answers a view or a fork refused for good with its reason, one of the wire's
// closed set; a reason outside it is answered as a plain error, asked again.
func forkRefused(err error, out *nodeapi.WorkspaceResult) {
	refused, ok := errors.AsType[*provider.ForkRefused](err)
	if !ok {
		return
	}

	if reason := nodeapi.ForkRefusal(refused.Reason); reason.Valid() {
		out.ForkRefused = reason
	}
}

func (r *Runner) workspaceResume(ctx context.Context, cmd nodeapi.WorkspaceCommand,
	deliveries provider.WorkspaceDeliveries, home *agentauth.HomeRequest, out *nodeapi.WorkspaceResult,
) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		out.NothingStarted = true

		return err
	}

	host, err := capability[provider.WorkspaceSuspender](r.provider, "resume a workspace")
	if err != nil {
		// NOTHING STARTED ONLY WHERE NOTHING IS THERE: an instance found, or one the
		// backend cannot say about, may be what an earlier process started.
		absent := r.provablyAbsent(ctx, cmd.Compute)
		out.NothingStarted, out.NotAttempted = absent, absent

		return err
	}

	// ITS GENERATION OPENED ONLY UNDER ITS KEY (#514), checked before anything is attached,
	// claimed or handed over for it, a resume asked again included. NOT ATTEMPTED, never
	// nothing-started: a plane that sends a resume without its key is one a version behind,
	// which ends a nothing-started resume for good, and settles a plain error as an answer
	// lost, sending the workspace to recovery; one not attempted it places again and asks
	// again, until it is upgraded. A VMM an earlier resume started stays as it is.
	sealer, err := r.generationSealer(cmd)
	if err != nil {
		out.NotAttempted = true

		return err
	}

	// A RESUME ASKED AGAIN IS STARTED ONLY ONCE ITS VMM WAS RELEASED, never because it runs:
	// a resumed guest runs held at its barrier before it is woken (#514), as a restored fork
	// runs before it is proved unique (#938). One not released is asked of the backend again.
	started, found, err := r.resumeStarted(ctx, host, name)
	if err != nil {
		return err
	}

	// A RESUME ASKED AGAIN AND FOUND RUNNING IS ANSWERED ONLY ONCE ITS GUEST HOLDS WHAT IT
	// CARRIES (#1001, #1008): the token and the secrets are handed over as a deliver hands
	// them, or the resume says it could not tell, rather than acknowledge what the guest
	// never got.
	if started {
		// ITS EFS HOME TOO (#1275): a node restarted since the resume holds no tunnel for the
		// guest's mount, which would otherwise wait for the next renewal. A CephFS home needs
		// nothing here, its guest reaching the cluster itself.
		if home != nil && home.EFS != nil {
			if err := r.renewHome(ctx, cmd.Compute, name, cmd.Workspace, *home); err != nil {
				return err
			}
		}

		if deliveries.RepositoryToken == nil && deliveries.Secrets == nil {
			return nil
		}

		return r.handOver(ctx, name, cmd.Workspace, deliveries, out)
	}

	// A VMM FOUND, NOT YET RELEASED, MAY HOLD ITS GUEST (#514): nothing below answers it nothing
	// started, and only the backend, asked again, finishes or ends it.
	nothing := !found

	if err := host.WorkspaceReady(ctx); err != nil {
		out.NothingStarted, out.NotAttempted = nothing, nothing

		return err
	}

	// A RESUME REFUSED FOR AN ADDRESS NOT YET LEARNED WOULD SEND ITS WORKSPACE TO RECOVERY, so it
	// is answered not attempted before anything is claimed (#1511).
	if err := ownAddressLearned(r.provider); err != nil {
		out.NothingStarted, out.NotAttempted = nothing, nothing

		return err
	}

	if cmd.GenerationEvidence == nil {
		out.NothingStarted = nothing

		return errors.New("a resume names the generation it runs, and the command names none")
	}

	if r.power != nil {
		r.power.RestoreBeforeLaunch(ctx, cmd.Compute)
	}

	// THE OWNER'S HOME, ATTACHED BEFORE THE GENERATION IS CLAIMED (#513): a resume runs at
	// most once, so nothing is claimed for one whose home cannot be attached.
	attached, err := r.attachStartHome(ctx, cmd.Compute, home)
	if err != nil {
		// NOR IS THE HOME'S KEY REVOKED FOR A VMM FOUND, whose guest may hold it.
		if found {
			return fmt.Errorf("attach the home of %s, found on this host: %w", name, err)
		}

		out.NothingStarted = true

		return r.homeNotAttached(ctx, cmd.Compute, err, out)
	}

	spec, err := workspaceSpec(name, cmd, deliveries, attached, nil)
	if err != nil {
		out.NothingStarted = nothing

		// A DENY LIST THAT COVERS ITS HOME'S STORAGE NETWORK (#1470) is the operator's to fix, and its
		// generation is unclaimed: answered not attempted once the home this resume attached is let
		// go of, so it is asked again, and resumes once the deny list leaves that network, never sent
		// to recovery; saying which entry and which network, the operator's own configuration.
		if denied, ok := errors.AsType[*egress.DenyCoversStorage](err); ok && nothing {
			err := r.homeNotAttached(ctx, cmd.Compute, err, out)

			// SAID ONLY BESIDE NOT ATTEMPTED: a home that could not be let go of leaves the answer
			// could-not-tell, which carries no reason to retry for.
			if out.NotAttempted {
				out.StorageDenied = &nodeapi.StorageDenial{Deny: denied.Deny.String(),
					Storage: denied.Storage.String()}
			}

			return err
		}

		return err
	}

	resumed, err := host.ResumeWorkspace(ctx, spec, providerGenerationEvidence(*cmd.GenerationEvidence), sealer)
	if err != nil {
		// A RESUME REFUSED FOR THE OWN ADDRESS, OR ON A NODE THAT CAN NO LONGER VOUCH FOR IT (#1509), says
		// neither: the answer goes stale with the clock between the read above and its egress, and a
		// resume answered nothing started is sent to recovery, where this one is asked again.
		if !errors.Is(err, egress.ErrOwnAddressUnlearned) && ownAddressLearned(r.provider) == nil {
			out.NothingStarted = r.nothingStarted(ctx, name)
		}

		// A RESUME ENDED AFTER ITS GUEST WAS ASKED TO WAKE MAY HAVE RUN (#514): never nothing started,
		// so the plane finds its VMM gone and stops it, as a resume whose answer was lost.
		if errors.Is(err, provider.ErrResumeMayHaveRun) {
			out.NothingStarted = false
		}

		// A HOST THAT CANNOT HOLD THE RESUME NOW (#514), its generation unclaimed, is asked again rather
		// than send its workspace to recovery, as one whose host is not ready for any workspace is.
		if errors.Is(err, provider.ErrWorkspaceNotReady) && out.NothingStarted {
			out.NotAttempted = true
		}

		return fmt.Errorf("resume workspace %s: %w", cmd.Workspace, err)
	}

	// WHAT BECAME OF ITS TOKEN AND ITS SET, as a launch answers it (#1380): a guest that
	// holds no token is said, never taken as one that took it.
	if resumed != nil {
		secretsResult(resumed.Secrets, out)
		out.TokenUnsupported = resumed.TokenUnsupported
	}

	return nil
}

func (r *Runner) workspaceSuspend(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	host, err := capability[provider.WorkspaceSuspender](r.provider, "suspend a workspace")
	if err != nil {
		return err
	}

	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	if err := workspace.CheckID(cmd.Generation); err != nil {
		return fmt.Errorf("the command's generation: %w", err)
	}

	// NOTHING WRITTEN IN THE CLEAR (#514): a command without its key, or a node that
	// seals nothing, captures nothing.
	sealer, err := r.generationSealer(cmd)
	if err != nil {
		return err
	}

	// ITS OWNER'S HOME IS SETTLED BY THE GUEST'S OWN BARRIER (#514, #1316): the agent ended,
	// the applications frozen, the home and the checkout synced and the home unmounted,
	// all before the VM is paused, which the backend's suspend asks and answers only once
	// the guest said it.
	ev, teardown, err := host.SuspendWorkspace(ctx, provider.SuspendRequest{
		Instance: name, Generation: cmd.Generation, Sealer: sealer, EndHolders: cmd.EndHolders,
	})

	// THE HOLDERS ITS GUEST NAMED, apart from its error (#514 (d)): those it refused for, and those it
	// ended, whether or not the suspend was carried out.
	if refused, ok := errors.AsType[*provider.HoldersRefused](err); ok {
		out.Holders = wireHolders(refused.Holders)
	}

	if ended, ok := errors.AsType[*provider.HoldersEnded](err); ok {
		out.EndedHolders = wireHolders(ended.Holders)
	}

	if errors.Is(err, provider.ErrSuspendAborted) {
		out.Aborted = true

		// AN AGENT THAT DID NOT END IN TIME IS SAID SO (#1682): the plane asks such a suspension
		// again, once, a little later.
		if errors.Is(err, provider.ErrSuspendAgentBusy) {
			out.AbortedFor = nodeapi.AbortedForAgent
		}

		// A GUEST WHOSE CHECKOUT SERVICE DID NOT LISTEN YET IS SAID SO (#2186): its barrier was never asked, and
		// the plane asks the suspension again, backing off, until its bound. A VMM that ended listens
		// to nothing either, and is no guest that will be ready.
		if out.AbortedFor == "" && errors.Is(err, provider.ErrNoGuestListener) &&
			!errors.Is(err, provider.ErrSuspendVMMEnded) {
			out.AbortedFor = nodeapi.AbortedForGuest
		}

		// A VMM PROVED ENDED IS SAID SO (#1798): its workspace runs on nothing, and needs recovery.
		if errors.Is(err, provider.ErrSuspendVMMEnded) {
			out.Ended = true
		}

		return err
	}

	if err != nil {
		return fmt.Errorf("suspend workspace %s: %w", cmd.Workspace, err)
	}

	wire := wireGenerationEvidence(ev)
	out.Generation = &wire
	out.Stopped = teardown == provider.TeardownStopped

	if ev.Ended != nil {
		out.EndedHolders = wireHolders(*ev.Ended)
	}

	// A SUSPEND THAT ANSWERED IS A HOME SETTLED, whose barrier synced and unmounted it, when
	// the compute had one: the command named it, or this node recorded giving it.
	if r.hadHome(cmd) {
		out.HomeSettled = true
	}

	return nil
}

// wireHolders is h as the wire carries it, nil for none.
func wireHolders(h workspace.Holders) *nodeapi.WorkspaceHolders {
	if h.Empty() {
		return nil
	}

	out := &nodeapi.WorkspaceHolders{More: h.More}
	for _, one := range h.Named {
		out.Named = append(out.Named, nodeapi.WorkspaceHolder{PID: one.PID, User: one.User, Command: one.Command,
			Path: one.Path})
	}

	return out
}

// hadHome is whether cmd's compute was given a home: the command names one or says the ledger
// holds it to one, or this node recorded giving one, or cannot tell, which is answered as one given.
func (r *Runner) hadHome(cmd nodeapi.WorkspaceCommand) bool {
	if homeHint(cmd) != nil || cmd.KeepHome != nil && cmd.KeepHome.Owed {
		return true
	}

	_, found, err := r.readHomeRecord(cmd.Compute)

	return err != nil || found
}

func (r *Runner) workspaceView(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	host, err := capability[provider.WorkspaceForker](r.provider, "take a view of a workspace")
	if err != nil {
		return err
	}

	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	// ITS CHECKOUT ONLY IN THE STORE THE VIEW NAMES (#1085).
	if cmd.Store != "" {
		pinned, err := r.onStore(ctx, cmd.Store, "viewed")
		if err != nil {
			return err
		}

		ctx = pinned
	}

	snap, err := host.TakeView(ctx, name, cmd.Workspace, cmd.View)
	if err != nil {
		forkRefused(err, out)

		return fmt.Errorf("take view %s of workspace %s: %w", cmd.View, cmd.Workspace, err)
	}

	out.ViewSnap = snap

	return nil
}

func (r *Runner) workspaceReleaseView(ctx context.Context, cmd nodeapi.WorkspaceCommand) error {
	host, err := capability[provider.WorkspaceForker](r.provider, "release a view")
	if err != nil {
		return err
	}

	// A VIEW IS RELEASED ONLY IN THE STORE IT WAS TAKEN IN: one this node's store does not
	// hold is not gone for that.
	if cmd.Store != "" {
		pinned, err := r.onStore(ctx, cmd.Store, "released")
		if err != nil {
			return err
		}

		ctx = pinned
	}

	return host.ReleaseView(ctx, provider.CheckoutView{ID: cmd.View, Workspace: cmd.ViewWorkspace, Snap: cmd.ViewSnap})
}

// workspaceDestroy stops a workspace compute's VMM and answers whether that is
// proved: by the backend's synchronous confirmation, or by Find positively finding
// no instance under the compute's name. Once it is, the home the command names is
// detached from this compute (#513).
func (r *Runner) workspaceDestroy(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	// A REMOVAL THAT WAITED FOR ITS HOME is over once its owner discards.
	r.homeAsks.done(cmd.Compute)

	inst, found, err := r.provider.Find(ctx, name)
	if err != nil {
		return fmt.Errorf("find %s: %w", name, err)
	}

	if !found {
		out.Stopped = true
		r.browsers.forget(cmd.Compute)
		r.forgetProfiles(cmd.Compute)

		return r.detachHome(ctx, cmd, out)
	}

	// ITS OWNER'S HOME SETTLED FIRST (#1316): the VMM is stopped with no warning its guest
	// sees, so the guest ends its agent and writes the home back before it is.
	asked := r.settleHome(ctx, cmd, inst.ID, false, out)

	// A BROWSER SESSION'S VMM ONLY WHILE ITS RECORD SAYS IT IS THAT SESSION'S (#1138), where the
	// command names its session and the backend can hold the teardown to it: an instance recorded
	// as another's is left as it is, and so is its charge.
	destroy := r.provider.Destroy
	if cmd.BrowserSession != "" {
		if held, err := capability[provider.BrowserTeardown](r.provider, "hold a teardown to its session"); err == nil {
			destroy = func(ctx context.Context, id string) (provider.Teardown, error) {
				return held.DestroyBrowser(ctx, id, cmd.BrowserSession)
			}
		}
	}

	teardown, err := destroy(ctx, inst.ID)
	if err != nil {
		return fmt.Errorf("destroy %s: %w", name, err)
	}

	out.Stopped = teardown == provider.TeardownStopped
	if out.Stopped {
		r.settleOutlived(asked, out)
	}

	// A BROWSER SESSION'S START IS FORGOTTEN WITH ITS VMM: a launch of a new one under
	// this compute is a new start. Its profiles go with it (#1023).
	if out.Stopped {
		r.browsers.forget(cmd.Compute)
		r.forgetProfiles(cmd.Compute)

		return r.detachHome(ctx, cmd, out)
	}

	return nil
}

// detachHome ends what a destroyed compute was given to its owner's home, once its VMM
// is proved gone: its key, which no other workspace of the owner holds. ONLY THEN IS THE
// DESTROY ANSWERED: a detach that fails answers the destroy as an error, so the plane
// asks again, finds the VMM gone, and detaches again, and the compute stays charged
// until its home is let go of, the obligation being the compute's.
func (r *Runner) detachHome(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	hint := homeHint(cmd)

	// NOT STOPPED UNTIL ITS HOME IS LET GO OF: an answer read without its OK would
	// otherwise release the compute's charge with its key still live.
	if err := r.releaseHome(ctx, cmd.Compute, hint); err != nil {
		out.Stopped = false

		return err
	}

	return nil
}

// settleHome asks the guest of instance, whose compute has a home, to settle it before
// its VMM is stopped (#1316): to end its coding agent and write the home back, or, for a
// suspend (sync), only to write it back. What became of it is answered in out: settled on
// the guest's word alone, and anything else unsettled for a reason of the set. A command
// naming no home asks nothing.
func (r *Runner) settleHome(ctx context.Context, cmd nodeapi.WorkspaceCommand, instance string, sync bool,
	out *nodeapi.WorkspaceResult,
) time.Time {
	// A COMMAND NAMING NO HOME IS SETTLED STILL when this node recorded one for the compute,
	// or cannot tell: the plane sends no name when it could not read it.
	if !r.hadHome(cmd) {
		return time.Time{}
	}

	settler, ok := r.provider.(provider.HomeSettler)
	if !ok {
		out.HomeUnsettled = provider.UnsettledTooOld

		return time.Time{}
	}

	asked := time.Now()

	var err error
	if sync {
		err = settler.SyncHome(ctx, instance)
	} else {
		err = settler.SettleHome(ctx, instance)
	}

	if why := provider.UnsettledWhy(err); why != "" {
		r.log.Warn("a workspace's guest did not settle its owner's home before its VMM was stopped; what the home "+
			"holds of its last writes is could-not-tell", "compute", cmd.Compute, "workspace", cmd.Workspace,
			"reason", why, "error", err)

		out.HomeUnsettled = why

		return asked
	}

	out.HomeSettled = true

	return asked
}

// settleHeld is how long a settle holds, from before it was asked.
func (r *Runner) settleHeld() time.Duration {
	if r.settleHolds == 0 {
		return provider.SettleHolds
	}

	return r.settleHolds
}

// settleOutlived answers a settle asked at asked as could-not-tell once the stop it came
// before is proved later than its hold (#1316): the guest's hold on its agent may have lapsed
// first, and a start queued at its boot run and written to the home before the kill.
func (r *Runner) settleOutlived(asked time.Time, out *nodeapi.WorkspaceResult) {
	holds := r.settleHeld()
	if out.HomeSettled && !asked.IsZero() && time.Since(asked) >= holds {
		r.log.Warn("a workspace's VMM was stopped after its settle's hold; what its home holds of its last writes "+
			"is could-not-tell", "held", holds, "since", time.Since(asked))

		out.HomeSettled, out.HomeUnsettled = false, provider.UnsettledUnanswered
	}
}

// homeNotAttached answers a start whose home could not be attached, or a resume its deny list
// refused beside the home it attached (#1470): what the attach
// may have given is let go of, and a start that then provably started nothing is
// answered not attempted, so the plane asks it again rather than refuse it. A cluster
// that did not answer for a moment would otherwise end a new workspace (a refused
// create is destroyed) or send a resumed one to recovery. One whose VMM is gone and whose
// checkout may hold its guest's writes is still answered stopped, which is recovery's.
func (r *Runner) homeNotAttached(ctx context.Context, compute string, failed error, out *nodeapi.WorkspaceResult,
) error {
	// A KEY THAT MAY LIVE WHERE NO RECORD SAYS is released by no record: the start is
	// could-not-tell, its record kept, and nothing is asked of the store again.
	if errors.Is(failed, errStoreMoved) {
		out.NothingStarted, out.Stopped, out.NotAttempted = false, false, false

		return failed
	}

	err := errors.Join(failed, r.releaseFailedHome(ctx, compute, failed, out))

	// A STOPPED START STAYS STOPPED, which is recovery's; its record was let go of here, so
	// the one exit finds none and asks the cluster nothing again.
	if out.NothingStarted {
		out.NothingStarted, out.NotAttempted = false, true
	}

	return err
}

// releaseFailedHome lets go of what a failed start's compute was given to its owner's
// home, once the start (failed) is answered as one that left no VMM: the plane then
// records the compute refused or gone and never sends it a destroy, so this is the one
// moment its key is revoked. Asked at the one exit of every start, and with or without a
// home on the command, since an earlier attempt's record decides. A home that cannot be
// let go of answers the start as could-not-tell, so the plane asks again, rather than
// leave a key no destroy will ever name. A start whose VMM may still run keeps its key,
// which its destroy revokes; one not attempted asks nothing, since an earlier attempt's
// VMM may run.
func (r *Runner) releaseFailedHome(ctx context.Context, compute string, failed error, out *nodeapi.WorkspaceResult,
) error {
	if failed == nil || out.NotAttempted || (!out.NothingStarted && !out.Stopped) {
		return nil
	}

	// A COMPUTE THAT IS NOT ONE WAS NEVER RECORDED, and nothing is asked of it.
	if valid := workspace.CheckID(compute) == nil; !valid {
		return nil
	}

	// BY THE RECORD ALONE, NEVER A HINT: it is written before anything is given, so no
	// record is proof this node gave this compute nothing, and a refusal that came before
	// the attach asks the cluster nothing.
	if err := r.releaseHome(ctx, compute, nil); err != nil {
		out.NothingStarted, out.Stopped, out.NotAttempted = false, false, false

		return fmt.Errorf("its VMM is gone and its home's key could not be revoked, so whether the start is over "+
			"could not be told: %w", err)
	}

	return nil
}

// checkClone refuses a clone on any command but a workspace's launch, at a ref the guest's
// grammar refuses, or beside no repository token.
func checkClone(kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand) error {
	if cmd.Clone == nil {
		return nil
	}

	if kind != nodeapi.CommandWorkspaceLaunch {
		return fmt.Errorf("the %s carries a clone, which only a workspace's launch does", kind)
	}

	if err := guestclone.CheckRef(cmd.Clone.Ref); err != nil {
		return fmt.Errorf("the launch's clone: %w", err)
	}

	// A CLONE RIDES ONLY BESIDE A REPOSITORY TOKEN (#1150), as the plane holds it.
	if !slices.ContainsFunc(cmd.Deliveries, func(d nodeapi.WorkspaceDelivery) bool {
		return d.Kind == nodeapi.DeliveryRepositoryToken
	}) {
		return errors.New("the launch carries a clone and no repository token")
	}

	return nil
}

// workspaceClone answers what became of a running workspace's clone, as its guest says
// (#1150), and touches nothing. Anything the backend cannot tell is an error, which the
// plane reads as a clone still pending.
func (r *Runner) workspaceClone(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	if err := workspace.CheckID(cmd.Workspace); err != nil {
		return fmt.Errorf("the command's workspace: %w", err)
	}

	reporter, err := capability[provider.CloneReporter](r.provider, "say what became of a workspace's clone")
	if err != nil {
		return err
	}

	o, err := reporter.CloneOutcome(ctx, name, cmd.Workspace)
	if err != nil {
		return fmt.Errorf("what became of %s's clone: %w", name, err)
	}

	// ONE ANSWER, CARRIED ONLY WHOLE: one of the host's own (its golden predates the clone,
	// or it never asked) with nothing of the guest's beside it, or the guest's word in a
	// form a guest of this billet's writes. Anything else is could-not-tell.
	switch {
	case o.GoldenPredates && o.NotAsked:
		return fmt.Errorf("what became of %s's clone: the backend answered both that its golden predates the "+
			"clone and that it never asked", name)
	case o.GoldenPredates || o.NotAsked:
		if o.Outcome != (guestclone.Outcome{}) {
			return fmt.Errorf("what became of %s's clone: the backend answered its own word and the guest's", name)
		}
	default:
		if err := o.Check(); err != nil {
			return fmt.Errorf("what became of %s's clone: %w", name, err)
		}
	}

	out.Clone = &nodeapi.CloneOutcome{State: string(o.State), Reason: string(o.Reason), Commit: o.Commit,
		GoldenPredates: o.GoldenPredates, NotAsked: o.NotAsked}

	return nil
}

// workspaceFind answers whether a workspace compute's instance exists, and touches
// nothing but what its backend's RestoredReleased ends: a resume held unwoken that no call
// carries (#514). A provider that cannot tell answers an error, never an absence.
func (r *Runner) workspaceFind(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	inst, found, err := r.provider.Find(ctx, name)
	if err != nil {
		return fmt.Errorf("find %s: %w", name, err)
	}

	out.Found = found
	out.Running = found && inst.Running
	out.Ended = found && !inst.Running && inst.Ended

	// THE SIZE OF THE CHECKOUT IT HOLDS, read from its device (#516), which measures a workspace
	// that launched before its size was read.
	if found {
		out.CheckoutBytes = max(inst.CheckoutBytes, 0)
		out.RootBytes = max(inst.RootBytes, 0)
	}

	// RUNNING ONLY ONCE RELEASED, where the backend can say (#938, #1070): the plane
	// finishes a resume whose answer was lost on this answer, and a restored fork runs
	// before it is proved unique. Not yet released, or unreadable, is could-not-tell,
	// and the plane asks again.
	if suspender, ok := r.provider.(provider.WorkspaceSuspender); ok && out.Running {
		released, err := suspender.RestoredReleased(ctx, name)

		switch {
		case err != nil:
			return fmt.Errorf("ask whether %s was released: %w", name, err)
		case !released:
			return fmt.Errorf("%s runs and is not yet proved unique and released", name)
		}
	}

	return nil
}

// lostRootDiscard discards the root disk of a compute lost with another host of this node's store (#2336), in that
// store alone and under one binding to it.
func (r *Runner) lostRootDiscard(ctx context.Context, cmd nodeapi.WorkspaceCommand) error {
	discarder, err := capability[provider.LostRootDiscarder](r.provider, "discard a root disk another host was lost with")
	if err != nil {
		return err
	}

	if cmd.Compute == "" || cmd.Store == "" {
		return errors.New("the discard names no compute or no store, so no root disk is discarded here")
	}

	pinned, err := r.storePinned(ctx, cmd.Store)
	if err != nil {
		return fmt.Errorf("the lost root disk in %s is not discarded here: %w", cmd.Store, err)
	}

	ids, err := capability[provider.GoldenStore](r.provider, "say which store it is on")
	if err != nil {
		return err
	}

	switch id, err := ids.StoreID(pinned); {
	case err != nil:
		return fmt.Errorf("read which store this node is on, so the lost root disk in %s is not discarded here: %w",
			cmd.Store, err)
	case id != cmd.Store:
		return fmt.Errorf("this node is on store %s, not %s, so the lost root disk is not discarded here", id, cmd.Store)
	}

	return discarder.DiscardLostRoot(pinned, cmd.Compute, cmd.Generations)
}

func (r *Runner) workspaceDiscard(ctx context.Context, cmd nodeapi.WorkspaceCommand) error {
	host, err := capability[provider.WorkspaceHost](r.provider, "discard a workspace's storage")
	if err != nil {
		return err
	}

	// THE CHECKOUT'S OWN STORE, NAMED, OR NOTHING DISCARDED (#1085): a node now on
	// another store would answer the volume gone from its own pool while it survives in
	// the one named, and a discard naming none, from a plane below the store's wire,
	// could not be told from that.
	if cmd.Store == "" {
		return errors.New("the discard names no store, so the checkout is not discarded here")
	}

	pinned, err := r.onStore(ctx, cmd.Store, "discarded")
	if err != nil {
		return err
	}

	ctx = pinned

	// A DISCARD KEEPING ITS CHECKOUT (#1688) DISCARDS ITS GENERATIONS ALONE, on a backend that
	// can, or nothing: the checkout is what a recovery starts the workspace on again.
	if cmd.KeepVolume {
		keeper, err := capability[provider.WorkspaceGenerationDiscarder](r.provider,
			"discard a workspace's generations and keep its checkout")
		if err != nil {
			return err
		}

		return keeper.DiscardGenerations(ctx, cmd.Workspace, cmd.Volume, cmd.Generations)
	}

	return host.DiscardWorkspace(ctx, cmd.Workspace, cmd.Volume, cmd.Generations)
}

// deliveriesOf is what a command delivers to a workspace's guest, as the guest's words
// carry it: the one conversion from the wire's delivery into the guest's document, and
// the owner's home the node attaches for it. Only a workspace's start and a deliver
// carry any, a deliver at least one and never a home; each is whole
// (nodeapi.WorkspaceDelivery.Check), of a kind this node defines, and a repository token
// is one the guest's document accepts, for the workspace's own repository. Its errors
// quote nothing of a credential.
func deliveriesOf(kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand) (provider.WorkspaceDeliveries,
	*agentauth.HomeRequest, error,
) {
	var (
		out  provider.WorkspaceDeliveries
		home *agentauth.HomeRequest
	)

	carries := nodeapi.LaunchesWorkspace(kind) || kind == nodeapi.CommandWorkspaceDeliver

	switch {
	case kind == nodeapi.CommandWorkspaceDeliver && len(cmd.Deliveries) == 0:
		return out, nil, errors.New("the deliver names nothing to deliver")
	case !carries && len(cmd.Deliveries) > 0:
		return out, nil, fmt.Errorf("the command carries %d deliveries, and only a workspace's start or a deliver "+
			"carries any", len(cmd.Deliveries))
	case cmd.Home != nil && kind != nodeapi.CommandWorkspaceDestroy && kind != nodeapi.CommandWorkspaceDestroySaved &&
		kind != nodeapi.CommandWorkspaceSuspend:
		return out, nil, fmt.Errorf("the %s names a home, which only a workspace's destroy, removal or suspend "+
			"does", kind)
	}

	for _, d := range cmd.Deliveries {
		if err := d.Check(); err != nil {
			return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("a delivery to the workspace is refused: %w", err)
		}

		switch d.Kind {
		case nodeapi.DeliveryWorkspaceSecrets:
			if out.Secrets != nil {
				return provider.WorkspaceDeliveries{}, nil, errors.New("the command delivers two sets of secrets")
			}

			set, err := d.Secrets.Delivered()
			if err != nil {
				return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("a delivery to the workspace is refused: %w", err)
			}

			out.Secrets = &guestsecrets.Set{Epoch: d.Secrets.Epoch, Sequence: d.Secrets.Sequence, Entries: set}

			continue
		case nodeapi.DeliveryHome:
			// A HOME AT A START, OR AN EFS HOME'S RENEWAL ON A DELIVER: a running guest's home
			// is mounted, and a deliver hands it only the credential its tunnel carries it
			// under, never a home to mount again.
			switch {
			case home != nil:
				return provider.WorkspaceDeliveries{}, nil, errors.New("the command delivers two homes")
			case kind == nodeapi.CommandWorkspaceDeliver && d.Home.Backend != config.HomesEFS:
				return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("the deliver renews a %s home, which "+
					"never lapses", d.Home.Backend)
			case !nodeapi.LaunchesWorkspace(kind) && kind != nodeapi.CommandWorkspaceDeliver:
				return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("the %s delivers a home, which only a "+
					"workspace's start or a deliver does", kind)
			case len(d.Home.Persist) > 0 && kind != nodeapi.CommandWorkspaceLaunch &&
				kind != nodeapi.CommandWorkspaceFork:
				// WHAT A HOME PERSISTS IS NAMED TO A GUEST AS IT IS RESTORED (#1339): a resume
				// restores its own suspension, whose guest linked them at its first start, and a
				// renewal hands a running guest a credential alone.
				return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("the %s names a home's persisted "+
					"directories, which only a launch or a fork does", kind)
			}

			req, err := homeRequest(*d.Home)
			if err != nil {
				return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("a delivery to the workspace is refused: %w", err)
			}

			home = &req

			continue
		case nodeapi.DeliveryGoldenBuildToken:
			// A GOLDEN BUILD'S TOKEN IS NEVER A WORKSPACE'S (#518): it reaches only the build's
			// guest, through golden_held, and is revoked before that guest is captured.
			return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("the %s delivers a golden build's token, which "+
				"only a golden build's hold is given", kind)
		case nodeapi.DeliveryRepositoryToken:
		default:
			return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("a delivery of kind %q, which no workspace takes",
				d.Kind)
		}
		if out.RepositoryToken != nil {
			return provider.WorkspaceDeliveries{}, nil, errors.New("the command delivers two repository tokens")
		}

		// THE WORKSPACE'S OWN REPOSITORY ONLY: a token for another would be offered to the
		// guest's git for a repository the workspace was never proved to write to.
		if !strings.EqualFold(d.Repository, cmd.Repository) {
			return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("a repository token for %s was delivered to a "+
				"workspace of %s", d.Repository, cmd.Repository)
		}

		tok := agentauth.RepositoryToken{Repository: d.Repository, Token: agentauth.Secret(d.Token.Reveal()),
			Expiration: d.ExpiresAt}
		if err := tok.Validate(); err != nil {
			return provider.WorkspaceDeliveries{}, nil, fmt.Errorf("a delivery to the workspace is refused: %w", err)
		}

		out.RepositoryToken = &tok
	}

	return out, home, nil
}

// homeRequest is a home as the wire carries it, in the words the node attaches it by.
func homeRequest(d nodeapi.HomeDelivery) (agentauth.HomeRequest, error) {
	if err := d.Check(); err != nil {
		return agentauth.HomeRequest{}, err
	}

	req := agentauth.HomeRequest{Backend: d.Backend, Owner: agentauth.Owner{Org: d.Owner.Org, User: d.Owner.User}}

	if d.EFS != nil {
		home, err := efsHomeOf(*d.EFS)
		if err != nil {
			return agentauth.HomeRequest{}, err
		}

		req.EFS = &home
	}

	// A CEPHFS HOME'S KEY, which the control plane authorized for this compute (#1157):
	// handed to the guest's receiver and held nowhere else.
	if d.Ceph != nil {
		c := d.Ceph
		home := agentauth.Home{FSID: c.FSID, FS: c.FS, Path: c.Path, Entity: c.Entity,
			Key: agentauth.Secret(c.Key.Reveal())}

		for _, m := range c.Monitors {
			addr, err := netip.ParseAddrPort(m)
			if err != nil {
				return agentauth.HomeRequest{}, errors.New("a cephfs home's monitor is not an address and port")
			}

			home.Monitors = append(home.Monitors, addr)
		}

		if err := home.Validate(); err != nil {
			return agentauth.HomeRequest{}, err
		}

		req.Ceph = &home
	}

	return req, req.Validate()
}

// efsHomeOf is an EFS home as the wire carries it, in the words the node attaches it by,
// refusing one a tunnel could not be made with.
func efsHomeOf(e nodeapi.EFSHomeDelivery) (agentauth.EFSHome, error) {
	home := agentauth.EFSHome{FileSystem: e.FileSystem, Region: e.Region, AccessPoint: e.AccessPoint,
		AccessPointARN: e.AccessPointARN, UID: e.UID, AccessKeyID: e.AccessKeyID, ExpiresAt: e.ExpiresAt}

	if e.SecretAccessKey != nil {
		home.SecretAccessKey = agentauth.Secret(e.SecretAccessKey.Reveal())
	}

	if e.SessionToken != nil {
		home.SessionToken = agentauth.Secret(e.SessionToken.Reveal())
	}

	for _, mt := range e.MountTargets {
		addr, err := netip.ParseAddr(mt)
		if err != nil {
			return agentauth.EFSHome{}, errors.New("an EFS home's mount target is not an address")
		}

		home.MountTargets = append(home.MountTargets, addr)
	}

	if err := home.Validate(); err != nil {
		return agentauth.EFSHome{}, err
	}

	return home, nil
}

// homeHint is the home a destroy or a removal names, nil for none or one that is not one:
// the record decides, so a malformed hint never stands between a compute and the release
// of what it was given. It is checked as the plane names it, by backend and owner, with no
// credential.
func homeHint(cmd nodeapi.WorkspaceCommand) *agentauth.HomeRequest {
	if cmd.Home == nil || cmd.Home.CheckNamed() != nil {
		return nil
	}

	req := agentauth.HomeRequest{Backend: cmd.Home.Backend,
		Owner: agentauth.Owner{Org: cmd.Home.Owner.Org, User: cmd.Home.Owner.User}}
	if req.Validate() != nil {
		return nil
	}

	return &req
}

// conversationRule is a conversation's id as the agent prints one: a lower-case UUID.
var conversationRule = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// checkStart refuses, before anything is asked of the backend, a start whose agent or
// home this node could not give it: a name or a conversation the control plane would
// not have sent, named by a command that starts no workspace, or a home on a backend
// this node does not provision.
func (r *Runner) checkStart(kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand,
	home *agentauth.HomeRequest,
) error {
	starts := nodeapi.LaunchesWorkspace(kind)

	switch {
	case !starts && (cmd.Name != "" || cmd.AgentConversation != "" || cmd.AgentResume):
		return fmt.Errorf("the %s names an agent's start, which only a workspace's start does", kind)
	case cmd.Name != "":
		if err := workspace.CheckName(cmd.Name); err != nil {
			return fmt.Errorf("the command's workspace name: %w", err)
		}
	}

	if cmd.AgentConversation != "" && (cmd.Name == "" || !conversationRule.MatchString(cmd.AgentConversation)) {
		return errors.New("the command's conversation is not a lower-case UUID beside the workspace's name")
	}

	if cmd.AgentResume && cmd.AgentConversation == "" {
		return errors.New("the command resumes a conversation it does not name")
	}

	// WHAT A SCHEDULED RUN'S AGENT IS ASKED, ONLY ON A CREATE'S LAUNCH THAT BEGINS ITS
	// CONVERSATION (#1321): a fork's or a resume's agent was asked nothing.
	if (cmd.AgentPrompt != "" || cmd.AgentPermissionMode != "") && kind != nodeapi.CommandWorkspaceLaunch {
		return fmt.Errorf("the %s names an agent's prompt, which only a workspace's launch does", kind)
	}

	if err := nodeapi.CheckAgentTask(cmd.AgentConversation, cmd.AgentResume, cmd.AgentPrompt,
		cmd.AgentPermissionMode); err != nil {
		return err
	}

	if home != nil {
		a, err := r.homeAttacher(*home)
		if err != nil {
			return err
		}

		if _, renews := a.(HomeRenewer); kind == nodeapi.CommandWorkspaceDeliver && !renews {
			return fmt.Errorf("this node never renews a home on %s", home.Backend)
		}
	}

	return nil
}

// attachStartHome attaches a start's home for compute, or answers the zero attachment,
// no home, for a start carrying none.
func (r *Runner) attachStartHome(ctx context.Context, compute string, home *agentauth.HomeRequest) (HomeAttachment,
	error,
) {
	if home == nil {
		return HomeAttachment{}, nil
	}

	return r.attachHome(ctx, compute, *home)
}

// workspaceDeliver hands a running workspace's guest its renewed repository token
// (#1001) and its secrets (#1008), either or both, the token first. The backend refuses
// an instance that is not a workspace proved unique and released.
func (r *Runner) workspaceDeliver(ctx context.Context, cmd nodeapi.WorkspaceCommand,
	deliveries provider.WorkspaceDeliveries, home *agentauth.HomeRequest, out *nodeapi.WorkspaceResult,
) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	// THE WORKSPACE IT IS FOR, which the backend holds against its own record of the
	// instance: a token reaches only the workspace it was minted for.
	if err := workspace.CheckID(cmd.Workspace); err != nil {
		return fmt.Errorf("the deliver's workspace: %w", err)
	}

	if deliveries.RepositoryToken == nil && deliveries.Secrets == nil && home == nil {
		return errors.New("the deliver names no repository token, secrets or home")
	}

	// THE HOME FIRST: what the others reach the guest for is its agent, whose login lives
	// in the home.
	if home != nil {
		if err := r.renewHome(ctx, cmd.Compute, name, cmd.Workspace, *home); err != nil {
			return err
		}
	}

	return r.handOver(ctx, name, cmd.Workspace, deliveries, out)
}

// handOver hands a running workspace's guest what deliveries carry, the token first.
//
// A GUEST THAT HOLDS NO TOKEN STILL GETS ITS SECRETS (#1191): its golden predates the
// token's receiver, which asking again never changes, so it is answered as such
// (TokenUnsupported), and what else the deliver carried is handed over all the same.
func (r *Runner) handOver(ctx context.Context, name, workspaceID string, deliveries provider.WorkspaceDeliveries,
	out *nodeapi.WorkspaceResult,
) error {
	if deliveries.RepositoryToken != nil {
		holder, err := capability[provider.RepositoryTokenHolder](r.provider, "renew a workspace's repository token")
		if err != nil {
			return err
		}

		err = holder.UpdateRepositoryToken(ctx, name, workspaceID, *deliveries.RepositoryToken)

		switch {
		case errors.Is(err, provider.ErrRepositoryTokenUnsupported):
			out.TokenUnsupported = true
		case err != nil:
			return err
		}
	}

	if deliveries.Secrets != nil {
		holder, err := capability[provider.WorkspaceSecretsHolder](r.provider, "deliver a workspace's secrets")
		if err != nil {
			return err
		}

		secrets, err := holder.DeliverWorkspaceSecrets(ctx, name, workspaceID, *deliveries.Secrets)
		if err != nil {
			return err
		}

		secretsResult(secrets, out)
	}

	return nil
}

// secretsResult answers what became of a set of secrets beyond its being answered.
func secretsResult(secrets provider.SecretsOutcome, out *nodeapi.WorkspaceResult) {
	out.SecretsNotReceived = secrets.NotReceived

	if secrets.Held != nil {
		out.SecretsHeld = &nodeapi.SecretSetIdentity{Epoch: secrets.Held.Epoch, Sequence: secrets.Held.Sequence}
	}
}

// onStore refuses unless this node's provider says it is on store, and answers ctx bound to that store's cluster
// (#2369): a checkout in one store is never claimed, mapped or discarded from another (#1085), nor in another by
// a configuration moved while the operation runs.
func (r *Runner) onStore(ctx context.Context, store, what string) (context.Context, error) {
	ids, err := capability[provider.GoldenStore](r.provider, "say which store it is on")
	if err != nil {
		return ctx, err
	}

	pinned, err := r.storePinned(ctx, store)
	if err != nil {
		return ctx, fmt.Errorf("the checkout in %s is not %s here: %w", store, what, err)
	}

	id, err := ids.StoreID(pinned)
	if err != nil {
		return ctx, fmt.Errorf("read which store this node is on, so the checkout in %s is not %s here: %w", store,
			what, err)
	}

	if id != store {
		return ctx, fmt.Errorf("this node is on store %s, and the checkout is in %s, so it is not %s here", id, store,
			what)
	}

	return pinned, nil
}

func wireSnapshotEvidence(e provider.SnapshotEvidence) nodeapi.SnapshotEvidence {
	return nodeapi.SnapshotEvidence{
		Deployment: e.Deployment, Builder: e.Builder, Scope: e.Scope, Disk: e.Disk,
		Fingerprint: e.Fingerprint, Record: e.Record, State: e.State, Memory: e.Memory,
	}
}

func providerSnapshotEvidence(e nodeapi.SnapshotEvidence) provider.SnapshotEvidence {
	return provider.SnapshotEvidence{
		Deployment: e.Deployment, Builder: e.Builder, Scope: e.Scope, Disk: e.Disk,
		Fingerprint: e.Fingerprint, Record: e.Record, State: e.State, Memory: e.Memory,
	}
}

func wireGenerationEvidence(e provider.GenerationEvidence) nodeapi.GenerationEvidence {
	return nodeapi.GenerationEvidence{
		Workspace: e.Workspace, Generation: e.Generation, Source: e.Source, Fingerprint: e.Fingerprint,
		Record: e.Record, State: e.State, Memory: e.Memory, SystemSnap: e.SystemSnap, VolumeSnap: e.VolumeSnap,
	}
}

func providerGenerationEvidence(e nodeapi.GenerationEvidence) provider.GenerationEvidence {
	return provider.GenerationEvidence{
		Workspace: e.Workspace, Generation: e.Generation, Source: e.Source, Fingerprint: e.Fingerprint,
		Record: e.Record, State: e.State, Memory: e.Memory, SystemSnap: e.SystemSnap, VolumeSnap: e.VolumeSnap,
	}
}

// rootHeldIn refuses a held golden build (#516 stage 4c) on a provider that holds no root, or on a node whose
// store, as it registers it (provider.GoldenStore, read as a listing reads it), is not store: said in out's
// closed words, a store it could not read as could-not-tell.
func (r *Runner) rootHeldIn(ctx context.Context, store string, out *nodeapi.WorkspaceResult) (context.Context,
	error,
) {
	if _, ok := r.provider.(provider.RootHolder); !ok {
		out.RootRefused = nodeapi.RootUnheld

		return ctx, errors.New("this node's provider holds no golden build's root to what it reserved")
	}

	ids, ok := r.provider.(provider.GoldenStore)
	if !ok {
		out.RootRefused = nodeapi.RootStoreMismatch

		return ctx, errors.New("this node's provider says no store it is on, and the build was placed in one")
	}

	// BOUND TO ITS STORE (#2369), where the provider binds: read there, and the launch's every command after.
	if pinner, ok := r.provider.(provider.StorePinner); ok {
		// NONE EXPECTED HERE, so a store that is not the build's is told from one that cannot be read, below.
		pinned, _, err := pinner.PinStore(ctx, "")
		if err != nil {
			// A STORE MEASURED TO BE ANOTHER IS A MISMATCH, never could-not-tell asked again.
			out.RootRefused = nodeapi.RootUnmeasured
			if provider.IsStoreElsewhere(err) {
				out.RootRefused = nodeapi.RootStoreMismatch
			}

			return ctx, fmt.Errorf("bind this node's store operations to %s: %w", store, err)
		}

		ctx = pinned
	}

	id, err := ids.StoreID(ctx)
	if err != nil {
		out.RootRefused = nodeapi.RootUnmeasured

		return ctx, fmt.Errorf("read which store this node is on: %w", err)
	}

	if id != store {
		out.RootRefused = nodeapi.RootStoreMismatch

		return ctx, fmt.Errorf("this node is on store %s, and the build was placed in %s", id, store)
	}

	return ctx, nil
}

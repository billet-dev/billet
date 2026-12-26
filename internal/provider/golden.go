package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
)

// Workload is what a Spec asks a backend to run.
//
// THE ZERO VALUE IS A JOB, which is what every Spec built before there was any other
// workload asks for, so no caller changes. A backend that runs only jobs refuses
// every other kind through its JIT check, because nothing but a job carries a
// registration; firecracker, the one backend that runs another, refuses a kind it
// does not know.
type Workload int

const (
	// WorkloadJob is a GitHub Actions job: a runner started from JITConfig.
	WorkloadJob Workload = iota
	// WorkloadGoldenBuild is the microVM a golden is captured from (ADR-017). It
	// carries no registration and no credential of any kind, because every fork of
	// the golden resumes holding whatever it held, and its guest holds before any
	// per-lease work until a capture takes it.
	WorkloadGoldenBuild
)

func (w Workload) String() string {
	switch w {
	case WorkloadJob:
		return "job"
	case WorkloadGoldenBuild:
		return "golden-build"
	case WorkloadWorkspace:
		return "workspace"
	case WorkloadBrowser:
		return "browser"
	default:
		return fmt.Sprintf("workload(%d)", int(w))
	}
}

// GoldenTooOldError is ErrGoldenTooOld and the barrier revision the refused fork proved
// (#1321): what every fork of its golden proves, which the plane records on the golden so a
// schedule says it is too old before its next run starts. Zero where the fork's proof did not
// say it.
type GoldenTooOldError struct {
	Revision int
	err      error
}

// GoldenTooOld is err, which wraps ErrGoldenTooOld, with the revision the fork proved.
func GoldenTooOld(revision int, err error) error {
	return &GoldenTooOldError{Revision: revision, err: err}
}

func (e *GoldenTooOldError) Error() string { return e.err.Error() }

func (e *GoldenTooOldError) Unwrap() error { return e.err }

// TooOldRevision is the revision the fork err refused proved, and whether err says one.
func TooOldRevision(err error) (int, bool) {
	tooOld, ok := errors.AsType[*GoldenTooOldError](err)
	if !ok || tooOld.Revision <= 0 {
		return 0, false
	}

	return tooOld.Revision, true
}

// SnapshotEvidence is what a capture published: the manifest a golden is restored
// against (ADR-017, "A snapshot is authenticated, not only compatible").
//
// THE CONTROL PLANE'S RECORD, CARRIED BACK. The builder's node reports it over its
// authenticated connection, the plane records it only from the node holding that
// build's lease, and every command that restores, shares, fetches or removes the
// golden carries it to the node, which refuses a golden that does not match it
// before it claims anything. The node never takes it from the files it checks.
//
// EVERY FIELD IS REQUIRED. An empty field is no evidence of that field, and a node
// given one refuses: the zero value is the safe one.
type SnapshotEvidence struct {
	// Deployment is the deployment whose node captured the golden.
	Deployment string
	// Builder is the lease id of the microVM it was captured from.
	Builder string
	// Scope is what the plane admitted the build for (a repository, a workspace).
	// Opaque to a node, which compares it exactly (CheckScope).
	Scope string
	// Disk is the golden's system disk at the generation its memory was taken with,
	// written golden@generation.
	Disk string
	// Fingerprint is the digest of the host the golden was captured on: its CPU and
	// CPU features, host kernel, Firecracker build and guest kernel. A golden is
	// restored only where a node's fingerprint (HostFingerprinter) is identical.
	Fingerprint string
	// Record is the digest of the published compatibility record, which binds the
	// guest's shape, the image it booted, the fingerprint and everything above.
	Record string
	// State and Memory are the digests of the VM state and the guest's memory.
	State  string
	Memory string
	// Components are the image components billet installed into the generation the golden's
	// builder booted, as a capture read them from the store (#1230): nil when it could not
	// tell. A capture's alone, and outside what a restore compares.
	Components *[]string
	// BarrierRevision is the barrier revision the builder's guest said its billet runs, at
	// its hold before the capture (guesthold.AskRevision, #1321): what every fork of the golden
	// will prove. Zero when it could not tell. A capture's alone, and outside what a restore
	// compares, which judges each fork by its own proof.
	BarrierRevision int
	// Chrome is what a browser golden's builder said of Chrome's directory at its hold (#1109):
	// ChromeVerified only where it said it matched the digest its generation's completion said and
	// that is the digest the backend gave it, ChromeUnverified where it compared none, and empty
	// where it said nothing or the golden is no browser golden. The guest's word, never the
	// backend's proof; a capture's alone, and outside what a restore compares.
	Chrome string
	// RootBytes is the size of the builder's root, the golden's disk, read from its device while its
	// VMM held it and recorded with the capture, so one asked again answers the same (#516). Zero where
	// it could not tell. A capture's alone, and outside what a restore compares.
	RootBytes int64
}

// What a browser golden's builder said of Chrome's directory (SnapshotEvidence.Chrome).
const (
	ChromeVerified   = "verified"
	ChromeUnverified = "unverified"
)

// Missing names the first field the evidence leaves empty, or "" when none is.
func (e SnapshotEvidence) Missing() string {
	for _, f := range []struct{ name, value string }{
		{"deployment", e.Deployment}, {"builder", e.Builder}, {"scope", e.Scope},
		{"system disk", e.Disk}, {"fingerprint", e.Fingerprint}, {"record digest", e.Record},
		{"state digest", e.State}, {"memory digest", e.Memory},
	} {
		if f.value == "" {
			return f.name
		}
	}

	return ""
}

// maxScope bounds a golden's scope.
const maxScope = 256

// RunnerScopePrefix begins the scope of a golden a tier's runner is forked from (#939): a build
// of its image alone, which carried nothing of a repository's, so its memory may be every fork's,
// an untrusted tier's among them (ADR-060). WHAT KEEPS AN APPLICATION'S BUILD OUT OF IT is the
// capture's refusal to publish one under it, never the scope's spelling.
const RunnerScopePrefix = config.RunnerGoldenScopePrefix

// RunnerScope reports whether scope is a runner's golden's.
func RunnerScope(scope string) bool { return strings.HasPrefix(scope, RunnerScopePrefix) }

// CheckScope refuses a scope a node could not compare exactly: empty, longer than
// 256 bytes, holding anything but printable ASCII, or beginning with a dash or a
// space. The one rule, for the node that records it and the wire that carries it.
//
// A LEADING DASH OR SPACE because the store writes the scope beside the golden's
// disk as a positional argument, where a leading dash is read as an option and a
// leading space is trimmed by whoever reads it back.
func CheckScope(scope string) error {
	if scope == "" {
		return errors.New("a golden's scope is empty, so it would be restorable anywhere")
	}

	if scope[0] == '-' || scope[0] == ' ' {
		return fmt.Errorf("a golden's scope begins with %q, which the store cannot carry as it is", scope[0])
	}

	if len(scope) > maxScope {
		return fmt.Errorf("a golden's scope is %d bytes, more than %d", len(scope), maxScope)
	}

	for i := range len(scope) {
		if b := scope[i]; b < 0x20 || b > 0x7e {
			return fmt.Errorf("a golden's scope holds byte %#x at %d, and a scope is printable ASCII", b, i)
		}
	}

	return nil
}

// The ways a node refuses a golden, which a caller tells apart with errors.Is.
var (
	// ErrGoldenAbsent is a golden this node has not published, which a fetch can
	// bring here, as opposed to one it holds in another shape.
	ErrGoldenAbsent = errors.New("the golden is not published on this node")
	// ErrGoldenTooOld is a golden whose guest is too old for what its start asks (#1321): a
	// fork asked a scheduled run's task its guest would not carry out as this billet runs
	// one, refused while held, so nothing of the task ran. Building the golden again on this
	// billet changes it; asking again does not.
	ErrGoldenTooOld = errors.New("the golden's guest is too old for what its start asks")
	// ErrGoldenIncompatible is a golden captured on a host, a Firecracker build, a
	// guest kernel or at a shape other than the one this restore would use.
	ErrGoldenIncompatible = errors.New("the golden was captured where it cannot be restored")
	// ErrGoldenNotExpected is a golden that is not the one the evidence names, or a
	// request that names no evidence.
	ErrGoldenNotExpected = errors.New("the golden is not the one the evidence names")
	// ErrGoldenNotDurable is a golden published and visible to a restore whose
	// publication could not be made durable. A capture answers its evidence with it,
	// because a restore can already find the golden.
	ErrGoldenNotDurable = errors.New("the golden is published and not yet durable")
	// ErrGoldenInUse is a golden a reclaim refused because its store sees it still in
	// use: its disk open, or its build able to publish again. Asked again later; it is
	// not an answer that could not tell.
	ErrGoldenInUse = errors.New("the golden is still in use by its store")
	// ErrGoldenRetired is a golden name its store retired when it reclaimed that
	// builder's golden: it is never captured again, and the build is captured under a
	// new lease. Asking again changes nothing.
	ErrGoldenRetired = errors.New("the golden's name was retired by a reclaim")
	// ErrGoldenStale is a runner's golden (#939) of an alias image (`<name>@verified`) built from
	// a generation other than the one the alias resolves to on this host now, or of any image built
	// from another image pool than this host's (#2412), so a cold launch of the same tier would boot
	// another guest than its fork. Refused before anything is made;
	// building the tier's golden again changes it.
	ErrGoldenStale = errors.New("the golden was built from a generation its image no longer resolves to here")

	// ErrCaptureUnwound is a golden build an earlier capture paused and published nothing of
	// (#1434): its guest answers no hold and holds what the pause froze, so no capture of it is
	// ever made. Asking again changes nothing; the build is launched again.
	ErrCaptureUnwound = errors.New("an earlier capture paused the build's guest and published nothing")
)

// GoldenCapturer captures a running golden build (WorkloadGoldenBuild) and
// publishes it as snapshot, for scope. The guest is left paused and never runs
// again; Destroy is how it ends. It answers the evidence a later request names the
// golden by, together with ErrGoldenNotDurable when the golden is visible but not
// yet durable. It answers ErrGoldenRetired for a build whose lease's golden was
// reclaimed, which asking again never changes (capture the build under a new lease),
// and ErrGoldenInUse for a refusal worth asking again.
type GoldenCapturer interface {
	Capture(ctx context.Context, instance, snapshot, scope string) (SnapshotEvidence, error)
}

// ErrNeverReleased is a runner's restore (#939) that failed with its fork proved never
// released and gone, or nothing made: its job's registration never reached a guest, so the
// job may be started cold with it. Any other failed restore may have released a fork that
// registered, and is never followed by a cold boot of the same job.
//
// IT SPEAKS FOR THIS CALL'S FORK ALONE, and nothing of the lease on the host now: never for
// an earlier fork of the lease that ran and is gone. A lease whose first restore's outcome
// was not known is never restored again, and its job is never started cold.
var ErrNeverReleased = errors.New("provider: the fork was never released and nothing of it runs")

// GoldenRestorer starts a microVM from the golden published as snapshot, which must
// be the one want names. The spec is a launch's, its shape the golden's.
type GoldenRestorer interface {
	Restore(ctx context.Context, spec Spec, snapshot string, want SnapshotEvidence) (*Instance, error)
}

// RunnerForkGate is what a GoldenRestorer may also be, to say whether its host is set up to restore a
// runner at all (#2498). An error wrapping ErrRunnerForkUnsupported is a host whose configuration
// refuses every runner's fork, and its node says so; nil is one that refuses none for that. What a host
// may only lack for now is not asked: each restore judges it.
type RunnerForkGate interface {
	RunnerForkSupported() error
}

// ErrRunnerForkUnsupported is a host that starts every runner cold (RunnerForkGate).
var ErrRunnerForkUnsupported = errors.New("provider: this host starts no runner from a snapshot")

// GoldenSharer copies a golden this node published into its store (GoldenStore),
// beside the golden's system disk, so another node of that store can fetch it. It is
// idempotent.
type GoldenSharer interface {
	ShareGolden(ctx context.Context, snapshot string, want SnapshotEvidence) error
}

// GoldenFetcher publishes on this node, as snapshot, a golden another node of its
// store shared, after digesting what arrived against want and refusing a golden this
// host could not restore. It is idempotent.
type GoldenFetcher interface {
	FetchGolden(ctx context.Context, snapshot string, want SnapshotEvidence) error
}

// GoldenRemover removes this node's copy of a golden: no restore can name it once
// this returns, and a microVM already restored from it keeps running. It removes
// nothing in the store; that is GoldenReclaimer's.
type GoldenRemover interface {
	RemoveGolden(ctx context.Context, snapshot string, want SnapshotEvidence) error
}

// GoldenReclaimer lists and reclaims the goldens in this node's store.
//
// THE CALLER HOLDS THE PERMISSION. ReclaimGolden removes the store's copy of a
// golden, its system disk and anything shared beside it, and is asked only on the
// ledger's proof that nothing names that golden and nothing will restore it: a node
// judging from what it sees would be proving abandonment from absence. It refuses a
// golden its deployment did not publish, and answers ErrGoldenInUse for one its store
// still sees in use. A microVM already restored from it keeps running, reading what
// the store keeps for it.
type GoldenReclaimer interface {
	GoldenDisks(ctx context.Context) ([]GoldenDisk, error)
	ReclaimGolden(ctx context.Context, builder string) error
}

// GoldenDisk is one golden a store holds, as it describes itself.
type GoldenDisk struct {
	// Builder is the lease id the golden was captured from, which names it.
	Builder string
	// Deployment, Node, Snapshot and Scope are what the golden's metadata says
	// published it, each empty when the store does not say.
	Deployment string
	Node       string
	Snapshot   string
	Scope      string
	// Generations are the system disk's generations, and Children the clones that
	// read them.
	Generations []string
	Children    []string
	// Disk reports whether the golden's system disk is there, Shared whether its files
	// are shared beside it whole, and Files whether any of them is: a golden with no
	// disk and no files is gone, and one with files and no disk is a share or a reclaim
	// that stopped partway.
	Disk   bool
	Shared bool
	Files  bool
	// Read reports that the store read everything this entry describes. False, its
	// zero value, is could-not-tell: a golden the store lists but cannot open, whose
	// empty fields (who published it, its generations and clones) mean nothing.
	Read bool
	// Bytes is the size of its disk's generation as the store provisioned it (#516 stage 4), 0 where it
	// was not read.
	Bytes int64
}

// GoldenHolder reports what still runs from a golden: the instances on this node
// restored from it and the clones of its system disk in its store. A report; it
// decides nothing, since a running fork already pins what it reads.
type GoldenHolder interface {
	GoldenHolds(ctx context.Context, builder string) (GoldenHolds, error)
}

// GoldenHolds is what still runs from one golden.
type GoldenHolds struct {
	// Instances are this node's microVMs restored from the golden.
	Instances []string
	// Clones are the store's clones of the golden's system disk, on any node.
	Clones []string
}

// HostFingerprinter answers this node's fingerprint for a guest booting image, the
// value a golden's SnapshotEvidence.Fingerprint must equal for it to be restored or
// fetched here.
type HostFingerprinter interface {
	Fingerprint(ctx context.Context, image string) (string, error)
}

// GoldenFingerprinter answers this node's fingerprint for the exact generation a golden's
// compatibility record names (#1781): its published copy here, else the one its store shares,
// held to want before it is read. What a golden of an alias image (`<name>@verified`) is
// fingerprinted by, since the alias moves and only the golden's record says which generation
// it was built from.
type GoldenFingerprinter interface {
	GoldenFingerprint(ctx context.Context, snapshot string, want SnapshotEvidence) (string, error)
}

// GoldenStore names the store a node keeps goldens' system disks in. A golden is
// shared, fetched and reclaimed only between nodes whose stores are the same.
type GoldenStore interface {
	StoreID(ctx context.Context) (string, error)
}

// StorePinner is a provider whose store operations can be bound to one cluster (#2369): PinStore answers ctx
// bound so that every store command an operation runs under it reaches the cluster its configuration names now,
// and that cluster's store as GoldenStore.StoreID names it; where expected names a store, a cluster that is not
// it is refused, never adopted, and "" binds to whichever it is, for the caller to hold to the store it expects.
// A provider without one has no store a configuration could move under an operation.
type StorePinner interface {
	PinStore(ctx context.Context, expected string) (context.Context, string, error)
}

// storeElsewhere is a store's refusal of a cluster it measured to be another store than the one expected (the
// Ceph client's, #2369), which a provider cannot name by its sentinel.
type storeElsewhere interface {
	StoreElsewhere() bool
}

// IsStoreElsewhere says err is a store's word that the cluster it reached is another store than the operation
// expects, a definite answer, as against one it could not read.
func IsStoreElsewhere(err error) bool {
	var elsewhere storeElsewhere

	//nolint:forbidigo // storeElsewhere has no Error method, so errors.AsType cannot take it.
	return errors.As(err, &elsewhere) && elsewhere.StoreElsewhere()
}

// GoldenApplication is the application a golden's build brings up in its guest (#518): the
// declaration's canonical encoding, the commit it was read at and the file's digest, and the
// repository by its name and GitHub's id. The guest clones that commit, compares the file's
// digest, and claims both at its hold.
type GoldenApplication struct {
	Declaration  string
	Commit       string
	Digest       string
	Repository   string
	RepositoryID int64
	// BuildTimeout is the declaration's build.timeout, which the guest bounds its build and
	// its wait for its token by before it has read the declaration: the node's reading of
	// it, so no provider decodes a declaration.
	BuildTimeout time.Duration
}

// The states a golden build's hold is in (GoldenHold.State).
const (
	// HoldHeld is a guest at its hold, its build ended well.
	HoldHeld = "held"
	// HoldNotYet is a guest not at its hold yet: booting, or still building.
	HoldNotYet = "not_yet"
	// HoldUnfit is a guest at its hold that can never be a golden, for its reason.
	HoldUnfit = "unfit"
)

// GoldenHold is where a golden build's guest is, asked once and briefly (#518): at its hold
// and claiming what it built, not yet there, or unfit for a reason of the hold's closed set.
type GoldenHold struct {
	State  string
	Reason string
	// Commit and Digest are what a held guest claims it built: empty for none, which an
	// application's build reads as unfit.
	Commit string
	Digest string
	// TokenHeld says the guest's receiver holds the build's token, pushed by this host.
	TokenHeld bool
	// Tokens is every token the backend recorded before it pushed one to the guest, taken or
	// not: what a capture of the build must clear.
	Tokens []PushedToken
	// Output is what an unfit build's guest said its build said (guesthold.Output), at most
	// guesthold.MaxOutput bytes as the guest wrote them: its own word, which decides nothing.
	Output []byte
}

// ClearedToken is one token a capture clears (#518): by fingerprint, and whether the control
// plane proved it revoked, or clears it as past its expiry, which the backend holds to its
// own clock as well (BuildTokenSkew).
type ClearedToken struct {
	Fingerprint string
	Revoked     bool
}

// BuildTokenSkew is how far past its recorded expiry, on the backend's clock, a build token
// cleared as expired must be before a capture is taken: GitHub's clock may be this far
// behind, as the control plane allows for every token it renews.
const BuildTokenSkew = 5 * time.Minute

// PushedToken is a token a golden build's backend recorded, durably, before it pushed it to
// the guest (#518): its fingerprint (agentauth.TokenFingerprint) and its expiry as GitHub
// gave it, never the bearer.
type PushedToken struct {
	Fingerprint string
	ExpiresAt   time.Time
}

// GoldenBuildHolder hands an application's golden build its token and asks where its guest
// is (#518). Only a backend that brings an application up in a build's guest implements it,
// and a node whose backend does not refuses an application's build rather than build its
// image alone.
type GoldenBuildHolder interface {
	// PushBuildToken hands instance's guest the build's token, over its root receiver and
	// never its metadata, refusing an instance the backend has not recorded as a build of
	// the token's repository, by name and by repositoryID, with an application. A receiver
	// not yet listening is ErrBuildTokenNotYet, which the caller asks again.
	PushBuildToken(ctx context.Context, instance string, repositoryID int64, tok agentauth.RepositoryToken) error
	// GoldenHold asks instance's guest once, within a short bound, where it is, and says
	// every token the backend recorded before it pushed one.
	GoldenHold(ctx context.Context, instance string) (GoldenHold, error)
	// CaptureApplication is Capture for a build recorded with an application: refused unless
	// app is the one the build was recorded with and every token the backend recorded
	// pushed to its guest is among cleared, judged under the same lock that records a push,
	// so no token reaches the guest between the judgement and the capture. A build's plain
	// Capture refuses a build recorded with an application.
	CaptureApplication(ctx context.Context, instance, snapshot, scope string, app GoldenApplication,
		cleared []ClearedToken) (SnapshotEvidence, error)
}

// MaxBuildTokens bounds the tokens a golden build's backend records pushed to its guest
// (nodeapi.MaxBuildTokens, held equal by the node's tests): a build is handed one, and
// another only when one expired untaken.
const MaxBuildTokens = 8

// ErrBuildTokenNotYet is a build's token its guest's receiver cannot take yet: the guest is
// still booting, or its build has not started the receiver.
var ErrBuildTokenNotYet = errors.New("the golden build's guest does not take its token yet")

// FailedBuildEnder is a backend that ends what a golden build's failed launch kept (#2383): a launch that
// failed after its root's clone was asked keeps its jail while its store cannot discard what that clone may
// have left, and a start asked again meets it. EndFailedBuild ends that instance, and proves it gone, only
// while it proves, under the hold its launches and teardowns take, that no VMM of it is there (none ever
// started, or one proved exited) and that no capture of it was ever asked; anything else is refused, its
// error could-not-tell. Only a backend that keeps such a jail implements it, and a node whose backend does
// not answers such a start could-not-tell, as before.
type FailedBuildEnder interface {
	EndFailedBuild(ctx context.Context, name string) error
}

// BuildLaunchFailed is a golden build's launch its backend read as failed (#2402): Err is why, in the answer of
// what refused it, and never the failure of what the backend then cleaned up. ONLY A FAILURE THAT WAS READ: a
// launch cut off by its bound or its caller, a command killed or never started, and anything else no answer
// says, are could-not-tell, returned without it, so a node never holds one against its build.
type BuildLaunchFailed struct{ Err error }

func (e *BuildLaunchFailed) Error() string { return e.Err.Error() }

// Unwrap is why the launch failed.
func (e *BuildLaunchFailed) Unwrap() error { return e.Err }

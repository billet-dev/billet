// Package firecracker runs each job in its own microVM on bare metal.
//
// THE ISOLATION BOUNDARY IS A KERNEL, which is the whole reason this backend
// exists and the reason the caching plane sits on top of it: a guest with its own
// kernel is something a block device can be attached to, and a container is not.
// Every cache billet will ever mount — a golden image, a per-job root disk, a
// sticky disk — is a block device, so nothing in that plane can start until this
// does.
//
// EVERY GUEST RUNS UNDER THE JAILER, never under bare firecracker. The jailer
// chroots the VMM, drops it to an unprivileged uid, puts it in a cgroup and gives
// it a pid namespace of its own before the VMM has parsed anything an operator
// wrote. Running firecracker directly would leave a process with the whole host
// filesystem in front of a guest whose job is running somebody's CI. (The seccomp
// filter is not the jailer's: it is compiled into the firecracker binary and on by
// default, which is worth knowing because it means it is present either way and
// absent from a debug build either way.)
//
// FOUR THINGS HERE WERE MEASURED ON THE REFERENCE HOST rather than read, and each
// of them is a way this package could have looked correct and not been:
//
//   - The jailer names its chroot after the RESOLVED --exec-file, so the versioned
//     binary behind a stable symlink — which is how the reference host installs
//     firecracker — decides the directory List enumerates. See jail.
//   - `jailer --daemonize` exits 0 for a VM that died during startup. Its exit code
//     is not evidence, and Launch confirms through the VMM's own API instead.
//   - The jailer creates a per-VM cgroup only when it is given at least one
//     --cgroup, and MIXING the two forms on one host wedges it outright. See
//     jailerArgs.
//   - The runner registration travels in the metadata service, placed before the
//     guest's first instruction, so it is never on a disk and never in argv.
package firecracker

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/loopdev"
	"github.com/billet-dev/billet/internal/netwatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// Instance is provider.Instance, aliased so this file does not repeat the package
// name on every line.
type Instance = provider.Instance

// RootDisk supplies the block device a guest boots from.
//
// AN INTERFACE BECAUSE STORAGE AND COMPUTE ARE SIBLINGS. A provider may not import
// the store and the store may not import a provider — depguard enforces it, and the
// reason is that either direction makes one of them unsubstitutable. So this
// package declares the two operations it needs and the wiring hands it something
// that performs them; internal/store/ceph satisfies this today by having the
// methods, with no adapter and no shared type.
type RootDisk interface {
	// ResolveGeneration turns a tier's image reference into one exact generation.
	//
	// SEPARATE FROM THE CLONE so that the concrete generation is known BEFORE
	// anything is done with it: it is what the launch logs, and "which image did
	// this job actually boot" has to be answerable from that line afterwards. A
	// reference that already names a generation comes back unchanged. The guest
	// contract keeps a rolling-upgrade node on the newest verified generation its
	// own binary can speak.
	ResolveGeneration(ctx context.Context, image, guestContract string) (string, error)
	// CloneRoot makes a per-job copy-on-write clone of a golden image, grows it to
	// at least capacity when capacity is positive and maps it, returning the host
	// device path. Zero keeps the generation's size as the backend default.
	CloneRoot(ctx context.Context, image, name string, capacity config.ByteSize) (string, error)
	// DiscardRoot unmaps and removes a clone. It must be idempotent: teardown runs
	// on paths that have already failed once.
	//
	// A discard may only move the clone out of use, leaving its data for
	// PurgeDiscarded to delete when the disk also implements trashPurging.
	DiscardRoot(ctx context.Context, name string) error
	// KernelFor reports which kernel file a generation was paired with, if any.
	//
	// THE PAIRING IS AN INVARIANT, NOT BOOKKEEPING. A guest booted with a different
	// kernel than the one its filesystem was verified against does not fail to
	// start -- it fails in the middle of somebody's job, which is why the two are
	// published together. Recording which kernel a generation needs means nothing
	// unless the launch asks.
	//
	// NOT FOUND IS NORMAL AND NOT AN ERROR: generations published by
	// build-guest-image.sh record no kernel, because that script installs none and
	// genuinely does not know which will be used.
	KernelFor(ctx context.Context, image, generation string) (string, bool, error)
	// GenerationGone reports whether a CloneRoot failure means the generation is no
	// longer there.
	//
	// A METHOD RATHER THAN A SENTINEL THIS PACKAGE IMPORTS, because the provider may
	// not import the store -- depguard enforces it, and the reason is that either
	// direction makes one of them unsubstitutable. The store knows what its own
	// errors mean; this package only needs to ask.
	GenerationGone(err error) bool
}

// RootStores is a root disk that names where its clones are made (#1285): a jail records it
// before its clone, and a teardown acts on the clone, its capture's generations, its
// checkout or its fork's view only where the disk says that record still holds, never in a
// store, or on a disk, a node was configured with since.
type RootStores interface {
	// RootStoreID names where a new clone is made: never empty.
	RootStoreID(ctx context.Context) (string, error)
	// RootStoreHolds answers nil when a teardown of the clone name, recorded as made in
	// recorded, acts where it was made; an error when it would act elsewhere, or that could
	// not be told.
	RootStoreHolds(ctx context.Context, name, recorded string) error
}

// RecordingRootDisk is a root disk that can make a launch's clone somewhere other than
// its RootStoreID named, a node's pool making it in the site's store when it cannot
// take it (#707). It calls record with that store's id before it asks for the clone,
// and makes nothing when record fails, so the jail names where the clone is before it
// exists.
type RecordingRootDisk interface {
	CloneRootRecording(ctx context.Context, image, name string, capacity config.ByteSize,
		record func(store string) error) (string, error)
}

// RecordedRootDiscarder is a root disk whose discard acts on where the jail recorded
// the disk was made, proving that store is still this node's before it discards there.
type RecordedRootDiscarder interface {
	DiscardRootRecorded(ctx context.Context, name, recorded string) error
}

// RootUse is what a launch's root disk is for (#707).
type RootUse int

const (
	// RootForStore is a disk kept in, or published to, the site's store: a golden build's,
	// a restore's, a workspace's, a browser session's, a completion root's. THE ZERO, so a
	// launch not proved a job's is never given a disk a store cannot capture or keep.
	RootForStore RootUse = iota
	// RootForJob is a job's own root, which nothing reads after its teardown.
	RootForJob
)

// LaunchRootDisks is a root disk that makes a launch's root in a place chosen by what it is
// for (#707): a node whose job roots are on its own pool keeps every other disk in the site's
// store. A disk without it makes every launch's root itself.
type LaunchRootDisks interface {
	RootDiskFor(use RootUse) RootDisk
}

// rootUseOf is what spec's root disk is for: a job's own only when it is a GitHub Actions job,
// not restored from a golden, booting no completion root and running no workspace or browser
// session, since each of those keeps or publishes its disk.
func rootUseOf(spec provider.Spec, restore bool) RootUse {
	if restore || spec.Workload != provider.WorkloadJob || spec.CompletionRoot || spec.Workspace != nil ||
		spec.Browser != nil {
		return RootForStore
	}

	return RootForJob
}

// Provider launches one Firecracker microVM per job.
type Provider struct {
	log *slog.Logger
	// probeResolve, probeRoots and probeAdmit replace, for a test, how a session's egress probe
	// resolves its edge's name, which roots verify it and what of its address is admitted
	// (#1565); nil, the system's resolver and roots, and probeAdmits.
	probeResolve func(ctx context.Context, network, host string) ([]netip.Addr, error)
	probeRoots   *x509.CertPool
	probeAdmit   func(netip.Addr) error
	owner        string
	cfg          config.FirecrackerConfig
	disk         RootDisk

	// guestService is node.cache.listen, which a runner's fork reaches through its
	// namespace's forwarder (WithGuestService); invalid restores no runner in a namespace.
	guestService netip.AddrPort

	// poolStops is when each guest was last named for a stop of this host's (a full root
	// pool, rules that could not be put back), listForStops lists the guests for it, nil
	// meaning List, and endingForStops names those egress owes an end, nil meaning the
	// egress host's Ending; only a test sets either.
	poolStops      poolStops
	egressStops    poolStops
	listForStops   func(ctx context.Context) ([]*Instance, error)
	endingForStops func() []string
	// findForStops finds an owed key's instance, nil meaning Find; only a test sets it. poolReading
	// is the pool's one read in flight, under poolMu.
	findForStops func(ctx context.Context, name string) (*Instance, bool, error)
	poolMu       sync.Mutex

	// held are the job roots' devices this process holds open (#1554), and
	// openRootDeviceFn how it opens one, which a test stands in.
	held             heldRoots
	openRootDeviceFn func(path string) (io.Closer, uint64, error)
	poolReading      chan poolAnswer
	// listing is the one List beside the owed-end poll in flight (#1489), under poolMu.
	listing chan listed

	// lifecycleGate stands in front of the host-wide flock inside this process: a
	// launch or teardown takes one unit and List takes all of them. Its waiters are
	// served in order, so a waiting List stops new launches, which flock alone does
	// not, and a stream of overlapping launches cannot keep List, and the inventory
	// behind it, out. While another process holds the flock, List gives the gate back
	// after each lifecycleGateBurst (lockLifecycle), admitting what queued meanwhile, so
	// then it stops this process's launches only a burst at a time. Built on first use;
	// see gate.
	lifecycleOnce sync.Once
	lifecycleGate *semaphore.Weighted
	// gateBurst, set only by a test, replaces lifecycleGateBurst (gateBurstFor).
	gateBurst time.Duration
	// claimStagedHook, set only by a test, runs between a claim's staging and its publication,
	// and an error from it stands for the process dying there: nothing is undone (#1086).
	claimStagedHook func(id string) error
	// lifecycleWaits, set only by a test before the call it observes, is told each
	// lifecycle or lease lock found held, by its path and mode: once per wait, and once
	// per List however many times it tries.
	lifecycleWaits func(path string, how int)

	// claimsGate stands in front of the claims flock inside this process, one holder at
	// a time, waited for within the caller's context; see lockClaims. Built on first
	// use, as lifecycleGate is.
	claimsOnce sync.Once
	claimsGate *semaphore.Weighted

	// egress puts each guest's network policy on its tap; nil refuses a listed one.
	egress *egress.Host
	// phaseNow is the clock a restore's phases are timed on, the wall clock when nil (phaseTime).
	phaseNow func() time.Time

	// execPath and execName are the firecracker binary with its symlinks already
	// followed, and the directory name the jailer derives from it.
	//
	// RESOLVED ONCE, AND THE RESOLVED PATH IS WHAT THE JAILER IS GIVEN. Passing the
	// configured symlink instead would let the two disagree the moment an operator
	// retargeted it: billet would build, enumerate and clean up under the name it
	// pinned at startup while the jailer chrooted into the new one — so the VMM
	// would boot into an empty directory, and a launch that failed that way would
	// leave a jail nothing lists. That is not hypothetical; it is what the first
	// manual smoke test did, and firecracker aborted with no message at all.
	execPath string
	execName string

	run runner
	// runInput is run for a command whose input is a secret (execRunnerInput).
	runInput inputRunner
	// runHolding is run with a descriptor the child inherits and is closed once it has
	// started: the egress exclusion, for an nft that changes the host's tables.
	runHolding func(ctx context.Context, bin string, args []string, held *os.File) ([]byte, error)
	lookPath   func(string) (string, error)
	mknod      mknodFunc
	chown      chownFunc
	chownOne   chownFunc
	apiFor     func(socket string) *vmmAPI
	// apiAs is apiFor for a VMM that must answer as a given uid (newVMMAPIAs). A
	// seam because the fake VMMs in tests answer as the test's own account.
	apiAs func(socket string, uid int) *vmmAPI
	// syncFile and syncDir are the durability boundary for ownership and resource
	// records. They are seams so crash-ordering tests can observe the operations a
	// normal filesystem cannot report after the fact.
	syncFile func(*os.File) error
	syncDir  func(string) error
	// pidOwner reports whether a pid is still a jail's VMM. A seam because it
	// reads /proc, and because the rule it enforces — never signal a pid billet
	// could not tie to this microVM — is only testable if "could not tell" can be
	// staged.
	pidOwner func(pid int, jailID string) (bool, error)
	// tapOwner reports the uid that owns a tap, and whether the device exists. A
	// seam because it reads /sys, and because what a teardown deletes depends on it.
	tapOwner func(tap string) (int, bool, error)
	// deviceOwners is every id that is a network device's owner or group on the host, and
	// the devices it is, whatever their names
	// (#522): a VMM given one could open the device. A seam because it reads /sys.
	deviceOwners func() (map[int][]string, error)
	// tapAlias reports a tap's alias, empty for none, and whether the device exists: what
	// proves a tap this deployment's (#1298). A seam for the same reasons.
	tapAlias func(tap string) (string, bool, error)
	// cpuinfoPath and hostKernel are where this host's compatibility record comes
	// from (hostCompatibility). Seams, because a test has to stage a host a
	// snapshot was not taken on.
	cpuinfoPath string
	hostKernel  func() (string, error)
	// goarch is this host's machine, and so its guests'. A seam because the other
	// machine's boot arguments would otherwise be unreachable from a test.
	goarch string
	// kvmClock boots an x86 guest on kvm-clock, which a golden needs so that a
	// restore's clock_realtime brings each fork's clock to the host's (ADR-017).
	kvmClock bool
	// digests remembers the digests of the VMM binary and the guest kernels.
	digests fileDigests
	// jailWrote reports whether a file in a jail is one its VMM wrote. A seam
	// because the account a VMM runs as is one only root can create files as.
	jailWrote func(st unix.Stat_t, res resources) bool
	// mountInVMM and unmountInVMM mount and unmount a suspension's scratch inside a VMM's own
	// mount namespace (#514), vmmRoot is the VMM's view of its chroot (/proc/<pid>/root), and
	// freeBytes the room a filesystem has and its device: seams because each needs root and a
	// running VMM.
	mountInVMM   func(pid int, is vmmIdentity, device, target string, uid, gid int) error
	unmountInVMM func(pid int, is vmmIdentity, target string) error
	vmmRoot      func(pid int, is vmmIdentity) (string, func(), error)
	freeBytes    func(path string) (uint64, uint64, error)
	// scratchMounted proves a directory, as a VMM's view of its chroot shows it, is the root of
	// a scratch's device (scratchMountedIn).
	scratchMounted func(root, target, device string) error
	// mountResume mounts a resume's scratch on the host at its place in the jail, before the
	// jailer copies the host's mounts (mountResumeScratch): a seam because it needs root.
	mountResume func(device, target string, uid, gid int) error
	// unmountHost unmounts a scratch mounted on the host (unmountScratch): a seam because it
	// needs root.
	unmountHost func(path string) error
	// vmmProcess finds a jail's VMM process (vmmPID): a seam because a fake VMM is none.
	vmmProcess func(j jail) (int, error)
	// runningVMM opens the executable of the process serving a jail's API socket,
	// which may no longer be the file at the configured path. A seam because it
	// needs the kernel's socket credentials and /proc/<pid>/exe.
	runningVMM func(ctx context.Context, j jail, res resources) (*os.File, error)

	// holdDialer reaches a guest's hold for a test; nil is the guest's own vsock
	// (dialHold).
	holdDialer func(ctx context.Context, instance string) (io.ReadWriteCloser, error)
	// vsockConnect connects a browser session's dial to its VMM's vsock socket for a test, which
	// asks what holds what at the connect; nil is a plain dial of the socket's path.
	vsockConnect func(ctx context.Context, path string) (net.Conn, error)
	// secretsDialer reaches a guest's secrets' receiver for a test; nil is the guest's
	// own vsock (dialReceiver).
	secretsDialer func(ctx context.Context, instance string) (io.ReadWriteCloser, error)
	// buildClock is the clock a capture holds a build token cleared as expired to, for a
	// test; nil is time.Now.
	buildClock func() time.Time
	// checkoutDialer reaches a guest's checkout service for a test; nil is the guest's own
	// vsock (dialCheckout).
	checkoutDialer func(ctx context.Context, instance string) (io.ReadWriteCloser, error)
	// checkoutStopWithin bounds a removal's signal after its freeze was asked
	// (guestcheckout.StopWithin); a test shortens it.
	checkoutStopWithin time.Duration
	// cloneDialer reaches a guest's clone status service for a test, past its
	// handshake; nil is the guest's own vsock (cloneConn).
	cloneDialer func(ctx context.Context, instance string) (io.ReadWriteCloser, error)
	// forkWait bounds one ask of a fork's copy for a test; zero is ForkWait.
	forkWait time.Duration
	// viewLosses are the checkouts' devices that lost writes, each by its disk's sequence
	// number, of which no view is taken; under flushMu.
	viewLosses map[string]string
	// onJoin, for a test, is told under flushMu that a strict write-back joined one already
	// running.
	onJoin func()
	// beforeFirstClaim, for a test, runs between a claim's read finding none and its exclusive
	// install, where another instance's claim may land.
	beforeFirstClaim func()
	// holdBound, proveBound and releaseBound bound waiting for a guest at its hold
	// (holdTimeout, proveTimeout, releaseTimeout); a test shortens them.
	holdBound, proveBound, releaseBound time.Duration

	// nodeName is the node this provider runs on, written on every golden it publishes
	// (WithNodeName); empty writes none.
	nodeName string
	// generationsDir keeps suspended workspaces' generations (WithGenerations), and
	// scratchDir the encrypted scratch their files pass through (WithScratch); empty keeps
	// none (#514).
	generationsDir string
	scratchDir     string
	// dmCrypt is where the kernel says dm-crypt is loaded (dmCryptModule), modulesDir its
	// release's module lists (empty for the running kernel's), mapperDir device-mapper's nodes
	// (/dev/mapper) and sysBlock the kernel's block devices (/sys/block); a test points each
	// elsewhere.
	dmCrypt, modulesDir, mapperDir, sysBlock string
	// detachLoop lets go of a loop device only while match accepts its status, on the
	// descriptor that read it (loopdev.DetachIf, #1845); a test answers its own.
	detachLoop func(loop string, match func(loopdev.Status) bool) (bool, error)
	// flushDisk writes a mapped device's dirty host pages back (flushDevice): a root
	// disk's before a capture publishes it, and a cache volume's before its drive is
	// replaced. A seam because a test's disks are no devices.
	flushDisk func(device string) error
	// rootFills reports whether a root clone's filesystem already fills its device
	// (ext4FillsDevice), so a launch skips a resize2fs with nothing to do. A seam
	// because a test's disks are no devices.
	rootFills func(device string) (bool, error)
	// slotHolds says whether a jail's cache slot node is the named host device
	// (sameBlockDevice), and openDisk opens one to write it back (openDiskDevice).
	// Seams because a test's slots hold no devices.
	slotHolds func(slot, device string) bool
	openDisk  func(device string) (diskHandle, error)
	// deviceBytes is a mapped block device's size (blockDeviceBytes), which a
	// workspace's guest is told its checkout has. A seam for the same reason.
	deviceBytes func(device string) (int64, error)
	// flushing is each device's write-back in flight before a detach, closed when it
	// ends (flushBefore), and unreported each device's lost writes no detach has been
	// told yet; diskSeq reads a device's kernel disk sequence number (readDiskSeq),
	// which a test's devices have none of.
	flushMu    sync.Mutex
	flushing   map[string]*writeBack
	unreported map[string]writesLoss
	diskSeq    func(device string) (string, bool)
	// slotLosses is the lost writes a detach that then failed heard, by instance and
	// slot (slotKey), told to the slot's next detach whatever device it is handed;
	// slotDevices the device, and its disk, each slot's unfinished detach wrote back;
	// awaiting, a test's, is told when a detach waits on a write-back in flight.
	slotLosses  map[string]error
	slotDevices map[string]slotDisk
	awaiting    func(device string)
	// removeCgroupFn is the cgroup teardown boundary. It is a seam so lifecycle
	// recovery tests can prove that a failed removal retains its retry authority.
	removeCgroupFn   func(jail) error
	removeCgroupAtFn func(string, jail) error
	// removeJailFn is a teardown's removal of a jail, a seam so a test can prove that one
	// that would not go keeps the claims it names (#1284).
	removeJailFn   func(jail) error
	procMountsPath string
	// cgroupStateFn and cgroupKillFn read and kill a microVM's cgroup, the stop's proof
	// (#1392); seams, so a test stands in for the kernel's cgroup v2.
	cgroupStateFn func(jail) (cgroupState, error)
	cgroupKillFn  func(jail) error
	// killWait bounds how long a killed VMM's cgroup is given to empty (cgroupKillWait), a
	// test's to shorten.
	killWait time.Duration
	// procMountInfoPath is this process's mountinfo, cgroupNS reads a cgroup namespace's link
	// and mountIDFn a path's mount: together they prove the cgroup2 mount the host's whole
	// hierarchy. bootIDPath is this boot's id.
	procMountInfoPath string
	cgroupNS          func(path string) (string, error)
	mountIDFn         func(path string) (uint64, error)
	bootIDPath        string
	kernelRelease     func() (string, error)
	// checkKVM is whether this machine can run a hardware-accelerated guest; a test answers it.
	checkKVM func() error
	// cgroupUnreadSaid is when cgroupKnown last said a cgroup could not be read, in unix nanoseconds.
	cgroupUnreadSaid atomic.Int64

	// bootWait bounds how long Launch waits for a VMM to answer its own API.
	bootWait time.Duration

	// wantAccounting is WithJobAccounting; accounting is what the host proved at
	// construction, and only a present controller is ever asked of the jailer.
	wantAccounting bool
	accounting     Accounting
	// cpuSysfs is where the host's cpus are described, and topology what a
	// cpu placement read from it at construction (node.firecracker.cpu_placement).
	cpuSysfs string
	topology topology
	// processStart reads a pid's start time; a seam for the tests, whose VMM
	// pid is a process that has exited.
	processStart func(pid int) (uint64, error)
	// openHandle takes the reference every signal goes through; a seam so a test
	// can record which signals teardown sends, and in what order.
	openHandle func(pid int) (signaller, bool, error)

	// pool is node.firecracker.workspace_network, the range each workspace's veth takes
	// a /30 of; the zero value, unset, refuses every workspace.
	pool netip.Prefix
	// workspaces are the workspace namespaces this process holds.
	workspaces workspaceRegistry
	// resuming names the instances a ResumeWorkspace call of this process carries now (#514): a
	// resume found unwoken that none carries is ended (RestoredReleased).
	resuming sync.Map
	// suspendRoom is the room every suspension this process carries now holds (#1687).
	suspendRoom roomReserved
	// createNS and openNS make a workspace's namespace and open a running VMM's; seams,
	// because a test host has no namespaces to make.
	createNS func() (netNamespace, error)
	openNS   func(pid int) (netNamespace, error)
	// hostNS is this process's own network namespace, where each workspace veth's host
	// end is sent by handle (workspacenet.Current), taken once it opens and kept;
	// openHostNS takes it, a seam for the same reason.
	hostNSMu   sync.Mutex
	hostNS     netNamespace
	openHostNS func() (netNamespace, error)
	// hostRulesMu holds writeHostRules to one at a time: a browser session's starts run
	// beside each other (#1132), and each reads the host's networks, writes the rules from
	// them and proves them, which another's write must not fall between.
	hostRulesMu sync.Mutex
	// onLinkApplied is the networks the host's rules around workspaces were last written refusing,
	// nil before any write; under hostRulesMu. watchNetworks says when the kernel changes them
	// (netwatch.Watch), a seam (#1467).
	onLinkApplied []netip.Prefix
	// hostScriptApplied is the host's rules this process last applied, under hostRulesMu: a write that
	// cannot read the host's networks leaves them in force rather than replace them with rules for
	// another routing that refuse none of those networks (#2088).
	hostScriptApplied string
	// hostScriptByMain says whether hostScriptApplied was written for guests routed by main.
	hostScriptByMain bool
	// onLinkProved is the host's networks the last proved write refused, this process's or recorded by
	// an earlier one, once onLinkProvedKnown, under hostRulesMu: what rules kept while those networks
	// cannot be read must cover (#2094).
	onLinkProved      []netip.Prefix
	onLinkProvedKnown bool
	// onLinkRecorded says onLinkProved is what the record under the chroot base holds.
	onLinkRecorded bool

	// bridgeExitMu holds ensureBridgeExit to one at a time (GHSA-7m25); bridgeExitSaid is the last
	// thing keepBridgeExit said of it under the same lock, once bridgeExitSaidOnce, so it is said once
	// until it changes.
	bridgeExitMu       sync.Mutex
	bridgeExitSaid     string
	bridgeExitSaidOnce bool
	watchNetworks      func(ctx context.Context, changed func(lost bool)) error
	// linkAlias reads the alias the kernel keeps on a device (sysLinkAlias), and
	// bridgeAddress a device's IPv4 address; seams because they read the host.
	linkAlias     func(name string) (string, bool, error)
	bridgeAddress func(name string) (netip.Prefix, error)
	// goldenNet reads a builder's network for its capture (readGoldenNetwork), and
	// hostAddrs every address on this host; seams for the same reason.
	goldenNet func(res resources) (*goldenNetwork, error)
	hostAddrs func() (map[string][]netip.Prefix, error)
	// guestLink makes the guest's device in its workspace's namespace (makeTap); a seam
	// so a real test with no VMM to carry a tap's frames can stand a guest in on a veth.
	guestLink func(inside func(bin string, args ...string) error, tap string, uid int) error
}

// signaller is what stopVMM signals through: vmmHandle on linux.
type signaller interface {
	signal(sig syscall.Signal) error
	close()
}

func openVMMHandle(pid int) (signaller, bool, error) {
	return openVMM(pid)
}

// runner executes one command. A seam, so a test can assert the ARGUMENTS billet
// builds — which is where the mistakes are — without a hypervisor.
type runner func(ctx context.Context, bin string, args []string) ([]byte, error)

// inputRunner is runner with input written on the child's standard input: a dm-crypt table,
// whose key may be in no argument.
type inputRunner func(ctx context.Context, bin string, args []string, input []byte) ([]byte, error)

// mknodFunc creates a block device node in the jail mirroring a host device.
type mknodFunc func(path, hostDevice string, uid, gid int) error

// chownFunc gives a tree to the account the jailer will drop to.
type chownFunc func(root string, uid, gid int) error

// Option configures a Provider.
type Option func(*Provider)

// WithLogger sets the logger. The default is slog.Default().
func WithLogger(log *slog.Logger) Option {
	return func(p *Provider) { p.log = log }
}

// WithNodeName names the node this provider runs on, which every golden it publishes
// records beside the deployment, so a golden in a cache pool several nodes share says
// which of them captured it.
func WithNodeName(name string) Option {
	return func(p *Provider) { p.nodeName = strings.TrimSpace(name) }
}

// WithGuestService names where the node's guest-facing service listens in the host's
// namespace (node.cache.listen), which a runner's fork reaches through a forwarder in its
// own namespace (#939). Without it a runner is never restored in a namespace.
func WithGuestService(listen netip.AddrPort) Option {
	return func(p *Provider) { p.guestService = listen }
}

// withRunner replaces process execution. Unexported because its parameter is.
func withRunner(r runner) Option {
	return func(p *Provider) {
		if r != nil {
			p.run = r
			p.runHolding = func(ctx context.Context, bin string, args []string, held *os.File) ([]byte, error) {
				if held != nil {
					_ = held.Close()
				}

				return r(ctx, bin, args)
			}
		}
	}
}

// withPrivileged replaces the two operations that need root, for a test that has
// neither root nor a device to mirror.
func withPrivileged(m mknodFunc, c chownFunc) Option {
	return func(p *Provider) {
		if m != nil {
			p.mknod = m
		}

		if c != nil {
			p.chown = c
			p.chownOne = c
		}
	}
}

// withPidOwner replaces the pid-to-microVM check, so a test can stage the answer
// billet must refuse to act on: "could not tell".
func withPidOwner(f func(pid int, jailID string) (bool, error)) Option {
	return func(p *Provider) {
		if f != nil {
			p.pidOwner = f
		}
	}
}

// withDeviceOwners replaces the kernel's answer to which uids own a network device.
func withDeviceOwners(f func() (map[int][]string, error)) Option {
	return func(p *Provider) {
		if f != nil {
			p.deviceOwners = f
		}
	}
}

// withTapOwner replaces the kernel's answer to whose a network device is.
func withTapOwner(f func(tap string) (int, bool, error)) Option {
	return func(p *Provider) {
		if f != nil {
			p.tapOwner = f
		}
	}
}

// withTapAlias replaces the kernel's answer to what a network device's alias is.
func withTapAlias(f func(tap string) (string, bool, error)) Option {
	return func(p *Provider) {
		if f != nil {
			p.tapAlias = f
		}
	}
}

// withHostAddrs replaces reading every address on this host, which New judges a
// workspace range against.
func withHostAddrs(f func() (map[string][]netip.Prefix, error)) Option {
	return func(p *Provider) {
		if f != nil {
			p.hostAddrs = f
		}
	}
}

// withLinkAlias replaces the read of the alias the kernel keeps on a device, for tests on
// a host without the devices they describe.
func withLinkAlias(f func(name string) (string, bool, error)) Option {
	return func(p *Provider) {
		if f != nil {
			p.linkAlias = f
		}
	}
}

// withAPIAs replaces the client for a VMM that must answer as a uid, for tests whose
// fake VMMs answer as the test's own account.
func withAPIAs(f func(socket string, uid int) *vmmAPI) Option {
	return func(p *Provider) {
		if f != nil {
			p.apiAs = f
		}
	}
}

// withDurability replaces filesystem syncs for crash-ordering tests.
func withDurability(file func(*os.File) error, dir func(string) error) Option {
	return func(p *Provider) {
		if file != nil {
			p.syncFile = file
		}

		if dir != nil {
			p.syncDir = dir
		}
	}
}

// withKVMClock boots every x86 guest with clocksource=kvm-clock, as a golden is
// built: Firecracker's clock_realtime corrects only a guest keeping time on
// kvm-clock, and a guest left on tsc resumes with its clock where the capture left
// it (measured, docs/reference/records/workspace-snapshots.md). A cold boot keeps
// the kernel's own choice.
func withKVMClock() Option {
	return func(p *Provider) { p.kvmClock = true }
}

// WithBootWait bounds how long Launch waits for a new VMM to answer.
func WithBootWait(d time.Duration) Option {
	return func(p *Provider) {
		if d > 0 {
			p.bootWait = d
		}
	}
}

// DefaultBootWait bounds the wait for a VMM to come up and answer its API.
//
// A microVM boots in tens of milliseconds and the API socket appears before the
// guest does, so this is a bound on a wedged process rather than a budget for
// booting. It is far inside the node command timeout, so a VMM that never answers
// surfaces as a launch failure the listener can hand capacity back for, rather
// than as a command the control plane gives up on and calls custody.
const DefaultBootWait = 30 * time.Second

// New builds a firecracker provider. owner names this billet deployment and is
// written into every jail it creates.
func New(owner string, cfg config.FirecrackerConfig, disk RootDisk, opts ...Option) (*Provider, error) {
	if err := deploymentid.Validate(owner); err != nil {
		return nil, fmt.Errorf("firecracker: invalid deployment identity: %w", err)
	}

	if disk == nil {
		return nil, errors.New("firecracker: a provider needs a root disk source: every guest " +
			"boots from a clone of a golden image, so there is nothing to launch without one")
	}

	// NORMALIZED AND RE-CHECKED HERE, because this constructor is exported and
	// cannot assume its configuration came through config.Load — the same reason
	// alloc.New and ec2.New re-apply their own rules. CheckFirecracker holds every
	// rule, so there is one place to get them right rather than two that drift.
	cfg.Normalize()

	if errs := config.CheckFirecracker(cfg); len(errs) > 0 {
		return nil, fmt.Errorf("firecracker: %w", errors.Join(errs...))
	}

	p := &Provider{
		log:            slog.Default(),
		owner:          owner,
		cfg:            cfg,
		disk:           disk,
		run:            execRunner,
		runInput:       execRunnerInput,
		dmCrypt:        dmCryptModule,
		mapperDir:      "/dev/mapper",
		sysBlock:       "/sys/block",
		detachLoop:     loopdev.DetachIf,
		runHolding:     execRunnerHolding,
		lookPath:       exec.LookPath,
		mknod:          mknodBlock,
		chown:          chownTree,
		chownOne:       os.Chown,
		apiFor:         newVMMAPI,
		apiAs:          newVMMAPIAs,
		syncFile:       func(file *os.File) error { return file.Sync() },
		syncDir:        syncDirectory,
		pidOwner:       pidIsVMM,
		tapOwner:       sysTapOwner,
		deviceOwners:   sysDeviceOwners,
		tapAlias:       sysTapAlias,
		cpuinfoPath:    "/proc/cpuinfo",
		hostKernel:     unameKernel,
		goarch:         runtime.GOARCH,
		jailWrote:      jailWritten,
		mountInVMM:     mountInVMM,
		unmountInVMM:   unmountInVMM,
		vmmRoot:        vmmRootOf,
		freeBytes:      statfsFree,
		scratchMounted: scratchMountedIn,
		mountResume:    mountResumeScratch,
		unmountHost:    unmountScratch,
		bootWait:       DefaultBootWait,
		holdBound:      holdTimeout,
		proveBound:     proveTimeout,
		releaseBound:   releaseTimeout,
	}
	p.removeCgroupFn = p.removeCgroup
	p.vmmProcess = p.vmmPID
	p.removeJailFn = jail.remove
	p.cgroupStateFn = p.cgroupStateOf
	p.cgroupKillFn = p.killCgroup
	p.openRootDeviceFn = openRootDevice
	p.killWait = cgroupKillWait
	p.runningVMM = func(ctx context.Context, j jail, res resources) (*os.File, error) {
		return apiPeerExecutable(ctx, j.socket(), res.UID)
	}
	p.flushDisk = flushDevice
	p.rootFills = ext4FillsDevice
	p.slotHolds = sameBlockDevice
	p.openDisk = openDiskDevice
	p.deviceBytes = blockDeviceBytes
	p.diskSeq = readDiskSeq
	p.processStart = hostProcessStart
	p.openHandle = openVMMHandle
	p.removeCgroupAtFn = p.removeCgroupAt
	p.procMountsPath = defaultProcMountsPath
	p.procMountInfoPath = "/proc/self/mountinfo"
	p.cgroupNS = os.Readlink
	p.mountIDFn = mountIDOf
	p.bootIDPath = "/proc/sys/kernel/random/boot_id"
	p.kernelRelease = kernelRelease
	p.checkKVM = checkKVM
	p.cpuSysfs = cpuSysfs
	p.createNS = func() (netNamespace, error) {
		ns, err := workspacenet.Create()
		if err != nil {
			return nil, err
		}

		return ns, nil
	}
	p.openNS = func(pid int) (netNamespace, error) {
		ns, err := workspacenet.Open(pid)
		if err != nil {
			return nil, err
		}

		return ns, nil
	}
	p.openHostNS = func() (netNamespace, error) {
		ns, err := workspacenet.Current()
		if err != nil {
			return nil, err
		}

		return ns, nil
	}
	p.linkAlias = sysLinkAlias
	p.watchNetworks = netwatch.Watch
	p.bridgeAddress = egress.InterfaceAddress
	p.goldenNet = p.readGoldenNetwork
	p.hostAddrs = hostAddresses
	p.guestLink = makeTap

	for _, opt := range opts {
		opt(p)
	}

	// AN OPTION MUST NOT BE ABLE TO PRODUCE A PANIC, which is the rule ec2.New
	// arrived at after guarding one option while claiming the invariant.
	if p.log == nil {
		return nil, errors.New("firecracker: WithLogger was given no logger")
	}

	// A NODE NAME EVERY GOLDEN RECORDS, refused here rather than at a capture's end,
	// after its guest was paused.
	if p.nodeName != "" {
		if err := checkLabel(p.nodeName, maxSnapshotName); err != nil {
			return nil, fmt.Errorf("firecracker: WithNodeName: %w", err)
		}
	}

	var err error

	if p.execPath, p.execName, err = resolveExec(cfg.BinaryPath); err != nil {
		return nil, err
	}
	if err := validateLifecycleExecName(p.execName); err != nil {
		return nil, fmt.Errorf("firecracker: resolved binary name %q cannot be recorded: %w",
			p.execName, err)
	}

	// AT CONSTRUCTION, because the alternative is per launch, after the root disk
	// has already been cloned, in an error that names no field.
	if err := checkSocketPath(cfg.ChrootBase, p.execName); err != nil {
		return nil, err
	}

	// READ ONCE, AT CONSTRUCTION, and only when asked: a key naming a file the
	// kernel does not provide fails every launch, so a controller the host did
	// not prove is left off rather than attempted.
	if p.wantAccounting {
		p.accounting = p.hostAccounting()
	}

	// A WORKSPACE RANGE THAT OVERLAPS AN ADDRESS THIS HOST HOLDS IS REFUSED HERE: a veth
	// given one would take a route the host already has, and the guest's traffic would
	// go wherever that route went.
	// AND A NODE WITH NO RANGE, OR ANOTHER, IS REFUSED while a workspace's veth is here.
	if cfg.WorkspaceNetwork != "" {
		if p.pool, err = config.ParseWorkspaceNetwork(cfg.WorkspaceNetwork); err != nil {
			return nil, fmt.Errorf("firecracker: %w", err)
		}
	}

	if err := checkWorkspacePool(p.pool, p.hostAddrs, p.linkAlias); err != nil {
		return nil, err
	}

	// AND THE PLACEMENT'S TOPOLOGY, PROVED ONCE: a cpuset key the kernel cannot
	// honour fails every launch, so a node asking for a placement this host
	// cannot carry out does not start.
	if p.cfg.CPUPlacement != "" {
		if err := p.requireCPUPlacement(); err != nil {
			return nil, fmt.Errorf("firecracker: %w", err)
		}
	}

	return p, nil
}

// Kind reports the backend this is.
func (p *Provider) Kind() config.ProviderKind { return config.ProviderFirecracker }

// trashPurging is a RootDisk whose discard defers the deletion to a purge.
type trashPurging interface {
	PurgeTrash(ctx context.Context) (int, error)
}

// PurgeDiscarded deletes the root disks earlier destroys moved out of use, and
// with them the discarded cache volumes that share the disk's pool.
func (p *Provider) PurgeDiscarded(ctx context.Context) (int, error) {
	purger, ok := p.disk.(trashPurging)
	if !ok {
		return 0, nil
	}

	n, err := purger.PurgeTrash(ctx)
	if err != nil {
		return n, fmt.Errorf("firecracker: purge discarded root disks and cache volumes: %w", err)
	}

	return n, nil
}

// Accepts reports whether this backend may run work of that trust class.
//
// A MICROVM IS A REAL ISOLATION BOUNDARY, so unlike the container backend this one
// CAN run code billet cannot vouch for: a fork's pull request gets its own kernel,
// and the machine is destroyed with the job.
//
// BUT THE BOUNDARY IS THE KERNEL, NOT THE NETWORK — the same distinction the ec2
// backend draws, and it is sharper here. That backend's guests are in a VPC
// somebody built; these are on a bridge on a machine that also holds the Ceph
// cluster, the control-plane database and, on the reference host, an overlay
// network that reaches production. A guest on the ordinary bridge reaches all of
// it. So untrusted work runs only once a SEPARATE bridge has been described for
// it, and its absence is what refuses the job — rather than defaulting onto the
// trusted one, which is the direction that cannot be undone once a job has run.
//
// UNKNOWN is refused outright, and that is a different judgement: untrusted is a
// classification billet made, while unknown means it could not classify the job at
// all, so there is no basis for choosing either network.
func (p *Provider) Accepts(trust provider.TrustClass) error {
	switch trust {
	case provider.TrustTrusted:
		return nil

	case provider.TrustUntrusted:
		if p.cfg.UntrustedBridge != "" {
			return nil
		}

		return errors.New("firecracker: refusing to run untrusted work until it has a network of " +
			"its own: a microVM isolates the kernel but not the bridge it is attached to, so set " +
			"node.firecracker.untrusted_bridge to one that reaches only what a fork's pull " +
			"request should be able to reach")

	case provider.TrustUnknown:
		return errors.New("firecracker: refusing to run work billet could not classify: an " +
			"unrecognised event establishes no provenance, so there is no basis for choosing " +
			"which network to place it on")

	default:
		return fmt.Errorf("firecracker: refusing to run %s work", trust)
	}
}

// bridgeFor reports which bridge a workload of that trust class attaches to.
func (p *Provider) bridgeFor(trust provider.TrustClass) string {
	if trust == provider.TrustUntrusted {
		return p.cfg.UntrustedBridge
	}

	return p.cfg.Bridge
}

// Launch starts one microVM running the job its JIT config names.
//
// IT RETURNS WHEN THE VMM SAYS IT IS RUNNING, not when the jailer returns. That is
// not belt and braces: `jailer --daemonize` exits 0 for a VM that died during
// startup — measured, with a pid file and an API socket both present beside a VMM
// that had exited 1 — which is exactly the shape of the docker default-command bug
// this repository was bitten by, where every signal reported success and no runner
// ever started.
func (p *Provider) Launch(ctx context.Context, spec provider.Spec) (*Instance, error) {
	return p.start(ctx, spec, "", provider.SnapshotEvidence{}, nil)
}

// Restore starts one microVM from a snapshot this node has published, rather than
// from a cold boot. The spec names the lease, the trust class and the root disk
// generation that was captured with the snapshot, exactly as a launch does.
//
// EVERYTHING BEFORE THE VMM IS A LAUNCH'S, the lease lock, the lifecycle record, the
// claimed jail, the clone and the unwind, because what a restore leaves behind on a
// failure is the same set of things a launch does, and one path is what keeps them
// accounted for. Only the last step differs: the snapshot is linked into the jail
// and loaded through restore, in place of configuring and booting a kernel.
//
// ONLY THE GOLDEN want NAMES: the evidence its capture answered, which the caller
// kept. A snapshot that is not that golden, and a restore given no evidence, are
// refused before anything is claimed (see provider.SnapshotEvidence).
func (p *Provider) Restore(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	if err := refuseRestore(spec, snapshot); err != nil {
		// A RUNNER'S FORK REFUSED HERE made nothing, and is judged as every other's (#939).
		if spec.Forked && spec.Workload == provider.WorkloadJob {
			return nil, p.neverReleased(ctx, spec.Name, false, err)
		}

		return nil, err
	}

	return p.start(ctx, spec, snapshot, want, nil)
}

// refuseRestore is what Restore refuses before anything is claimed.
func refuseRestore(spec provider.Spec, snapshot string) error {
	if snapshot == "" {
		return fmt.Errorf("firecracker: %w: a restore of %s names no snapshot",
			errSnapshotNotPublished, spec.Name)
	}

	// TRUSTED WORK ONLY, BUT A RUNNER'S FORK, which an untrusted tier may run too (ADR-060): it is
	// proved unique before its release (#938), its vsock reaches nothing on the host and is
	// dialled at its hold alone, and its golden carries no secret. Every other restore is a
	// workspace's or a browser's, trusted by their own rules.
	untrustedFork := spec.Trust == provider.TrustUntrusted && spec.Forked && spec.Workload == provider.WorkloadJob
	if spec.Trust != provider.TrustTrusted && !untrustedFork {
		return fmt.Errorf("firecracker: %s is %s work, and only trusted work, or a runner's fork, is restored "+
			"from a golden", spec.Name, spec.Trust)
	}

	if spec.Workload == provider.WorkloadGoldenBuild {
		return fmt.Errorf("firecracker: %s is a golden build, which boots its image, never a golden",
			spec.Name)
	}

	// A FORK'S CACHES ATTACH AFTER IT RUNS (VolumeAttacher), into the empty slots its
	// golden declared: a volume named before boot would be opened by the VMM under a
	// guest kernel that believes the slot empty. A RUNNER'S FORK'S ARE ATTACHED BY ITS
	// RESTORE (#939), once it is proved unique and before it is released, so its agent finds
	// them when it first reads its own metadata; nothing else of a restore names any.
	if len(spec.Volumes) != 0 && !runnerFork(spec, snapshot) {
		return fmt.Errorf("firecracker: %s names %d cache volumes before boot, and a fork attaches its "+
			"caches once it runs", spec.Name, len(spec.Volumes))
	}

	// NEVER GROWN. A restored guest's kernel already has the root filesystem mounted
	// at the size it had when the snapshot was taken; resizing it underneath would
	// change a filesystem the guest believes it knows.
	if spec.Disk > 0 {
		return fmt.Errorf("firecracker: %s asks for a %s root disk, and a restore keeps the "+
			"size the snapshot was taken at", spec.Name, spec.Disk)
	}

	return nil
}

// start is Launch, Restore and a resume: a cold boot when snapshot is empty and resume nil, a
// restore of that published snapshot, which must be the golden want names, otherwise, and with
// resume the suspended generation it names (#514), proved before its generation was claimed.
func (p *Provider) start(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence, resume *resumeSource,
) (_ *Instance, err error) {
	// A RESTORE LOADS A GUEST, a golden's or a suspension's, rather than boot one.
	restored := snapshot != "" || resume != nil

	// A RUNNER'S FORK THAT FAILED IS JUDGED NEVER RELEASED, OR NOT (#939, neverReleased),
	// under the lease's lock: a refusal before this call takes it takes it to be judged, and
	// a lock this call could not take says nothing.
	forked := runnerFork(spec, snapshot)
	locked, lockRefused := false, false

	defer func() {
		if forked && !locked && !lockRefused {
			err = p.neverReleased(ctx, spec.Name, false, err)
		}
	}()

	if err := checkSpec(spec); err != nil {
		return nil, err
	}

	// Checked again here, not only via Accepts. A caller is expected to ask first so
	// a refusal costs no runner registration, but a backend that only refuses when
	// asked politely is not a boundary.
	if err := p.Accepts(spec.Trust); err != nil {
		return nil, fmt.Errorf("%w (job %s)", err, spec.Name)
	}

	// NOTHING IS STARTED THAT COULD NOT BE STOPPED (#1392): a microVM is stopped only through
	// its cgroup, on the hierarchy proved the host's, so a host where that cannot be proved
	// runs none, rather than a microVM no teardown could ever release.
	if err := p.stoppable(); err != nil {
		return nil, fmt.Errorf("firecracker: %s is not started, since its microVM could not be stopped: %w",
			spec.Name, err)
	}

	// AND SO IS AN ALLOWLIST, for the same reason. Without this a provider built
	// with no host would launch a listed tier's guest open.
	if spec.Egress.Listed() {
		if err := p.EgressReady(); err != nil {
			return nil, fmt.Errorf("firecracker: %s has a network allowlist that cannot be applied: %w",
				spec.Name, err)
		}
	}

	// A RESTORE'S DISK IS THE SNAPSHOT'S, read before anything is claimed: the
	// golden's system disk its memory was taken with, and the exact generation that
	// disk was cloned from, which pairs the restore with the guest's kernel.
	var golden compatibility

	var goldens GoldenRootDisk

	if snapshot != "" {
		var err error
		if goldens, err = p.goldens(); err != nil {
			return nil, err
		}

		if golden, err = p.goldenOf(snapshot, spec, want); err != nil {
			return nil, err
		}

		restoreDisk := p.launchDisk(rootUseOf(spec, true))

		// A RUNNER'S FORK IS BOUND TO THE STORE ITS CLONE IS MADE IN (#2397), before anything is asked of it: what
		// its image names here now, and the golden's disk the fork clones, are that one cluster's, whatever the
		// configuration does meanwhile.
		if binder, ok := restoreDisk.(storeBinder); ok && forked {
			pinned, _, err := binder.PinStore(ctx, "")
			if err != nil {
				return nil, fmt.Errorf("firecracker: could not tell whether %s's golden %s is of the generation "+
					"%s resolves to: %w", spec.Name, snapshot, bounded(spec.Image), err)
			}

			ctx = pinned
		}

		// AND BOOTS THE GUEST ITS TIER'S COLD LAUNCH WOULD (#939): of an alias, only a golden of the
		// generation the alias resolves to here now, as the newest verified generation of its disk's pool,
		// so a newer verified image reaches forked runners once their golden is built again.
		if forked && isAlias(spec.Image) {
			current, err := restoreDisk.ResolveGeneration(ctx, spec.Image, GuestContract)
			if err != nil {
				return nil, fmt.Errorf("firecracker: could not tell whether %s's golden %s is of the generation "+
					"%s resolves to: %w", spec.Name, snapshot, bounded(spec.Image), err)
			}

			if current != golden.Image {
				return nil, fmt.Errorf("firecracker: %w: %s's golden %s was built from %s, and %s resolves to %s "+
					"here", provider.ErrGoldenStale, spec.Name, snapshot, bounded(golden.Image), bounded(spec.Image),
					bounded(current))
			}
		}

		// AND OF THAT NAME IN THIS NODE'S IMAGE POOL, not in one it was configured with before (#2412).
		if forked {
			here, err := goldens.GoldenSourceHere(ctx, golden.Disk)
			if err != nil {
				return nil, fmt.Errorf("firecracker: could not tell which image pool %s's golden %s was built from: %w",
					spec.Name, snapshot, err)
			}

			if !here {
				return nil, fmt.Errorf("firecracker: %w: %s's golden %s was built from %s in another image pool than "+
					"this node's", provider.ErrGoldenStale, spec.Name, snapshot, bounded(golden.Image))
			}
		}

		spec.Image = golden.Image
	} else if resume != nil {
		// A SUSPENSION'S OWN DISK AND KERNEL, AS ITS RECORD SAYS, proved before it was claimed.
		golden = resume.golden
		spec.Image = golden.Image
	}

	// A WORKSPACE'S NETWORK, PROVED POSSIBLE BEFORE ANYTHING IS CLAIMED: the golden's
	// network known, a list to apply, a range for its veth, and the host's rules around
	// every workspace in force.
	var network goldenNetwork

	// A RUNNER'S FORK'S NETWORK TOO (#939), a workspace's namespace without a workspace, and
	// what its forwarders carry it to through its gateway.
	var ways forkWays

	switch {
	case spec.Workspace != nil:
		var err error
		label := snapshot
		if resume != nil {
			label = "generation " + resume.rec.Generation
		}

		if network, err = p.checkWorkspace(ctx, spec, label, golden); err != nil {
			return nil, err
		}
	case forked:
		var err error
		if network, ways, err = p.checkRunnerFork(ctx, spec, snapshot, golden); err != nil {
			return nil, err
		}
	}

	// TIMED BY PHASE, because a node launches one guest at a time and the phases
	// are what decide how many it can start a minute.
	started := time.Now()

	held, err := p.holdLease(ctx, spec.Name)
	if err != nil {
		lockRefused = true

		return nil, err
	}
	defer held.release()

	// JUDGED BEFORE THE LOCK IS LET GO (deferred after it, so run first): nothing of this
	// lease's can be made between the look and the answer.
	locked = true

	defer func() {
		if forked {
			err = p.neverReleased(ctx, spec.Name, true, err)
		}
	}()

	lockWait := time.Since(started)

	if err := p.reserveLifecycle(ctx, spec.Name); err != nil {
		return nil, err
	}

	j := p.jailFor(spec.Name)

	// THE JAIL IS CLAIMED BEFORE ANYTHING IS CLONED, and the order is not tidiness.
	// A clone exists in the cluster and a mapping exists in the kernel the instant
	// CloneRoot returns; if billet died between that and creating the jail, nothing
	// on this host would carry the lease's name — List would report nothing, Find
	// would say "not found", the caller would conclude nothing started and free the
	// lease, and the clone would hold pool space with no way left to attribute it.
	// A jail with a durable owner marker exists first, so every later clone can be
	// attributed. The jail appears under the lease's name only with its marker, by a
	// rename (#1086): a crash before it leaves a staging directory that List removes.
	//
	// ErrJailExists MUST NOT UNWIND. Refusing a jail that already exists is a refusal
	// to touch a previous microVM's state, so tearing it down would destroy exactly
	// what the error says was left alone. claim cleans up only its own staging
	// directory, and a jail only once its own rename proved this call published it.
	//
	// NOR IS ONE CLAIMED BESIDE A CGROUP ALREADY AT ITS PATH (#1392): its stop would read
	// that cgroup as its own VMM's, and it is another jail's of the same id (another chroot
	// base, or a probe a verifier left). A relaunch of the id had its own removed by the
	// lifecycle's reservation. A cgroup that cannot be read is could-not-tell.
	if state, err := p.cgroupStateFn(j); err != nil {
		return nil, errors.Join(fmt.Errorf("firecracker: %s is not started: whether a cgroup is at its path "+
			"already could not be told: %w", spec.Name, err), p.releaseLifecycle(spec.Name))
	} else if state != cgroupAbsent {
		return nil, errors.Join(fmt.Errorf("firecracker: %s is not started: a cgroup is at its path already "+
			"(another jail's of the same id, under another chroot base or left by a verifier), so its stop could "+
			"not tell its microVM from that one; once nothing runs in it, remove the cgroup, or the jail that "+
			"made it", spec.Name), p.releaseLifecycle(spec.Name))
	}

	if err := p.claim(j); err != nil {
		if _, statErr := os.Stat(j.dir()); errors.Is(statErr, os.ErrNotExist) {
			return nil, errors.Join(err, p.releaseLifecycle(spec.Name))
		} else if statErr != nil {
			return nil, errors.Join(err, fmt.Errorf("firecracker: verify failed claim cleanup for %s: %w",
				j.dir(), statErr))
		}

		return nil, err
	}

	// THE HOST'S SCARCE THINGS, TAKEN AND WRITTEN DOWN BEFORE ANYTHING USES THEM.
	// A uid and a device name are allocated rather than derived, so teardown can only
	// find them again by reading what this recorded — and it has to be readable
	// before the first thing that would need releasing exists.
	res, err := p.claimResources(ctx, j)
	if err != nil {
		return nil, errors.Join(err, j.remove())
	}

	if res, err = p.claimCPUs(ctx, j, res, spec.VCPU); err != nil {
		return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
	}

	// AN APPLICATION'S BUILD, RECORDED BEFORE ITS GUEST STARTS (#518): only a build recorded
	// with one is handed its token, and only for that repository.
	if spec.Workload == provider.WorkloadGoldenBuild && spec.Application != nil {
		res.Application = &applicationRecord{Repository: spec.Application.Repository,
			RepositoryID: spec.Application.RepositoryID, Commit: spec.Application.Commit,
			Digest: spec.Application.Digest}

		if err := p.writeResources(j, res); err != nil {
			return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
		}
	}

	// AND A WORKSPACE'S NETWORK, RECORDED BEFORE ANY OF IT IS MADE, so a teardown after a
	// crash knows the veth there may be to find.
	if spec.Workspace != nil {
		rec, err := p.workspaceRecordFor(res, network, spec)
		if err != nil {
			return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
		}

		res.Workspace = &rec

		if spec.Browser != nil {
			res.Browser = spec.Browser.SessionID
		}

		// A RESUMED GUEST IS ITS SOURCE'S OWN, proved unique once, which it never proves again.
		if resume != nil {
			res.Unique = resume.rec.Unique
		}

		if err := p.writeResources(j, res); err != nil {
			return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
		}
	}

	// AND A RUNNER'S FORK'S, the same way, for the same reason.
	if forked {
		rec, err := p.runnerRecordFor(res, network, ways, spec)
		if err != nil {
			return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
		}

		res.Workspace = &rec

		if err := p.writeResources(j, res); err != nil {
			return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
		}
	}

	// KEPT SO A VANISHED GENERATION CAN BE RE-RESOLVED. A tier naming `@verified` is
	// asking for "whichever is newest and proved", and if that one is deleted
	// between resolving it and cloning it, the right answer is the next one -- not a
	// failed job.
	requested := spec.Image

	// RESOLVED HERE, SO EVERYTHING AFTER IT NAMES ONE GENERATION. A tier may say
	// `@verified`, which means "the newest one proved to boot" — a moving target by
	// design. Passing that through would leave the launch log, and therefore any
	// later question about which image a job actually ran, pointing at a word rather
	// than at an artifact somebody can go and look at.
	// THE DISK THIS LAUNCH'S ROOT IS MADE ON, chosen once by what it is for (#707): every
	// launch-time question of the disk below is asked of it, and the jail records its store.
	disk := p.launchDisk(rootUseOf(spec, restored))

	// A RESTORE CLONES ITS GOLDEN'S DISK ON THE DISK CHOSEN, whose store the jail records.
	if snapshot != "" {
		chosen, ok := disk.(GoldenRootDisk)
		if !ok {
			return nil, errors.Join(fmt.Errorf("firecracker: %s's restore was given a disk that cannot clone a "+
				"golden's system disk", spec.Name), p.unwindBeforeClone(ctx, j, res))
		}

		goldens = chosen
	}

	var suspensions WorkspaceSuspensions

	if resume != nil {
		chosen, ok := disk.(WorkspaceSuspensions)
		if !ok {
			return nil, errors.Join(fmt.Errorf("firecracker: %s's resume was given a disk that keeps no "+
				"suspension", spec.Name), p.unwindBeforeClone(ctx, j, res))
		}

		suspensions = chosen
	}

	// THE STORE THE CLONE IS MADE IN, RECORDED BEFORE IT IS (#1285), so a teardown by a node
	// configured since with another store keeps the jail rather than discard there. One that
	// cannot be read refuses the launch: a clone it cannot name is one a teardown could not
	// judge.
	// A HELD BUILD ONLY ON A DISK THAT NAMES ITS STORE (#516 stage 4c): one that names none cannot be held to it.
	if _, ok := disk.(RootStores); spec.RootHeld && !ok {
		return nil, errors.Join(&provider.RootRefused{Reason: provider.RootStoreMismatch,
			Detail: "this launch's root disk names no store, and the build was placed in " +
				bounded(spec.ExpectedStore)}, p.unwindBeforeClone(ctx, j, res))
	}

	if stores, ok := disk.(RootStores); ok {
		// BOUND TO THE STORE IT NAMES, where the disk binds (#2369), before anything of the store is read: the
		// generation `@verified` resolves to, its kernel, the store recorded, the size read, the clone, what an alias
		// retry resolves and an unwind's discard are all that one cluster's, read once, whatever the configuration
		// does meanwhile. Its pin answers the store as RootStoreID does, in its place.
		var (
			id  string
			err error
		)

		binder, binds := disk.(storeBinder)
		if binds {
			var pinned context.Context

			if pinned, id, err = binder.PinStore(ctx, ""); err == nil {
				ctx = pinned
			}
		} else {
			id, err = stores.RootStoreID(ctx)
		}

		if err == nil && id == "" {
			err = errors.New("the disk named none")
		}

		// A HELD BUILD'S STORE IS COULD-NOT-TELL HERE, asked again, never a refusal (#516 stage 4c), unless
		// it was measured to be another store, which is a mismatch (#2369).
		switch {
		case err != nil && spec.RootHeld && provider.IsStoreElsewhere(err):
			err = &provider.RootRefused{Reason: provider.RootStoreMismatch, Detail: err.Error()}
		case err != nil && spec.RootHeld:
			err = &provider.RootRefused{Reason: provider.RootUnmeasured, Detail: err.Error()}
		}

		if err != nil {
			return nil, errors.Join(fmt.Errorf("firecracker: name the store %s's root disk is made in: %w",
				spec.Name, err), p.unwindBeforeClone(ctx, j, res))
		}

		// A HELD BUILD'S ROOT ONLY IN THE STORE IT WAS PLACED IN (#516 stage 4c), as this launch's disk names
		// it, which a configuration replaced since its node's check may have moved.
		if spec.RootHeld && id != spec.ExpectedStore {
			return nil, errors.Join(&provider.RootRefused{Reason: provider.RootStoreMismatch,
				Detail: fmt.Sprintf("this launch's root disk is in %s, and the build was placed in %s", bounded(id),
					bounded(spec.ExpectedStore))}, p.unwindBeforeClone(ctx, j, res))
		}

		// ANY OTHER LAUNCH HELD TO A STORE (#2397), a probe's whose command is bound to one, on a disk that binds:
		// its generation is resolved, and its root made, in that store or nowhere. A disk that binds nothing (a
		// node's own pool) makes no root in a store; one it falls back to is held where its record is asked.
		if !spec.RootHeld && binds && spec.ExpectedStore != "" && id != spec.ExpectedStore {
			return nil, errors.Join(fmt.Errorf("firecracker: %s's root disk is in %s, and the launch is held to %s",
				spec.Name, bounded(id), bounded(spec.ExpectedStore)), p.unwindBeforeClone(ctx, j, res))
		}

		res.RootStore = id

		if err := p.writeResources(j, res); err != nil {
			return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
		}
	}

	// ITS SUSPENDED DISK IS IN THE STORE ITS RECORD NAMES, and resumes nowhere else.
	if resume != nil && res.RootStore != resume.rec.RootStore {
		return nil, errors.Join(fmt.Errorf("firecracker: %s's suspension was made in the store %s, and this node's "+
			"root disk is in %s", spec.Name, bounded(resume.rec.RootStore), bounded(res.RootStore)),
			p.unwindBeforeClone(ctx, j, res))
	}

	image, err := p.resolveRoot(ctx, disk, spec)
	if err != nil {
		return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
	}

	spec.Image = image

	// WHICH KERNEL THIS GENERATION WAS VERIFIED AGAINST, resolved before anything
	// is placed in the jail. A node-wide kernel is a default, not a decision: an
	// operator who points one config at two generations that need different kernels
	// has no way to be right, and the resulting failure lands inside a job rather
	// than at launch.
	kernel, err := p.kernelForOn(ctx, disk, spec.Image)
	if err != nil {
		return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
	}

	// THE KERNEL ITS RECORD WAS PROVED AGAINST, before its generation was claimed.
	if resume != nil && kernel != resume.kernel {
		return nil, errors.Join(fmt.Errorf("firecracker: %s's resume resolves the kernel %s, and its generation was "+
			"proved against %s", spec.Name, kernel, resume.kernel), p.unwindBeforeClone(ctx, j, res))
	}

	// AND IN THE ROOT RECORD, WHICH OUTLIVES THE JAIL (#1494), before any clone is asked for:
	// a cleanup that finds the lifecycle record without its jail discards only there. A disk
	// that names no store is discarded by name, as it always was.
	root := rootRecord{kind: rootByName}
	if res.RootStore != "" {
		root = rootRecord{kind: rootStore, store: res.RootStore}
	}

	if err := p.recordRoot(spec.Name, root); err != nil {
		return nil, errors.Join(err, p.unwindBeforeClone(ctx, j, res))
	}

	cloneStarted := time.Now()

	var device string

	switch {
	case snapshot != "":
		device, err = goldens.CloneGolden(ctx, golden.Disk, spec.Name)
	case resume != nil:
		// RECORDED BEFORE ITS DISK IS RENAMED: a teardown gives a resume never woken its disk back.
		device, err = p.resumeRoot(ctx, j, &res, suspensions, resume)
	default:
		// WHERE THE CLONE IS MADE, written before it is (#707), and undone before a
		// retry only once what the earlier try may have left there is discarded, so
		// the jail never names one place while the disk is in another.
		first := res.RootStore
		record := func(store string) error {
			// A HELD BUILD'S CLONE NEVER MADE IN ANOTHER STORE (#516 stage 4c), refused before it is; nor any
			// launch's held to a store (#2397).
			if spec.RootHeld && store != spec.ExpectedStore {
				return &provider.RootRefused{Reason: provider.RootStoreMismatch,
					Detail: fmt.Sprintf("its clone would be made in %s, and the build was placed in %s", bounded(store),
						bounded(spec.ExpectedStore))}
			}

			if spec.ExpectedStore != "" && store != spec.ExpectedStore {
				return fmt.Errorf("firecracker: %s's clone would be made in %s, and the launch is held to %s",
					spec.Name, bounded(store), bounded(spec.ExpectedStore))
			}

			was := res.RootStore
			res.RootStore = store

			if err := p.writeResources(j, res); err != nil {
				res.RootStore = was

				return err
			}

			return p.recordRoot(spec.Name, rootRecord{kind: rootStore, store: store})
		}
		unrecord := func() error {
			if res.RootStore == first {
				return nil
			}

			if err := p.discardRootOf(ctx, spec.Name, res.RootStore); err != nil {
				return fmt.Errorf("firecracker: discard what an earlier try left of %s's root disk in %s: %w",
					spec.Name, res.RootStore, err)
			}

			return record(first)
		}

		resolvedFor := spec.Image

		device, err = p.cloneResolved(ctx, disk, requested, &spec, record, unrecord, p.rootHold(disk, &spec))

		// THE KERNEL OF THE GENERATION CLONED, NOT THE ONE FIRST RESOLVED (#1501): an alias whose
		// generation was removed before its clone takes the next, which may have been verified
		// against another kernel, and booting the first's would be a pairing nothing verified.
		// One that cannot be resolved fails the launch with the clone, unwound below.
		if err == nil && spec.Image != resolvedFor {
			if kernel, err = p.kernelForOn(ctx, disk, spec.Image); err != nil {
				err = fmt.Errorf("resolve the kernel of %s, the generation its alias took next: %w", spec.Image, err)
			}
		}
	}

	// A HOLD THAT REFUSED BEFORE ANY CLONE WAS ASKED LEFT NOTHING TO DISCARD (#516 stage 4c): unwound as a
	// launch that never cloned, so a store unreadable meanwhile keeps no jail for its next attempt to find.
	if refused, ok := errors.AsType[nothingCloned](err); ok {
		return nil, errors.Join(
			buildFailure(ctx, spec, fmt.Errorf("firecracker: root disk for %s: %w", spec.Name, refused.error)),
			p.unwindBeforeClone(ctx, j, res))
	}

	if err != nil {
		// A CLONE ERROR DOES NOT PROVE NO CLONE EXISTS. `rbd clone` can be killed by
		// a cancelled context after the cluster has already created the image, and
		// the map-failure path says outright that it may leave one behind. Removing
		// the jail without discarding would then leave a cache-pool image with
		// nothing on the host carrying its name — which is the unattributable orphan
		// claiming the jail first exists to prevent, reached through a caller's
		// timeout instead of a crash.
		//
		// AND WHY IT FAILED IS JUDGED BEFORE THE UNWIND (#2402), whose discard may itself be cut off.
		return nil, errors.Join(
			buildFailure(ctx, spec, fmt.Errorf("firecracker: root disk for %s: %w", spec.Name, err)),
			p.unwind(ctx, j, spec, res, err))
	}

	// A BROWSER GOLDEN'S BUILD, RECORDED BEFORE ITS GUEST STARTS (#1109): the digest of Chrome's
	// directory the completion of the generation its root was cloned from said, read only once the
	// clone has settled which generation that is (an alias resolves at the clone, and may take the
	// next), and that generation with it, which its capture holds the guest's word to. A record that
	// could not be read refuses the build, never builds it unverified.
	if spec.Workload == provider.WorkloadGoldenBuild && spec.GoldenBrowser {
		rec, err := p.browserBuildOf(ctx, spec)
		if err == nil {
			res.BrowserBuild = &rec
			err = p.writeResources(j, res)
		}

		if err != nil {
			return nil, errors.Join(buildFailure(ctx, spec, err), p.unwind(ctx, j, spec, res, err))
		}
	}

	// THE FILESYSTEM, NOT ONLY ITS DEVICE. RBD resize makes blocks addressable by
	// the kernel; ext4 keeps the size recorded in its superblock until resize2fs
	// changes it. Doing that here, while the clone is mapped and unmounted, makes
	// the tier's capacity real before the first guest instruction and works for
	// every already-published image rather than requiring a new guest agent.
	growStarted := time.Now()
	clone := growStarted.Sub(cloneStarted)

	if spec.Disk > 0 {
		if err := p.growRootFilesystem(ctx, spec.Name, device); err != nil {
			return nil, errors.Join(buildFailure(ctx, spec, err), p.unwind(ctx, j, spec, res, err))
		}
	}

	// A JOB'S OWN ROOT IS HELD OPEN BY THE NODE (#1554), after its filesystem is grown (resize2fs
	// opens the device exclusively, as the hold does) and before its VMM opens it: the VMM's
	// close is then never the device's last, so its kill is not held up by writing back a
	// disk that is about to be discarded. A restore, a workspace's, a golden build's and a
	// completion root's are never held: their disks are kept.
	if snapshot == "" && rootUseOf(spec, false) == RootForJob {
		p.holdRoot(ctx, disk, spec.Name, device)
	}

	bootStarted := time.Now()
	grow := bootStarted.Sub(growStarted)

	// FROM HERE EVERY FAILURE UNWINDS WHAT IT MADE, in reverse order, and says so if
	// it cannot. The caller treats a launch error as "billet does not know whether
	// something started" and asks Find — so this is not the safety net, it is the
	// ordinary case being tidy. What it must never do is replace the reason the
	// launch failed with the reason a cleanup failed.
	inst, err := p.launch(ctx, j, spec, device, kernel, res, snapshot, want, resume, held)
	if err != nil {
		// NOTHING UNWOUND WITHOUT THE HOST-WIDE SHARE (#1051): a List would read a record whose
		// jail the unwind had removed as an interrupted launch and clean it up beside the unwind.
		// The jail stays, its fork never released, for a later Destroy.
		if errors.Is(err, errHostShareLost) {
			p.log.Error("left a restored fork, never released, running in its jail: its lease's host-wide share "+
				"could not be taken back, and nothing of it is removed without that; a Destroy of it ends it",
				"runner", spec.Name, "error", err)

			return nil, err
		}

		failed := buildFailure(ctx, spec, err)
		unwound := p.unwind(ctx, j, spec, res, err)

		// ONLY IF THE GUEST IS PROVED GONE: a guest the unwind could not stop keeps
		// its rules, and the Destroy that does prove it removes them.
		if unwound == nil {
			p.detachEgress(ctx, spec.Name)
			p.forgetEgress(spec.Name)
		}

		return nil, errors.Join(failed, unwound)
	}

	p.log.Info("launched a microVM", "runner", spec.Name, "vcpu", spec.VCPU,
		"memory", spec.Memory, "image", spec.Image, "trust", spec.Trust,
		"took", time.Since(started).Round(time.Millisecond),
		"lock_wait", lockWait.Round(time.Millisecond), "clone", clone.Round(time.Millisecond),
		"grow", grow.Round(time.Millisecond), "boot", time.Since(bootStarted).Round(time.Millisecond))

	return inst, nil
}

// launch does the work Launch unwinds on failure.
func (p *Provider) launch(
	ctx context.Context, j jail, spec provider.Spec, device, kernel string, res resources, snapshot string,
	want provider.SnapshotEvidence, resume *resumeSource, held *leaseLock,
) (*Instance, error) {
	// EVERY CACHE SLOT ON A GOLDEN AND ON EVERY FORK OF ONE: a golden build declares
	// them all as empty placeholders, since a fork's cache attaches through slots the
	// golden's devices already have, and a restored VMM reopens each by the path the
	// state file names (ADR-017's unused drive slot).
	slotted := everySlot(spec) || snapshot != "" || resume != nil

	// A RESUME'S CHECKOUT IS IN SLOT 0 BEFORE ITS VMM STARTS, where its state names it. A
	// RESTORE'S SLOTS ARE THE GOLDEN'S EMPTY PLACEHOLDERS, whatever volumes a runner's fork is
	// given: its restore attaches them once the guest runs.
	volumes := spec.Volumes
	if snapshot != "" {
		volumes = nil
	}

	var checkout string

	if resume != nil {
		var err error
		if checkout, err = p.mapResumedCheckout(ctx, j, &res, resume.rec.Volume); err != nil {
			return nil, err
		}

		volumes = []provider.VolumeMount{{Device: checkout}}
	}

	if err := p.build(j, device, kernel, res, volumes, slotted); err != nil {
		return nil, err
	}

	// THE SIZE BILLET ASKED FOR, where the guest cannot rewrite it: what a capture of
	// this microVM is bounded by, and what a restore from it must ask for again.
	var from *restoredFrom

	switch {
	case snapshot != "":
		from = &restoredFrom{Snapshot: snapshot, Builder: want.Builder}
	case resume != nil:
		from = resume.rec.RestoredFrom
	}

	if err := p.writeShape(j, spec, device, from); err != nil {
		return nil, err
	}

	// AFTER build, WHICH CHOWNS THE CHROOT, for the reason the kernel is placed
	// after it: a link is the published file itself, and must never be chowned.
	if snapshot != "" {
		if err := p.placeSnapshot(j, snapshot, kernel, spec, want); err != nil {
			return nil, err
		}
	}

	// A RESUME'S STATE AND MEMORY, decrypted into a scratch of its own mounted in its jail.
	if resume != nil {
		if err := p.placeResume(ctx, j, &res, resume); err != nil {
			return nil, err
		}
	}

	// A WORKSPACE IS ON NO BRIDGE: its tap is in a namespace of its own, which is made,
	// with its list and its rules, before its VMM starts in it (makeWorkspaceNetwork). NOR
	// IS A RUNNER'S FORK (#939), which its record says the same way.
	netns := ""

	if res.Workspace != nil {
		// HELD FROM THE MOMENT IT EXISTS, then kept for the guest's DHCP and its dials. A
		// launch that fails, at any step after the namespace was made, leaves it held for
		// its unwind, which deletes the veth while the namespace is still this process's
		// and only then lets it go (as Destroy does).
		w, err := p.makeWorkspaceNetwork(ctx, j, spec, res)
		if w != nil {
			p.workspaces.put(spec.Name, w)
		}

		if err != nil {
			return nil, err
		}

		netns = w.ns.Path()

		start := func(ctx context.Context, j jail, spec provider.Spec, res resources, netns string,
		) (*Instance, error) {
			return p.startAndRestore(ctx, j, spec, res, netns, held)
		}
		if resume != nil {
			start = func(ctx context.Context, j jail, spec provider.Spec, res resources, netns string,
			) (*Instance, error) {
				return p.startAndResume(ctx, j, spec, res, netns, resume, checkout)
			}
		}

		inst, err := start(ctx, j, spec, res, netns)
		if err != nil {
			return nil, err
		}

		// DIALLED ONLY NOW, its guest running behind every rule (workspaceNet.ready).
		w.ready.Store(true)

		return inst, nil
	}

	// THE TAP FIRST, DOWN AND ON NO BRIDGE, THEN ITS RULES, THEN THE BRIDGE (#1308): a name
	// another's live device holds is refused before any rule goes on it, nothing reaches
	// the guest's interface before its rules are in force, and a failure in between
	// leaves a device the unwind deletes on its alias's proof.
	if err := p.createTap(ctx, res.Tap, res.UID, j.id); err != nil {
		return nil, err
	}

	if err := p.attachEgress(ctx, spec, res.Tap); err != nil {
		return nil, err
	}

	// ITS BRIDGE'S WAY OUT BEFORE IT IS ON THE BRIDGE (GHSA-7m25), said and never refusing it.
	p.keepBridgeExit(ctx)

	if err := p.plugTap(ctx, res.Tap, p.bridgeFor(spec.Trust)); err != nil {
		return nil, err
	}

	if snapshot != "" {
		return p.startAndRestore(ctx, j, spec, res, netns, held)
	}

	if err := p.startVMM(ctx, j, res, netns); err != nil {
		return nil, err
	}

	api, err := p.awaitAPI(ctx, j, res)
	if err != nil {
		return nil, err
	}

	if err := p.configure(ctx, api, spec, res.Tap, res.BrowserBuild); err != nil {
		return nil, err
	}

	if err := api.put(ctx, "/actions", map[string]string{"action_type": "InstanceStart"}); err != nil {
		return nil, fmt.Errorf("firecracker: start the guest for %s: %w", spec.Name, err)
	}

	// THE CONFIRMATION, and the reason this function exists in this shape. A VMM
	// that accepted every configuration call can still fail to start the guest, and
	// nothing before this line would have noticed.
	info, err := api.info(ctx)
	if err != nil {
		return nil, fmt.Errorf("firecracker: %s did not report its state after being started: %w",
			spec.Name, err)
	}

	if info.State != stateRunning {
		return nil, fmt.Errorf("firecracker: %s was started and reports state %s rather than %s",
			spec.Name, bounded(info.State), stateRunning)
	}

	// AND THAT IT IS THE RIGHT ONE. The socket lives at a path derived from the
	// name, so a stale socket left by an earlier VM with the same name would answer
	// happily — and billet would report a launch for a guest running somebody
	// else's job.
	if info.ID != spec.Name {
		return nil, fmt.Errorf("firecracker: the vmm answering for %s calls itself %s, so that "+
			"socket belongs to a different microVM", spec.Name, bounded(info.ID))
	}

	return &Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

// growRootFilesystem expands the unmounted ext4 filesystem to its mapped device.
//
// NOT WHEN IT ALREADY FILLS IT. A clone the size of its golden has nothing to grow,
// and resize2fs still reads the filesystem's metadata over Ceph to find that out:
// on the reference node on 2026-11-28, 14 of 18 running root clones were their
// golden's 105 GiB, and the grow step took a mean of 2.4 to 3.5 s a launch across
// 1,720 launches a day (#711). The superblock answers in one read. Could not tell
// grows as before.
func (p *Provider) growRootFilesystem(ctx context.Context, name, device string) error {
	if fills, err := p.rootFills(device); err == nil && fills {
		return nil
	}

	if _, err := p.run(ctx, resize2fsBinary, []string{device}); err != nil {
		return &deviceFailed{fmt.Errorf("firecracker: grow the root filesystem of %s on %s before boot: %w",
			name, device, err)}
	}

	return nil
}

// resize2fsBinary comes from e2fsprogs, installed by the host role and checked by
// the Firecracker preflight before this provider is allowed to launch work.
const resize2fsBinary = "resize2fs"

// MinBrowserMemory is the least memory a browser golden's guest is built with (#2156): its engine
// holds back 512 MiB for the rest of the guest and 256 MiB for itself, and its launches need 256 MiB
// at least, within what the guest's kernel leaves of it.
const MinBrowserMemory = 1536 * config.MiB

// checkSpec refuses a spec that would produce a microVM which cannot run the job.
func checkSpec(spec provider.Spec) error {
	if spec.Name == "" {
		return errors.New("firecracker: a spec needs a name")
	}

	if _, ours := provider.LeaseOf(spec.Name); !ours {
		// THE NAME IS THE JAIL ID AND THE CLONE NAME, so it is not decoration here
		// the way it is for a container that also carries a label. Everything this
		// backend can find again — the chroot, the socket, the root disk, the tap —
		// is derived from it, and a name that does not encode a lease produces
		// compute that reconciliation cannot attribute to anything.
		return fmt.Errorf("firecracker: %s does not name a lease, and this backend derives a "+
			"jail id, a root disk and a network device from it", bounded(spec.Name))
	}

	if spec.Image == "" {
		return fmt.Errorf("firecracker: %s has no image; this backend reads the tier's image as "+
			"a golden image in the ceph image pool, written image@snapshot", spec.Name)
	}

	// A WORKSPACE IS ITS OWN KIND, never a job carrying one (provider.CheckJobOnly's
	// rule), and only a restore makes one (checkWorkspace).
	if spec.Workload != provider.WorkloadWorkspace && spec.Workload != provider.WorkloadBrowser &&
		spec.Workspace != nil {
		return fmt.Errorf("firecracker: %s carries a workspace but asks to run a %s", spec.Name, spec.Workload)
	}

	if spec.Forked && spec.Workload != provider.WorkloadJob {
		return fmt.Errorf("firecracker: %s asks for a runner's fork but runs a %s", spec.Name, spec.Workload)
	}

	if spec.Workload != provider.WorkloadBrowser && spec.Browser != nil {
		return fmt.Errorf("firecracker: %s carries a browser session but asks to run a %s", spec.Name,
			spec.Workload)
	}

	if spec.GoldenBrowser && spec.Workload != provider.WorkloadGoldenBuild {
		return fmt.Errorf("firecracker: %s says it builds a browser golden but asks to run a %s", spec.Name,
			spec.Workload)
	}

	// A BROWSER GOLDEN'S GUEST HOLDS ITS LAUNCHES' LIMITS (#2156): its engine bounds them within
	// the guest's memory, the rest of the guest's and the engine's own held back, and refuses to
	// serve where they would be less than a launch's floor, which a guest below this would be.
	if spec.GoldenBrowser && spec.Memory < MinBrowserMemory {
		return fmt.Errorf("firecracker: %s builds a browser golden of %s, less than the %s a browser guest needs",
			spec.Name, spec.Memory, MinBrowserMemory)
	}

	switch spec.Workload {
	case provider.WorkloadJob:
		if err := checkJob(spec); err != nil {
			return err
		}
	case provider.WorkloadWorkspace:
		if err := checkWorkspaceWorkload(spec); err != nil {
			return err
		}
	case provider.WorkloadGoldenBuild:
		if err := checkGoldenBuild(spec); err != nil {
			return err
		}
	case provider.WorkloadBrowser:
		if err := provider.CheckBrowser(spec); err != nil {
			return fmt.Errorf("firecracker: %w", err)
		}
	default:
		return fmt.Errorf("firecracker: %s asks to run a %s, which this backend does not know", spec.Name,
			spec.Workload)
	}

	// AND THE WHOLE PAYLOAD FITS IN THE SERVICE THAT HAS TO HOLD IT, checked here
	// rather than discovered at the end of a launch.
	//
	// Without this a command large enough to overflow the data store passes every
	// check, and billet then claims a jail, a uid, a tap and a cloned disk, starts a
	// VMM, and fails on the PUT that fills the metadata. It unwinds correctly — but a
	// tier configured that way pays for a full launch on every job to reach the same
	// refusal, and the refusal names an HTTP request rather than the tier.
	// A BROWSER GOLDEN'S BUILD IS BOUNDED WITH THE DIGEST IT MAY BE GIVEN.
	var bound *browserBuildRecord
	if spec.GoldenBrowser {
		bound = &browserBuildRecord{Chrome: strings.Repeat("0", 64)}
	}

	payload, err := metadata(spec, bound)
	if err != nil {
		return err
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("firecracker: encode the metadata for %s: %w", spec.Name, err)
	}

	if len(encoded) > mmdsSizeLimit {
		return fmt.Errorf("firecracker: %s needs %d bytes of metadata and the service holds "+
			"%d, so the guest could never be told what to run", spec.Name, len(encoded),
			mmdsSizeLimit)
	}

	// AND EVERY ARGUMENT IS SOMETHING THAT CAN ARRIVE UNCHANGED, because the one
	// promise this path makes about a command is that the guest runs the argv it was
	// given. The command travels as JSON, and `json.Marshal` does not fail on a Go
	// string holding invalid UTF-8 — it substitutes U+FFFD and returns success. So a
	// byte billet cannot carry would otherwise be REWRITTEN in flight and the guest
	// would run a subtly different command, silently, with nothing anywhere saying so.
	//
	// A NUL cannot be in an argv at all: execve's arguments are NUL-terminated, so an
	// argument containing one is a request the kernel has no way to honour.
	//
	// Refusing is the whole point. Neither of these is a command somebody meant to
	// write, and a launch that stops here names the tier that has to be fixed.
	for i, arg := range spec.Command {
		if !utf8.ValidString(arg) {
			return fmt.Errorf("firecracker: %s has argument %d with bytes that are not valid "+
				"UTF-8, and they cannot reach the guest unchanged", spec.Name, i)
		}

		if strings.ContainsRune(arg, 0) {
			return fmt.Errorf("firecracker: %s has argument %d containing a NUL, which no "+
				"argv can carry", spec.Name, i)
		}
	}

	if spec.VCPU <= 0 {
		return fmt.Errorf("firecracker: %s asks for %d vCPU", spec.Name, spec.VCPU)
	}

	if spec.Memory <= 0 {
		return fmt.Errorf("firecracker: %s asks for %s of memory", spec.Name, spec.Memory)
	}

	if spec.Disk < 0 {
		return fmt.Errorf("firecracker: %s asks for a negative root disk capacity of %s",
			spec.Name, spec.Disk)
	}

	if len(spec.Volumes) > provider.MaxVolumes {
		return fmt.Errorf("firecracker: %s asks for %d cache volumes; at most %d drive slots are "+
			"reserved per guest", spec.Name, len(spec.Volumes), provider.MaxVolumes)
	}

	for i := range spec.Volumes {
		if strings.TrimSpace(spec.Volumes[i].Device) == "" {
			return fmt.Errorf("firecracker: %s cache volume %d has no mapped device", spec.Name, i)
		}
	}

	cacheFields := 0
	for _, value := range []string{spec.CacheEndpoint, spec.CacheToken} {
		if value != "" {
			cacheFields++
		}
	}
	if cacheFields != 0 && cacheFields != 2 {
		return fmt.Errorf("firecracker: %s needs a cache endpoint and per-guest token", spec.Name)
	}
	if spec.CacheEndpoint != "" && spec.BuildKitCacheMountLimit <= 0 {
		return fmt.Errorf("firecracker: %s needs a positive BuildKit cache-mount ceiling", spec.Name)
	}
	if spec.CacheEndpoint == "" && spec.BuildKitCacheMountLimit != 0 {
		return fmt.Errorf("firecracker: %s has a BuildKit cache-mount ceiling but no cache endpoint",
			spec.Name)
	}
	proxied := spec.ActionsProxy != "" || spec.NpmProxy != ""
	if proxied != (spec.ActionsCAPEM != "") {
		return fmt.Errorf("firecracker: %s needs an interception proxy and interception CA together",
			spec.Name)
	}
	if proxied && spec.CacheEndpoint == "" {
		return fmt.Errorf("firecracker: %s has an interception proxy but no cache session", spec.Name)
	}
	if len(spec.GuestCaches) > 0 && spec.CacheEndpoint == "" {
		return fmt.Errorf("firecracker: %s has guest build caches but no cache session", spec.Name)
	}
	if spec.GuestMonitor && spec.CacheEndpoint == "" {
		return fmt.Errorf("firecracker: %s asks for the guest's monitor but has no cache session "+
			"for it to report to", spec.Name)
	}
	for i, cache := range spec.GuestCaches {
		if !cache.Valid() || slices.Contains(spec.GuestCaches[:i], cache) {
			return fmt.Errorf("firecracker: %s names guest build cache %q, which is unknown or "+
				"repeated", spec.Name, cache)
		}
	}
	for _, value := range []string{spec.ActionsProxy, spec.NpmProxy, spec.ActionsCAPEM} {
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("firecracker: %s has Actions interception metadata containing a NUL",
				spec.Name)
		}
	}
	if !spec.RegistryMirrors.Empty() {
		if errs := config.CheckRegistryMirrors(spec.RegistryMirrors); len(errs) > 0 {
			return fmt.Errorf("firecracker: %s has unusable registry mirrors: %w",
				spec.Name, errors.Join(errs...))
		}
	}
	if strings.ContainsRune(spec.RegistryMirrorsCA, 0) {
		return fmt.Errorf("firecracker: %s has a registry mirror authority containing a NUL", spec.Name)
	}

	return nil
}

// checkJob refuses a job that would start a microVM which never runs its runner.
func checkJob(spec provider.Spec) error {
	if spec.JITConfig == "" {
		return fmt.Errorf("firecracker: %s has no JIT config, so nothing would register", spec.Name)
	}

	// REFUSED, not defaulted, for the reason every backend refuses it: a guest that
	// boots without being told what to run is a microVM that starts, reports
	// success, and never registers a runner, while the job sits queued until GitHub
	// gives up on it.
	if len(spec.Command) == 0 {
		return fmt.Errorf("firecracker: %s has no command, so the guest would boot without ever "+
			"starting a runner and the job would stay queued", spec.Name)
	}

	// AND THE FIRST ARGUMENT NAMES SOMETHING. An empty argv[0] passes every check
	// above — it is a non-empty command, valid UTF-8, no NUL — and then costs a jail,
	// a uid, a tap and a cloned disk before the guest fails to exec it. Refusing here
	// spends nothing, and says which tier to fix instead of leaving a launch that
	// failed inside a machine nobody can see into.
	if spec.Command[0] == "" {
		return fmt.Errorf("firecracker: %s has an empty program in its command, so there is "+
			"nothing for the guest to exec", spec.Name)
	}

	return nil
}

// checkWorkspaceWorkload refuses a workspace's spec that is not one: one naming no
// workspace, or one carrying a runner registration, which a workspace's VMM never has
// (provider.WorkloadWorkspace).
func checkWorkspaceWorkload(spec provider.Spec) error {
	if spec.Workspace == nil {
		return fmt.Errorf("firecracker: %s asks to run a workspace and names none", spec.Name)
	}

	if spec.JITConfig != "" {
		return fmt.Errorf("firecracker: %s is a workspace and carries a runner registration, which a "+
			"workspace's VMM never has", spec.Name)
	}

	// A CHECKOUT IS ATTACHED ONLY BY LaunchWorkspace, after the restore, into a slot the
	// golden left empty: a restore asked to take one would run the workspace without it.
	if spec.Workspace.Volume != "" {
		return fmt.Errorf("firecracker: %s is a workspace with a volume, which only LaunchWorkspace attaches, "+
			"after the restore", spec.Name)
	}

	return nil
}

// browserBuildOf is what a browser golden's build records of its generation (#1109): the digest
// of Chrome's directory its completion said, none where it said none or the image is no
// generation billet published, and an error where the record could not be read.
func (p *Provider) browserBuildOf(ctx context.Context, spec provider.Spec) (browserBuildRecord, error) {
	goldens, err := p.goldens()
	if err != nil {
		return browserBuildRecord{}, err
	}

	digest, recorded, err := goldens.GenerationChrome(ctx, spec.Image)
	if err != nil {
		return browserBuildRecord{}, fmt.Errorf("firecracker: %s is a browser golden's build, and what its "+
			"generation's completion said of Chrome's directory could not be read: %w", spec.Name, err)
	}

	if !recorded {
		p.log.Info("a browser golden's generation records no digest of Chrome's directory, so its build "+
			"compares none and its golden reads unverified", "builder", spec.Name, "image", spec.Image)

		return browserBuildRecord{Generation: spec.Image}, nil
	}

	return browserBuildRecord{Generation: spec.Image, Chrome: digest}, nil
}

// checkGoldenBuild refuses a golden build that would carry anything per-lease into
// the golden.
//
// EVERY FORK RESUMES HOLDING WHAT THE GOLDEN HELD (ADR-017: the golden holds no
// credential, key or token of any kind), so a registration, a cache session and its
// bearer, an interception authority, a registry mirror's authority or a terminal
// would be handed to every workspace and job restored from it. The guest's agent
// holds before it reads any of them, and a fork reads its own after it is released;
// these refusals make sure there is nothing of the builder's to read. Only trusted
// work may be captured, because a fork runs whatever the golden's guest became.
func checkGoldenBuild(spec provider.Spec) error {
	refuse := func(what string) error {
		return fmt.Errorf("firecracker: %s is a golden build and carries %s, which every fork of the "+
			"golden would resume holding", spec.Name, what)
	}

	switch {
	case spec.Trust != provider.TrustTrusted:
		return fmt.Errorf("firecracker: %s is a golden build of %s work, and only trusted work is "+
			"captured, because every fork runs what its guest became", spec.Name, spec.Trust)
	case spec.JITConfig != "":
		return refuse("a runner registration")
	case len(spec.Command) != 0:
		return fmt.Errorf("firecracker: %s is a golden build with a command, and its guest holds for "+
			"capture before it runs anything; a fork runs its own", spec.Name)
	case spec.CacheEndpoint != "" || spec.CacheToken != "":
		return refuse("a cache session")
	case len(spec.Volumes) != 0:
		return refuse("cache volumes")
	case spec.ActionsProxy != "" || spec.NpmProxy != "" || spec.ActionsCAPEM != "":
		return refuse("an interception proxy")
	case !spec.RegistryMirrors.Empty() || spec.RegistryMirrorsCA != "":
		return refuse("registry mirrors")
	case len(spec.GuestCaches) != 0 || spec.GuestMonitor:
		return refuse("guest caches or a monitor")
	case spec.GuestAttach || spec.GuestHold != "":
		return refuse("a terminal")
	case spec.Egress != nil && spec.Application == nil:
		return refuse("a network policy")
	case spec.GoldenBrowser && spec.Application != nil:
		return fmt.Errorf("firecracker: %s is a golden build of a browser golden and an application's, and a "+
			"build is one or the other", spec.Name)
	case spec.Application != nil && spec.Application.BuildTimeout < time.Second:
		return fmt.Errorf("firecracker: %s is an application's golden build naming no build.timeout", spec.Name)
	case spec.Application != nil && !spec.Egress.Listed():
		// AN APPLICATION'S BUILD RUNS ITS REPOSITORY'S CODE, so only on a listed network
		// (#518): its tap's rules leave nothing in the guest, whose resolver is the host's on
		// every tap, and a fork runs on a network of its own.
		return fmt.Errorf("firecracker: %s is an application's golden build, and runs only on a listed network: "+
			"its build.egress and GitHub's runner endpoints", spec.Name)
	case spec.CompletionRoot:
		return refuse("a completion root")
	}

	return nil
}

// jailFor is the chroot this instance name maps to.
func (p *Provider) jailFor(name string) jail {
	return jail{base: p.cfg.ChrootBase, execName: p.execName, id: name}
}

// jailOf is where an existing microVM's jail is, wherever a jailer put it: one started by
// an earlier Firecracker binary is under that binary's directory, which jailFor does not
// name. One found is this deployment's by its owner's marker, or refused; one found
// nowhere is jailFor's, whose reads then find nothing and refuse.
func (p *Provider) jailOf(name string) (jail, error) {
	j, found, err := p.findJail(name)
	if err != nil {
		return jail{}, err
	}

	if !found {
		return p.jailFor(name), nil
	}

	owner, err := ownerOf(j)
	if err != nil {
		return jail{}, fmt.Errorf("firecracker: read which deployment owns %s: %w", j.dir(), err)
	}

	if owner != p.owner {
		return jail{}, fmt.Errorf("firecracker: %s is another deployment's", j.dir())
	}

	return j, nil
}

// configure places every resource the guest needs, while it is still stopped.
//
// THE ORDER IS NOT ARBITRARY. The metadata service has to be configured against a
// network interface that already exists, and the credential has to be in it before
// the guest can ask — which is the whole reason this backend drives the API instead
// of handing firecracker a config file, since a config file starts the machine as
// it is read.
func (p *Provider) configure(
	ctx context.Context, api *vmmAPI, spec provider.Spec, tap string, browser *browserBuildRecord,
) error {
	memMiB := int64(spec.Memory) / int64(config.MiB)
	if memMiB <= 0 {
		return fmt.Errorf("firecracker: %s asks for %s of memory, which is less than the 1MiB "+
			"the vmm counts in", spec.Name, spec.Memory)
	}

	mac, err := guestMAC(tap)
	if err != nil {
		return err
	}

	md, err := metadata(spec, browser)
	if err != nil {
		return err
	}

	steps := []struct {
		path string
		body any
	}{
		{"/machine-config", map[string]any{
			"vcpu_count":   spec.VCPU,
			"mem_size_mib": memMiB,
			// SMT OFF. A vCPU billet charged a lease for is a core's worth of
			// capacity, and handing a guest two hyperthreads of one core while the
			// ledger recorded two vCPU would over-commit the machine by exactly the
			// amount nobody can see.
			"smt": false,
		}},
		{"/boot-source", map[string]any{
			"kernel_image_path": "/" + guestKernel,
			"boot_args":         p.bootArgs(),
		}},
		{"/drives/rootfs", map[string]any{
			"drive_id":       "rootfs",
			"path_on_host":   "/" + guestRootDisk,
			"is_root_device": true,
			"is_read_only":   false,
		}},
		{"/network-interfaces/" + guestInterface, map[string]any{
			"iface_id":      guestInterface,
			"host_dev_name": tap,
			// SET, NOT OMITTED, and that is load-bearing. With no guest_mac the
			// guest kernel picks a RANDOM MAC, which the guest image's persistent
			// MAC policy then rewrites deterministically from its baked
			// /etc/machine-id -- identical in every clone -- so every guest
			// converges on ONE MAC, one DHCP client id, and one bridge address.
			// Two live guests then share an IP on the guest bridge, and return traffic for
			// a sustained download flaps between their taps until the transfer
			// stalls; a small request-response call re-teaches the bridge in time
			// and survives, which is exactly why small calls worked and large ones
			// hung. A stable per-guest MAC gives each a distinct DHCP identity.
			"guest_mac": mac,
		}},
		// V2, WHICH IS A SECURITY PROPERTY RATHER THAN A VERSION, AND V1 IS THE
		// DEFAULT. Under V1 any process in the guest reads the metadata with a bare
		// GET, so a workflow step could take the runner registration; V2 requires a
		// PUT to mint a session token first. Since the service defaults to V1,
		// naming the version here is what makes the credential safe rather than a
		// belt-and-braces restatement — the same reason billet pins IMDSv2 on the
		// instances its ec2 backend launches.
		{"/mmds/config", map[string]any{
			"version":            "V2",
			"network_interfaces": []string{guestInterface},
			"ipv4_address":       mmdsAddress,
		}},
		{"/mmds", md},
	}

	slots := driveSlots(spec)

	for slot := range slots {
		id := provider.VolumeSlotID(slot)
		steps = append(steps, struct {
			path string
			body any
		}{"/drives/" + id, map[string]any{
			"drive_id":       id,
			"path_on_host":   "/" + id,
			"is_root_device": false,
			"is_read_only":   false,
		}})
	}

	// A DEVICE ONLY WHERE THE TIER MAY BE ATTACHED TO, so every other guest has one
	// thing fewer in its VMM. Nothing listens on it until the guest serves a terminal,
	// and nothing outside the jail reaches it but this node. AND ON A GOLDEN BUILD,
	// whose hold a capture asks over it (guesthold), which every fork of the golden
	// carries for its release.
	if spec.GuestAttach || spec.Workload == provider.WorkloadGoldenBuild {
		steps = append(steps, struct {
			path string
			body any
		}{"/vsock", map[string]any{
			"guest_cid": guestVsockCID,
			"uds_path":  "/" + guestVsockSocket,
		}})
	}

	// A BALLOON ONLY WHERE THE NODE ASKS (#753), and only at a cold boot: a restore
	// takes its devices from the snapshot, and none can be added after the boot.
	if p.cfg.FreePageReporting {
		steps = append(steps, struct {
			path string
			body any
		}{"/balloon", balloon()})
	}

	for _, step := range steps {
		if err := api.put(ctx, step.path, step.body); err != nil {
			err = fmt.Errorf("firecracker: configure %s for %s: %w", step.path, spec.Name, err)

			if step.path == "/drives/rootfs" {
				return &deviceFailed{err}
			}

			return err
		}
	}

	return nil
}

// metadata is what the guest agent reads once and consumes.
//
// THE CREDENTIAL LIVES HERE AND NOWHERE ELSE. It is not in argv, where every
// process on the host could read it out of /proc — the mistake the container
// backend documents at length — and it is not on a disk, where it would survive
// the read and outlive the job. The metadata service holds it in the VMM's memory
// and it dies with the machine.
//
// It is written BEFORE InstanceStart, so there is no window in which the guest is
// running and the answer is not there yet.
// EVERY LEAF IS A STRING, AND THAT IS A CONSTRAINT OF THE SERVICE RATHER THAN A
// STYLE. Firecracker answers a guest's plain GET in IMDS format, which can render a
// string and can list the keys of an object — and nothing else. A leaf that is an
// array, a number or a boolean is not served: the guest's request fails, and it fails
// per-key, so the rest of the tree keeps working and only the one field is missing.
//
// MEASURED, because it is the failure this cost the most time to see. `command` was
// a []string here. The guest booted, got its address, minted its session token, read
// the contract and read the registration — and then its fetch of `command` failed, so
// the agent stopped with "no command in the metadata" and the microVM ran nothing. A
// job that could not start looked exactly like a guest image that would not boot.
//
// So a command is carried as its JSON encoding, and the agent parses it back. That
// keeps the one property worth having — billet never word-splits somebody's argv —
// while staying inside what the service can actually hand over. `metadataLeaves` in
// the tests walks this tree and fails on any leaf that is not a string, so a field
// added later cannot reintroduce it.
func metadata(spec provider.Spec, browser *browserBuildRecord) (map[string]any, error) {
	// A GOLDEN BUILD IS TOLD ONLY TO HOLD (ADR-017): its agent holds for capture before
	// it reads anything per-lease, and every fork of the golden reads its own document
	// once it is released. An optional key, so not a contract change: an agent that
	// predates it finds no registration and stops, and the capture that waits for its
	// hold says so.
	if spec.Workload == provider.WorkloadGoldenBuild {
		billet := map[string]any{
			"contract":         GuestContract,
			"runner-name":      spec.Name,
			"hold-for-capture": "1",
		}

		// AN APPLICATION'S BUILD IS TOLD WHAT NAMES IT (#518), and nothing it holds: the
		// guest clones the commit, reads the declaration from it and holds its bytes to the
		// digest, so the declaration itself never rides the metadata (whose service holds
		// 51,200 bytes), and its token reaches the guest's root receiver, never this.
		if a := spec.Application; a != nil {
			billet["golden-application"] = "1"
			billet["golden-repository"] = a.Repository
			billet["golden-commit"] = a.Commit
			billet["golden-digest"] = a.Digest
			// ITS BUILD.TIMEOUT, in whole seconds rounded up, which bounds the build and its wait
			// for its token before the guest has read the declaration that says it.
			billet["golden-build-timeout"] = strconv.FormatInt(int64((a.BuildTimeout+time.Second-1)/time.Second), 10)
		}

		// A BROWSER GOLDEN'S BUILD IS TOLD IT IS ONE, and the digest of Chrome's directory its
		// generation's completion said where it said one (#1109): its guest compares it at its
		// hold, and holds unverified where it is given none.
		if spec.GoldenBrowser {
			billet["golden-browser"] = "1"

			if browser != nil && browser.Chrome != "" {
				billet["golden-chrome"] = browser.Chrome
			}
		}

		return map[string]any{
			"latest": map[string]any{
				"meta-data": map[string]any{
					"billet": billet,
				},
			},
		}, nil
	}

	// A WORKSPACE IS TOLD IT IS ONE, and nothing of a job's (ADR-017): its agent runs no
	// runner and waits for its checkout (checkoutBytesKey), which the host adds once the
	// slot holds it. An optional key, so not a contract change: an agent that predates it
	// finds no registration and stops.
	if spec.Workload == provider.WorkloadWorkspace && spec.Workspace != nil {
		// THE CHECKOUT'S PATH IS THE REPOSITORY'S, and a repository with none is refused
		// here, which the spec's check asks before anything is claimed or started.
		checkoutDir, err := workspace.CheckoutDir(spec.Workspace.Repository)
		if err != nil {
			return nil, fmt.Errorf("firecracker: %w", err)
		}

		billet := map[string]any{
			"contract":     GuestContract,
			"runner-name":  spec.Name,
			"workload":     "workspace",
			"workspace":    spec.Workspace.WorkspaceID,
			"owner":        spec.Workspace.Owner,
			"organisation": spec.Workspace.Organisation,
			"repository":   spec.Workspace.Repository,
			"checkout-dir": checkoutDir,
			// A WORKSPACE'S TERMINAL, always (#511): its owner reaches it through the edge,
			// as the owner alone may. An optional key: an image older than this reads no
			// such key and serves none, which attach answers as not offered.
			"guest-attach": "1",
			// WHAT ITS DELIVERY STAGE RECEIVES, BY KIND ALONE (#976, #1001): this document
			// is installed before the fork is proved unique, so it names no credential, and
			// each is merged once the fork is recorded proved and released. The agent
			// refuses a kind it does not receive; "[]" delivers nothing.
			"deliveries": spec.Workspace.Deliveries.KindsDocument(),
		}

		// THE AGENT'S START (#1151): the name its Remote Control session is titled, and the
		// conversation it resumes, or none for a new one. Optional keys: an image older than
		// this reads neither and starts no agent; and a guest given no name starts none.
		if spec.Workspace.Name != "" {
			billet["workspace-name"] = spec.Workspace.Name
		}

		// THE OWNER'S GITHUB ID, beside their login, from which the guest gives git their
		// identity and GitHub's noreply address (#1521). An optional key: a guest given none
		// gives git no identity, and an image older than this reads none.
		if spec.Workspace.OwnerID > 0 {
			billet["owner-id"] = strconv.FormatInt(spec.Workspace.OwnerID, 10)
		}

		// THE GOLDEN IT IS RESTORED FROM, which the guest names in what it writes of which
		// workspace it is (#518). An optional key: an image older than this writes nothing of
		// it, and a resume, which restores its own suspension, names none.
		if spec.Workspace.GoldenID != "" {
			billet["golden"] = spec.Workspace.GoldenID
		}

		if spec.Workspace.AgentConversation != "" {
			billet["agent-conversation"] = spec.Workspace.AgentConversation

			if spec.Workspace.AgentResume {
				billet["agent-resume"] = "1"
			}
		}

		// WHAT A SCHEDULED RUN'S AGENT IS ASKED (#1321), only where it begins its
		// conversation. Optional keys: a golden older than this reads neither and would start
		// its agent asked nothing, which refuseUntakenTask refuses before the fork is
		// released, by the revision its proof says.
		if spec.Workspace.AgentPrompt != "" && spec.Workspace.AgentConversation != "" && !spec.Workspace.AgentResume {
			billet["agent-prompt"] = spec.Workspace.AgentPrompt

			if spec.Workspace.AgentPermissionMode != "" {
				billet["agent-permission-mode"] = spec.Workspace.AgentPermissionMode
			}
		}

		// A HOME COMES, BY ITS KIND ALONE (#513): its key reaches the guest only by its
		// receiver, once the fork is proved unique, and this tells the guest's agent to
		// start the coding agent only once that home is mounted. An optional key: an image
		// older than this never receives a home either, which its node refuses the start of.
		if h := spec.Workspace.Deliveries.Home; h != nil {
			billet[homeMetadataKey] = h.Kind

			// THE DIRECTORIES THE HOME PERSISTS (#1339), beside it and only with it, encoded as
			// one string as registry-mirrors is: the guest's start links each from the account's
			// ~ into the home. An optional key: a golden older than this reads none, and its
			// launch says so (HomePersistUnsupported).
			if len(spec.Workspace.HomePersist) > 0 {
				persist, err := json.Marshal(spec.Workspace.HomePersist)
				if err != nil {
					return nil, fmt.Errorf("firecracker: encode the persisted directories of %s: %w", spec.Name, err)
				}

				billet[homePersistMetadataKey] = string(persist)
			}
		}

		// EACH PREVIEW'S URL (#511), which the guest writes where its application can read
		// it. An optional key, encoded as one string as registry-mirrors is: an image
		// older than this reads no such key, and its application is told nothing.
		if len(spec.Workspace.PreviewURLs) > 0 {
			previews, err := json.Marshal(spec.Workspace.PreviewURLs)
			if err != nil {
				return nil, fmt.Errorf("firecracker: encode the preview URLs of %s: %w", spec.Name, err)
			}

			billet["previews"] = string(previews)
		}

		return map[string]any{"latest": map[string]any{"meta-data": map[string]any{"billet": billet}}}, nil
	}

	// A BROWSER SESSION IS TOLD IT IS ONE, and nothing of a job's or a workspace's
	// (#1022): its agent runs no runner, takes no checkout and serves no terminal, and
	// starts its browser engine, which itself starts no Chrome until the fork's hold made
	// it unique. Optional keys, so not a contract change: an agent that predates them
	// finds no registration and stops, which the node's start of the engine answers as
	// nothing listening.
	if spec.Workload == provider.WorkloadBrowser && spec.Browser != nil {
		return map[string]any{"latest": map[string]any{"meta-data": map[string]any{"billet": map[string]any{
			"contract":      GuestContract,
			"runner-name":   spec.Name,
			"workload":      "browser",
			"session":       spec.Browser.SessionID,
			"guest-browser": "1",
		}}}}, nil
	}

	command, err := json.Marshal(spec.Command)
	if err != nil {
		return nil, fmt.Errorf("firecracker: encode command for %s: %w", spec.Name, err)
	}

	billet := map[string]any{
		"contract":    GuestContract,
		"runner-name": spec.Name,
		"jit-config":  spec.JITConfig,
		"command":     string(command),
	}
	result := map[string]any{
		"latest": map[string]any{
			"meta-data": map[string]any{
				"billet": billet,
			},
		},
	}
	if spec.CacheEndpoint != "" {
		billet["cache-endpoint"] = spec.CacheEndpoint
		billet["cache-token"] = spec.CacheToken
		billet["buildkit-cache-mount-limit-bytes"] =
			strconv.FormatInt(int64(spec.BuildKitCacheMountLimit), 10)
	}
	if len(spec.GuestCaches) > 0 {
		names := make([]string, len(spec.GuestCaches))
		for i, cache := range spec.GuestCaches {
			names[i] = string(cache)
		}
		billet["guest-caches"] = strings.Join(names, ",")
	}
	// AN OPTIONAL KEY, so not a contract change: an agent that predates it reads
	// no such key and starts no monitor.
	if spec.GuestMonitor {
		billet["guest-monitor"] = "1"
	}
	// AND THE SAME FOR THE TERMINAL: an image older than this reads no such key.
	if spec.GuestAttach {
		billet["guest-attach"] = "1"
		if spec.GuestHold != "" {
			billet["guest-attach-hold"] = spec.GuestHold
		}
		// AND WHERE THE TRIGGERING USER REACHES IT (#744), optional keys too: an image
		// older than this prints the operator's way in alone.
		if ssh := spec.GuestSSH; ssh != nil {
			billet["guest-attach-ssh-host"] = ssh.Host
			billet["guest-attach-ssh-port"] = strconv.Itoa(ssh.Port)
			billet["guest-attach-ssh-host-key"] = ssh.HostKey
		}
	}
	if spec.ActionsProxy != "" {
		billet["actions-proxy"] = spec.ActionsProxy
	}
	// AN OPTIONAL KEY, so not a contract change: an agent that predates it reads
	// no such key and leaves npm going to the registry, which is what a node
	// that does not name it means.
	if spec.NpmProxy != "" {
		billet["npm-proxy"] = spec.NpmProxy
	}
	if spec.ActionsCAPEM != "" {
		billet["actions-ca-pem"] = spec.ActionsCAPEM
	}
	if !spec.RegistryMirrors.Empty() {
		mirrors, err := json.Marshal(spec.RegistryMirrors)
		if err != nil {
			return nil, fmt.Errorf("firecracker: encode registry mirrors for %s: %w", spec.Name, err)
		}
		billet["registry-mirrors"] = string(mirrors)
		// AN OPTIONAL KEY, so not a contract change: an agent that predates it
		// reads no such key, cannot verify a mirror this authority signed, and
		// pulls from the registry instead (measured, Docker 29.9 and BuildKit,
		// 2026-11-04: both go on to the upstream on the failed handshake).
		if spec.RegistryMirrorsCA != "" {
			billet["registry-mirrors-ca-pem"] = spec.RegistryMirrorsCA
		}
	}

	return result, nil
}

// GuestContract is the version of this layout the guest agent must understand.
//
// THE AGENT LIVES IN THE IMAGE, NOT IN THIS BINARY, AND THAT IS THE PROBLEM IT
// SOLVES. A guest image is published once and booted for months; billet is upgraded
// independently. So the two can drift, and the drift is silent in the worst
// direction: a billet that renamed a key here would hand an older agent metadata it
// does not recognise, and the guest would boot, find nothing it could use, and
// register no runner — a microVM that starts perfectly and runs nothing, which is
// the failure this whole backend is built to make impossible.
//
// billet cannot inspect an image to find out what it understands. What it CAN do is
// say what it is speaking, so the guest can refuse loudly instead of half-working.
// The agent compares this against what it was built for and stops with a message
// naming both if they differ.
//
// BUMP IT WHEN THE SHAPE OR REQUIRED EXECUTION SURFACE CHANGES — a renamed key, a
// new required field, a different encoding, a new host-selected command or a
// required workflow tool — and republish the image in the same change. Adding an
// OPTIONAL key that an older agent can ignore is not a contract change.
//
// Republishing is safe precisely because generations are immutable: a job holding a
// clone of the old generation keeps the agent it booted with, and clone v2 lets the
// old generation be removed once nothing holds it.
const GuestContract = "10"

// mmdsSizeLimit is how much the metadata service will hold.
//
// MEASURED FROM THE BINARY, not assumed: `firecracker --help` documents
// `--http-api-max-payload-size` as `[default: "51200"]` and `--mmds-size-limit` as
// taking that same default when it is not given. billet passes NEITHER flag, so both
// are in force at 51200 bytes — which is why this is a constant here rather than
// something read from the configuration.
//
// It bounds a runner registration plus a tier's command, and a JIT registration is
// hundreds of bytes, so nothing ordinary comes close. It exists for the case that is
// not ordinary, where the alternative is a launch that spends everything and then
// fails on an HTTP request.
const mmdsSizeLimit = 51200

// bootArgs is the guest kernel command line on a host of goarch, which is the guest's
// machine too.
//
// `console=` IS ABSENT ON PURPOSE. A serial console costs boot time on every job,
// and under --daemonize the VMM's stdout is /dev/null, so it would be written
// nowhere — measured: the guest's output does not reach the VMM's own log file,
// which carries VMM-level lines only.
//
// `pci=off` and the i8042 options are Firecracker's own documented arguments for a
// machine with no PCI bus and no keyboard controller; without them the guest spends
// its first seconds probing hardware that is not there. An arm64 kernel has no i8042
// driver to tell, so only x86 is given them.
func bootArgs(goarch string) string {
	if goarch == "arm64" {
		return "reboot=k panic=1 pci=off root=/dev/vda rw"
	}

	return "reboot=k panic=1 pci=off i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd " +
		"root=/dev/vda rw"
}

// bootArgs is the command line this provider boots its guests with: the
// machine's, and kvm-clock for a golden on x86. An arm64 guest keeps time on the
// architected timer, which has no kvm-clock to choose.
func (p *Provider) bootArgs() string {
	args := bootArgs(p.goarch)
	if p.kvmClock && p.goarch != "arm64" {
		args += " clocksource=kvm-clock"
	}

	return args
}

// guestInterface is the one network device a guest gets.
const guestInterface = "eth0"

// guestMAC derives a stable, locally-administered unicast MAC from the tap name
// billet already allocated for this microVM (bt-N). It is what gives each guest a
// distinct network identity; see the guest_mac comment in the network-interfaces
// config for why the alternative -- letting the kernel pick, then the image's
// persistent-MAC policy rewrite it from a baked machine-id -- collapses every clone
// onto one address.
func guestMAC(tap string) (string, error) {
	n, err := tapIndex(tap)
	if err != nil {
		return "", fmt.Errorf("firecracker: cannot derive a MAC from tap %q: %w", tap, err)
	}
	// 0x02 in the first octet marks the address locally administered and unicast. The
	// tap index is < maxTaps (4096, 12 bits) and fills the low two octets; the tap
	// claim guarantees no two live guests hold the same index, so the MAC is unique
	// among THIS host's running guests by construction.
	//
	// The uniqueness is HOST-LOCAL, and that is sufficient because billet's guest
	// bridge is host-local: each node runs its own bridge and its own DHCP server on
	// its own guest subnet, so two nodes never share an L2 and a bt-0 here cannot
	// meet a bt-0 there. A deployment that bridged one L2 across nodes would already
	// be broken -- two DHCP servers answering one subnet -- so it is out of scope
	// rather than a case this MAC must also disambiguate.
	return fmt.Sprintf("02:00:00:00:%02x:%02x", byte(n>>8), byte(n)), nil
}

// tapIndex is the index of a tap name in the CANONICAL spelling claimTap produces:
// the prefix present, the index round-tripping (so "bt-07", "bt-+7", a bare "7" and
// out-of-range are refused), and in the claimed range. Anything else is a caller bug.
func tapIndex(tap string) (int, error) {
	suffix, ok := strings.CutPrefix(tap, config.TapPrefix)
	n, err := strconv.Atoi(suffix)

	if !ok || err != nil || n < 0 || n >= maxTaps || strconv.Itoa(n) != suffix {
		return 0, fmt.Errorf("expected the canonical %s<index> with index in [0,%d)",
			config.TapPrefix, maxTaps)
	}

	return n, nil
}

// mmdsAddress is the link-local address the metadata service answers on. The same
// one every cloud uses, so a stock guest agent needs no special case.
const mmdsAddress = "169.254.169.254"

// startAndRestore starts a restore's VMM, in netns when it is a workspace's, and loads
// the snapshot placed in its jail into it.
func (p *Provider) startAndRestore(ctx context.Context, j jail, spec provider.Spec, res resources, netns string,
	held *leaseLock,
) (*Instance, error) {
	if err := p.startVMM(ctx, j, res, netns); err != nil {
		return nil, err
	}

	api, err := p.awaitAPI(ctx, j, res)
	if err != nil {
		return nil, err
	}

	inst, err := p.restoreInto(ctx, api, j, spec, res, held)
	if err != nil {
		return nil, err
	}

	// RELEASED FROM HERE ON: whatever fails now failed a fork that may run its job.
	released := func(err error) error { return errors.Join(errReleaseBegun, err) }

	// UNDER THE LEASE'S LOCK THE START HOLDS, read again rather than taken from res, and
	// only the claim's record with this restore's proof in it: a fork is recorded released
	// only as one proved unique (#938).
	recorded, err := claimedResources(j, res)
	if err != nil {
		return nil, released(err)
	}

	if !recorded.Unique.proved() {
		return nil, released(fmt.Errorf("firecracker: %s's record holds no whole proof that it is unique", j.id))
	}

	recorded.Released = true

	if err := p.writeResources(j, recorded); err != nil {
		return nil, released(err)
	}

	// A WORKSPACE'S FORK REACHES BEYOND ITS NAMESPACE ONLY NOW, proved and released
	// (#1070): its rules were put in force held, before the VMM. SO DOES A RUNNER'S (#939).
	//
	// ON A CONTEXT OF ITS OWN, bounded, as the release was (#1057): a caller that gave up
	// meanwhile would otherwise fail this, and so unwind a fork that may be running its job.
	if recorded.Workspace != nil {
		opening, cancelOpening := context.WithTimeout(context.WithoutCancel(ctx), releasedStepBound)
		err := p.openWorkspaceNetwork(opening, j.id)

		cancelOpening()

		if err != nil {
			return nil, released(err)
		}
	}

	return inst, nil
}

// releasedStepBound bounds each step a restore takes once its fork may run, on a context of
// its own.
const releasedStepBound = 30 * time.Second

// startVMM runs the jailer, which chroots, drops privileges and execs the VMM, in the
// network namespace netns names when it names one.
func (p *Provider) startVMM(ctx context.Context, j jail, res resources, netns string) error {
	if _, err := p.run(ctx, p.cfg.JailerPath, p.jailerArgs(j, res, netns)); err != nil {
		return fmt.Errorf("firecracker: start the jailer for %s: %w", j.id, err)
	}

	return nil
}

// jailerArgs is one jailer invocation.
//
// `--cgroup` IS PASSED EVEN THOUGH BILLET SETS NO LIMIT THROUGH IT, and that is the
// least obvious line here. The jailer creates a per-VM cgroup only when it is given
// at least one, and — measured — once any VM on the host has been started WITH one,
// a later VM started WITHOUT one fails outright:
// `CgroupMove("/sys/fs/cgroup/firecracker-v1.16.1") Resource busy`. So the two forms
// cannot coexist on a machine, and the choice is which one every launch uses. A
// per-VM cgroup is worth having on its own terms: it is what makes a runaway VMM
// killable as a group rather than as a pid.
//
// The value is cpu.weight at its default of 100, which changes nothing. The vCPU
// and memory a guest gets are set on the VMM itself, where the ledger's numbers
// belong; this is about the cgroup EXISTING.
//
// WithJobAccounting adds the memory and io keys the host proved it can honour;
// see Accounting.jailerAccountingArgs.
//
// netns, when set, is the workspace's network namespace the jailer joins before it
// drops privileges, so the VMM opens its tap there; empty leaves it in the host's.
func (p *Provider) jailerArgs(j jail, res resources, netns string) []string {
	args := []string{
		"--id", j.id,
		"--exec-file", p.execPath,
		"--uid", strconv.Itoa(res.UID),
		"--gid", strconv.Itoa(res.GID),
		"--chroot-base-dir", p.cfg.ChrootBase,
		"--cgroup-version", "2",
		"--cgroup", "cpu.weight=100",
	}
	if netns != "" {
		args = append(args, "--netns", netns)
	}
	args = append(args, p.accounting.jailerAccountingArgs()...)
	// A PLACEMENT IS A cpuset KEY BESIDE THE OTHERS, so the jailer enables the
	// cpuset controller along the path as it does memory and io, and every launch
	// keeps the one cgroup form a host may have.
	if res.CPUs != "" {
		args = append(args, "--cgroup", "cpuset.cpus="+res.CPUs)
	}

	return append(args,
		// A PID NAMESPACE OF ITS OWN, and the reason is a pid FILE rather than the
		// isolation — though the isolation is worth having, since a VMM that cannot
		// see a host process cannot signal one.
		//
		// The jailer's documentation says it writes `<exec-name>.pid` only when
		// this is passed. Measured against v1.16.1 it writes one either way, and
		// billet's teardown reads that file to find the process it must stop — so
		// depending on the undocumented behaviour means a future version could stop
		// writing it and billet would read "no pid file" as "nothing is running",
		// then unmap the block device of a guest in the middle of a job. Asking for
		// the documented contract costs nothing and removes that.
		//
		// It also makes the VMM its namespace's init, which ignores SIGTERM from
		// the host, so stopVMM sends SIGKILL alone.
		"--new-pid-ns",
		// DETACHED, so billet is not the VMM's parent. A node that restarts must
		// leave running jobs running — that is what restart recovery adopts — and a
		// VMM that died with its launcher would fail every build on the host every
		// time billet was upgraded.
		"--daemonize",
		"--",
		"--api-sock", "/"+filepath.Join("run", "firecracker.socket"),
		"--log-path", "/"+vmmLog,
		"--level", "Info",
	)
}

// vmmLog is the VMM's own log inside the chroot. It carries VMM-level lines only —
// the guest's console is not in it.
const vmmLog = "fc.log"

// errNotInCgroup is a VMM that answers its API while its jail's cgroup holds no process, or
// none billet could find: one billet could stop only by its pid file, which a guest that has run
// can forge (#1392), so no guest is started in it.
var errNotInCgroup = errors.New("its VMM answers and its cgroup holds no process")

// proveInCgroup proves j's VMM, answering its API, runs in j's cgroup, and publishes the record
// that it did in this boot (markCgroup): from then on a cgroup found gone in this boot is
// could-not-tell, never a reason to read the pid file. A jail without the record therefore never
// ran a guest, which is what keeps the pid-file fallback safe for it (#2260). A cgroup that cannot
// be read, holds no process, is not proved this jail's, or whose record cannot be made durable
// refuses the launch.
//
// A VMM THAT ANSWERS OUTSIDE ITS CGROUP IS STOPPED HERE, BY ITS PID FILE, before anything is
// recorded: its guest has run nothing, so the file is still the jailer's own write, and the
// unwind that follows would read an emptied cgroup as its VMM's end and release its uid to the
// next jail while it ran on.
func (p *Provider) proveInCgroup(ctx context.Context, j jail) error {
	state, err := p.cgroupStateFn(j)

	switch {
	case err != nil:
		return fmt.Errorf("firecracker: whether %s's VMM runs in its cgroup could not be told: %w", j.id, err)
	case state != cgroupPopulated:
		return errors.Join(fmt.Errorf("firecracker: %s: %w, so it is stopped by its pid file", j.id, errNotInCgroup),
			p.stopVMMByPID(context.WithoutCancel(ctx), j, false))
	}

	if err := p.markCgroup(j); err != nil {
		return fmt.Errorf("firecracker: record that %s's VMM runs in its cgroup: %w", j.id, err)
	}

	return nil
}

// awaitAPI waits for a new VMM to answer, and reports honestly when it never does.
//
// THE SOCKET EXISTING IS NOT THE VMM ANSWERING — measured, a VMM that exited during
// startup leaves its socket file behind — so this polls the API itself rather than
// stat-ing a path. What it is waiting out is the millisecond or two between the
// jailer returning and the VMM binding its socket.
func (p *Provider) awaitAPI(ctx context.Context, j jail, res resources) (*vmmAPI, error) {
	// CHECKED FOR WHOSE VMM ANSWERS FROM THE FIRST CALL, like every client of a VMM
	// (newVMMAPIAs), so the client this returns is one the launch can keep using.
	api := p.apiAs(j.socket(), res.UID)

	ctx, cancel := context.WithTimeout(ctx, p.bootWait)
	defer cancel()

	ticker := time.NewTicker(bootPoll)
	defer ticker.Stop()

	var last error

	for {
		info, err := api.info(ctx)
		if errors.Is(err, errVMMPeer) {
			return nil, err
		}

		if err == nil {
			if info.ID != j.id {
				return nil, fmt.Errorf("firecracker: the vmm at %s calls itself %s rather than "+
					"%s", j.socket(), bounded(info.ID), j.id)
			}

			// IN ITS CGROUP, AND RECORDED SO, BEFORE ANY GUEST RUNS (#2260): every launch and restore
			// asks this before it configures, starts or loads a guest.
			if err := p.proveInCgroup(ctx, j); err != nil {
				return nil, err
			}

			return api, nil
		}

		last = err

		select {
		case <-ctx.Done():
			// THE VMM'S OWN LOG, because the reason is in it and nowhere else. The
			// jailer said nothing (it exited 0), the socket may well exist, and the
			// sentence that explains the failure — a bad drive, a refused tap — was
			// written inside the jail.
			return nil, fmt.Errorf("firecracker: %s never answered its api socket: %w%s",
				j.id, last, p.vmmLogTail(j))
		case <-ticker.C:
		}
	}
}

// bootPoll is how often a starting VMM is asked whether it is up yet.
const bootPoll = 20 * time.Millisecond

// vmmLogTail reads the end of a VMM's own log, for a diagnostic.
//
// Best effort and bounded: it is another program's output on its way into an error
// string, and it is the only place the reason for a failed boot is written.
func (p *Provider) vmmLogTail(j jail) string {
	raw, err := os.ReadFile(filepath.Join(j.root(), vmmLog))
	if err != nil {
		return ""
	}

	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")

	keep := lines
	if len(keep) > vmmLogLines {
		keep = keep[len(keep)-vmmLogLines:]
	}

	return " (its log ends: " + bounded(strings.Join(keep, "; ")) + ")"
}

// vmmLogLines is how much of a failed VMM's log is quoted.
const vmmLogLines = 3

// Destroy removes a microVM and everything it owns.
//
// FOUR THINGS OUTLIVE A GUEST and none of them is collected by anything else: the
// VMM process, its jail, the tap device on the host bridge, and the root disk —
// which is a mapped kernel block device AND an image holding pool space. Stopping the
// VMM leaves the other three exactly where they were.
//
// Idempotent, because teardown runs on paths that have already failed once. Every
// step tolerates its subject being absent, and the errors are joined rather than
// returned at the first one — stopping early would leave a mapped device behind
// because a directory was already gone.
//
// CONFIRMING, and the reason is stopVMM below: nothing proceeds until the VMM is
// stopped, so a Destroy that returns nil has already established the guest is not
// executing. That is the same promise docker makes and the one EC2 cannot — so a
// success here may be read as proof, and a failure may not.
func (p *Provider) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	if err := p.destroy(ctx, id); err != nil {
		return provider.TeardownRequested, err
	}

	return provider.TeardownStopped, nil
}

func (p *Provider) destroy(ctx context.Context, id string) error {
	return p.destroyGuarded(ctx, id, nil)
}

// destroyGuarded is destroy with guard asked of the jail under the same hold of the
// lease's lock that stops its VMM, after the jail is found and proved this
// deployment's and before anything is stopped: a guard's answer stays true through the
// teardown it permits, and its error refuses it.
func (p *Provider) destroyGuarded(ctx context.Context, id string, guard func(jail) error) error {
	var by func(jail) (func(), error)
	if guard != nil {
		by = func(j jail) (func(), error) { return nil, guard(j) }
	}

	return p.destroyGuardedBy(ctx, id, by)
}

// destroyGuardedBy is destroyGuarded whose guard may answer what to do once the VMM is
// proved stopped, nil for nothing: called the moment stopVMM proves it, before anything
// the teardown removes after.
func (p *Provider) destroyGuardedBy(ctx context.Context, id string, guard func(jail) (func(), error)) error {
	if id == "" {
		return errors.New("firecracker: destroy needs a microVM id")
	}

	if _, ours := provider.LeaseOf(id); !ours {
		return fmt.Errorf("firecracker: %s does not name a lease, so it is not a microVM billet "+
			"started", bounded(id))
	}

	unlockLease, err := p.lockLease(ctx, id)
	if err != nil {
		return err
	}
	defer unlockLease()

	j, found, err := p.findJail(id)
	if err != nil {
		return err
	}

	// A REMOVAL'S EMPTY REMAINDER IS NO JAIL (#1383): gone, under the lease's lock, and the lease looked
	// for again, so a jail of it in another exec directory is found; with none, the lifecycle cleanup
	// below finishes what that removal began.
	for found {
		gone, err := j.removeIfRemainder()
		if err != nil {
			return fmt.Errorf("firecracker: remove what a removal left of %s: %w", j.dir(), err)
		}

		if !gone {
			break
		}

		if j, found, err = p.findJail(id); err != nil {
			return err
		}
	}

	authorized, err := p.authorizeLifecycle(id, j, found)
	if err != nil {
		return err
	}
	if !authorized {
		// NEITHER JAIL NOR RECORD IS NOT YET NO VMM (#1212): both are files beneath the chroot base.
		return p.vmmGoneWithJail(id)
	}

	if !found {
		// NO JAIL, BUT NOT NECESSARILY NOTHING. Claims outlive the jail they
		// named, and a root clone is addressed independently by lease id. Its rules come
		// off there, once what it held is gone (cleanupLifecycleOnly).
		err := p.cleanupLifecycleOnly(ctx, id)

		// NO JAIL IS NO VMM TO KEEP A NAMESPACE FOR: one this process still holds is let
		// go, after the veth releaseOrphaned deleted while it was held.
		p.workspaces.drop(id)

		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("firecracker: destroy %s was canceled before stopping its microVM: %w", id, err)
	}

	// NOT THIS DEPLOYMENT'S IS NOT THIS DEPLOYMENT'S TO DESTROY. Find refuses to
	// even report another billet's microVM; this is the same rule at the layer that
	// ACTS rather than the one that reports, which is where it actually protects
	// anything.
	owner, err := ownerOf(j)
	if err != nil {
		return fmt.Errorf("firecracker: read which deployment owns %s: %w", j.dir(), err)
	}

	if owner != p.owner {
		return fmt.Errorf("firecracker: %s belongs to deployment %s, not to this one",
			j.dir(), bounded(owner))
	}

	var stopped func()

	if guard != nil {
		then, err := guard(j)
		if err != nil {
			return err
		}

		stopped = then
	}

	// STOPPING COMES FIRST AND NOTHING PROCEEDS WITHOUT IT.
	//
	// Everything below destroys evidence: the jail holds the pid file, which is the
	// only handle for ever stopping this VMM, and the tap is the guest's network. A
	// teardown that removed them while the VMM was still running — or while billet
	// merely could not TELL whether it was — would leave a guest executing a job
	// that nothing can find, nothing can kill, and that List no longer reports, so
	// its capacity is handed back and sold to another job. That is the exact failure
	// this backend's inventory exists to prevent, reached through its teardown.
	if err := p.stopVMM(ctx, j, true); err != nil {
		return err
	}

	if stopped != nil {
		stopped()
	}

	res, err := resourcesOf(j)
	if err != nil {
		p.workspaces.drop(id)

		return err
	}

	var failures []error

	// A WORKSPACE'S VETH FIRST, WHILE THIS PROCESS STILL HOLDS ITS NAMESPACE: the delete is
	// then synchronous, and its alias is read from a device the kernel is not already
	// unregistering. The tap's index names it, and the index stays claimed while a device
	// under that name may be this microVM's. THEN THE NAMESPACE IS LET GO, once its VMM is
	// proved gone: what this process holds of it (its DHCP's socket, its handle) would keep
	// it alive.
	linkKeep, err := p.removeWorkspaceLink(ctx, res.Tap, j.id)
	if err != nil {
		failures = append(failures, err)
	}

	p.workspaces.drop(id)

	// THE NAME IS ONLY GIVEN BACK IF THE DEVICE ACTUALLY WENT. A device that would
	// not delete is still attached to the bridge, and nothing enumerates orphan
	// devices — so handing the name back wedges the host: the next launch draws the
	// same lowest-free name, `ip tuntap add` refuses it because the kernel already
	// has it, that launch fails and releases the name, and every launch after it
	// fails identically until an operator intervenes. Keeping the claim is what lets
	// a later teardown find this device and finish removing it.
	//
	// AND ONLY A DEVICE THE KERNEL SAYS IS BILLET'S IS DELETED (removeTap).
	keep, err := p.removeTap(ctx, res, j.id)
	if err != nil {
		failures = append(failures, err)
	}

	keep = keepEither(keep, linkKeep)

	// ITS RULES COME OFF ONCE ITS INTERFACES ARE PROVED GONE, OR NOT ITS OWN: AFTER THE VMM'S
	// PROOF, since rules taken off a guest that may still run would leave it open; AFTER ITS TAP
	// AND ITS VETH, since a device that would not go stays on its bridge, and keeps its rules
	// for the Destroy that removes it; AND UNDER THE LEASE'S LOCK, since a launch of this name
	// after it is released has rules of its own that this must not take.
	if len(failures) == 0 {
		p.detachEgress(ctx, id)
	}

	// WHAT IT HELD OF ITS STORE, unless a Destroy before this one let go of it all and could not
	// then remove the jail: that is done, and asked again of a store configured since, would be
	// done there by name.
	if res.RootDiscarded != id {
		if err := p.releaseStorage(ctx, j, id, &res); err != nil {
			failures = append(failures, err)

			return errors.Join(failures...)
		}
	}

	// PAST A FAILED TAP REMOVAL, deliberately, unlike the stop above. The VMM is
	// already gone by here, so the remaining steps are reclaiming things rather than
	// acting on live compute — and stopping at the first would leave a mapped block
	// device behind because a network device would not go.
	//
	// THE ROOT RECORD SAYS SO BEFORE THE JAIL GOES (#1494): what it held of its store is let
	// go of above, or was by a Destroy before this one.
	p.markRootReleased(id)

	// BUT NOT PAST A JAIL THAT WOULD NOT GO (#1284): it still names its uid and its tap, so
	// its claims are kept for the Destroy that removes it.
	if err := p.removeJailFn(j); err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	// THE CGROUP LAST OF WHAT THE VMM HAD, ONCE ITS JAIL IS GONE (#1392): emptied, it is the
	// stop's proof, so a teardown retried before the jail went finds it and reads the VMM
	// gone from it, never from the chroot's pid file, which the VMM could leave malformed.
	// One that will not go stops this teardown before it releases the claims itself, and the reaper
	// frees none of them while its lifecycle record stands (#1344, #1403): the lifecycle cleanup
	// that finishes it lets them go once the cgroup is removed.
	if err := p.removeCgroupFn(j); err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	// AFTER THE JAIL. Releasing a claim while the jail still names it would let
	// another launch take the uid a VMM may still be running as.
	//
	// Each release checks that the claim STILL names this jail: the jail is gone by
	// now, which is precisely the reaper's condition, so a concurrent launch may have
	// legitimately taken this uid or device name in the gap. Deleting it by name
	// alone would then free a live claim and hand a running microVM's uid to the
	// launch after it.
	if err := p.releaseResources(ctx, releasable(res, keep), j.id); err != nil {
		failures = append(failures, err)
	}

	if len(failures) > 0 {
		return errors.Join(failures...)
	}

	p.log.Info("destroyed a microVM", "runner", id)

	return p.releaseLifecycle(id)
}

// releaseStorage lets go of what a jail's microVM held of its store, its VMM proved gone: its
// workspace's checkout, its fork's view, its capture's generations and its root disk, each
// only where its record says the disk was made (#1285), and marks the disk discarded in the
// record. The first that would not go keeps the jail, which names it, for a later Destroy.
func (p *Provider) releaseStorage(ctx context.Context, j jail, id string, res *resources) error {
	// ONLY WHERE THE ROOT DISK WAS MADE (#1285), before anything of the store is let go of: a
	// node configured since with another cluster, pool or root disk would discard a clone,
	// or forget a fork's view, there, find it absent, and let the jail go while the clone
	// stays with nothing naming it. One it cannot tell keeps the jail too.
	ctx, err := p.rootStoreHolds(ctx, j.id, *res)
	if err != nil {
		return err
	}

	// A SUSPENSION'S OR A RESUME'S SCRATCH (#514), which only the VMM proved gone had open.
	if err := p.releaseScratch(ctx, j, id, *res); err != nil {
		return err
	}

	// A WORKSPACE'S CHECKOUT IS LET GO OF, never discarded: the VMM that had it open is
	// proved gone, and the volume is the workspace's until DiscardWorkspace. A mapping
	// that would not go keeps the jail, which names it, for a later Destroy to retry.
	if err := p.releaseCheckout(ctx, *res); err != nil {
		return err
	}

	// A FORK'S VIEW TOO (#1150), which only the VMM proved gone read: its clone is removed,
	// and one that would not go keeps the jail, which names it, for a later Destroy. One
	// released but not recorded holds nothing (#1403): the jail and its record go with it.
	if err := p.releaseForkView(ctx, j, res); errors.Is(err, errViewUnrecorded) {
		p.log.Warn("released a fork's view but could not record it; the teardown goes on", "runner", id,
			"error", err)
	} else if err != nil {
		return err
	}

	// A CAPTURE'S GENERATION BEFORE THE DISK, by the name the record holds, so the clone
	// the discard moves to the trash carries no snapshot the trash would refuse it for
	// (#1267); one that would not go keeps the jail, as a discard that fails does.
	if err := p.removeCaptureGenerations(ctx, j, *res); err != nil {
		return err
	}

	// BEFORE REMOVING THE JAIL OR ITS CLAIMS. The jail is the durable evidence
	// that this lease still owns a root clone. If Ceph is unavailable and the
	// discard fails, retaining it makes List report the lease and gives a later
	// Destroy something to find and retry. Removing it first turns the clone into
	// pool space no inventory can attribute. AS ITS SUSPENSION'S RECORDS SAY (#514).
	if err := p.releaseRoot(ctx, id, *res); err != nil {
		return fmt.Errorf("firecracker: discard the root disk of %s: %w", id, err)
	}

	p.markRootDiscarded(j, res)

	return nil
}

// discardRootOf discards the root disk id where its jail recorded it made, through a
// disk that acts on that record, and otherwise as the disk discards any.
func (p *Provider) discardRootOf(ctx context.Context, id, recorded string) error {
	// BOUND TO THE STORE RECORDED (#2369), where the disk binds: proved it, and discarded there alone, whoever
	// asked (a teardown, or an alias retry's undo of a store it recorded).
	if pinner, ok := p.disk.(RootStorePinner); ok && recorded != "" {
		pinned, err := pinner.PinRootStore(ctx, id, recorded)
		if err != nil {
			return fmt.Errorf("firecracker: %s's root disk was made in %s, and is not discarded here: %w", id,
				recorded, err)
		}

		ctx = pinned
	}

	// THROUGH THE DEVICE HELD FOR IT, without writing it back (#1554), or as before.
	if done, err := p.discardHeldRoot(ctx, id); done || err != nil {
		return err
	}

	if discarder, ok := p.disk.(RecordedRootDiscarder); ok && recorded != "" {
		return discarder.DiscardRootRecorded(ctx, id, recorded)
	}

	return p.disk.DiscardRoot(ctx, id)
}

// discardWith releases the root disk and reports it alongside whatever else failed.
//
// LAST, ONCE THE VMM IS PROVED GONE. A plain unmap of a device a running VMM has open
// fails, and a held root's is unmapped forced (#1554), which nothing but the proof the
// VMM is gone stands in front of.
func (p *Provider) discardWith(ctx context.Context, id string, failures []error) error {
	if done, err := p.discardHeldRoot(ctx, id); err != nil {
		return errors.Join(append(failures, err)...)
	} else if done {
		if len(failures) > 0 {
			return errors.Join(failures...)
		}

		p.log.Info("destroyed a microVM", "runner", id)

		return nil
	}

	if err := p.disk.DiscardRoot(ctx, id); err != nil {
		failures = append(failures,
			fmt.Errorf("firecracker: discard the root disk of %s: %w", id, err))
	}

	if len(failures) > 0 {
		return errors.Join(failures...)
	}

	p.log.Info("destroyed a microVM", "runner", id)

	return nil
}

// stopVMM stops a microVM, and waits until it has stopped.
//
// BY SIGNALLING THE VMM, BECAUSE THE API HAS NO WAY TO KILL ONE. Its only shutdown
// action is SendCtrlAltDel, which is a keyboard event the GUEST has to choose to
// act on — measured against a real guest, the VMM was still answering twenty
// seconds later. billet destroys a microVM because the job is over or its lease is
// gone, and neither of those is something the guest gets a say in. The container
// backend's `docker rm --force` is the same judgement.
//
// THE PID IS PROVEN TO BE THIS MICROVM'S BEFORE ANYTHING IS SIGNALLED. A pid file
// is a number, and a stale one holds a number the kernel has since given to
// something else — while this backend runs as root, so a signal sent on that
// evidence lands wherever the number now points. /proc/<pid>/cmdline carries the
// jailer's `--id`, measured, so it is checked first and a pid that cannot be
// verified is not signalled at all. Failing closed there costs a jail that has to
// be cleaned up by hand; failing open costs an arbitrary process on the host.
//
// observe is a destroy's: a VMM proved gone without billet's signal is counted as a
// guest that ended first (noteEndedFirst).
func (p *Provider) stopVMM(ctx context.Context, j jail, observe bool) error {
	// THE CGROUP IS THE PROOF (#1392), never the pid file or the socket, which are in the
	// chroot the VMM had and say only what it left there: an escaped VMM that removed both, or
	// wrote a dead pid, read as gone, and its uid was released while it ran.
	state, err := p.cgroupStateFn(j)
	if err != nil {
		return fmt.Errorf("firecracker: whether the microVM %s still runs could not be told from its cgroup: %w",
			j.id, err)
	}

	if state != cgroupAbsent {
		return p.stopVMMByCgroup(ctx, j, observe, state)
	}

	// A CGROUP BILLET FOUND AND DID NOT REMOVE, gone: in this boot something else removed it,
	// which says nothing of what it held, so the chroot is not asked; since a boot, it went with
	// every process the host ran, the VMM's among them.
	switch marked, sameBoot, err := p.cgroupMark(j); {
	case err != nil:
		return fmt.Errorf("firecracker: whether the microVM %s had a cgroup could not be told: %w", j.id, err)
	case marked && sameBoot:
		return fmt.Errorf("firecracker: the cgroup billet found the microVM %s in is gone, removed by "+
			"something else, so whether it was emptied could not be told", j.id)
	case marked:
		return nil
	}

	// NO CGROUP: a VMM a release from before every launch asked for one started, which the
	// pid file alone tells of, as it always did.
	return p.stopVMMByPID(ctx, j, observe)
}

// stopVMMByPID stops a VMM that has no cgroup by the pid its jail's pid file names.
func (p *Provider) stopVMMByPID(ctx context.Context, j jail, observe bool) error {
	pid, err := p.vmmPID(j)
	if err != nil {
		return err
	}

	if pid == 0 {
		// No pid file, or no process answering to it. Either way there is nothing
		// running — the idempotent case this runs into constantly.
		if observe {
			p.noteEndedFirst(j)
		}

		return nil
	}

	// A REFERENCE TO THE PROCESS, TAKEN BEFORE IT IS CHECKED AGAIN AND USED FOR THE
	// SIGNAL BELOW.
	//
	// vmmPID has already confirmed this pid is the VMM, but confirming and signalling
	// are two operations: in between, the VMM can exit and the kernel can hand its
	// number to something else, and this backend signals as root. The handle refers
	// to the process rather than to the number, so a recycled pid gets ESRCH instead
	// of a signal meant for a microVM.
	handle, alive, err := p.openHandle(pid)
	if err != nil {
		return fmt.Errorf("firecracker: stop the microVM %s: %w", j.id, err)
	}

	if !alive {
		if observe {
			p.noteEndedFirst(j)
		}

		return nil
	}

	defer handle.close()

	// PROVED AGAIN WITH THE HANDLE HELD, which is the order the handle's guarantee
	// needs: a pid recycled after this check can only turn the signal into ESRCH. A
	// check that cannot answer stops teardown rather than killing a number nothing
	// ties to this jail.
	owns, err := p.pidOwner(pid, j.id)
	if err != nil {
		return fmt.Errorf("firecracker: stop the microVM %s: %w", j.id, err)
	}

	if !owns {
		if observe {
			p.noteEndedFirst(j)
		}

		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("firecracker: stop the microVM %s was canceled before signalling it: %w",
			j.id, err)
	}

	// BEFORE THE SIGNAL, so a destroy retried after this kill finds billet's mark and
	// does not count the guest as having ended first.
	p.markStopping(j)

	// SIGKILL, AND NOTHING GENTLER FIRST. The jailer is always run with --new-pid-ns
	// (jailerArgs), so the VMM is the init of its own pid namespace, and the kernel
	// drops a signal from an ancestor namespace to a namespace init that has no
	// handler for it. Firecracker installs none for SIGTERM, so SIGTERM is discarded
	// and only SIGKILL, which the kernel delivers regardless, ends it. Measured
	// 2026-09-30 on the reference deployment's Linux node, Firecracker v1.16.1 under
	// the jailer: SigCgt 0000000441801449 (no SIGTERM), `kill -TERM` did nothing for
	// over two minutes, `kill -KILL` ended the VMM at once. A SIGTERM first would
	// only spend the whole wait below on every destroy.
	if err := handle.signal(syscall.SIGKILL); err != nil {
		return fmt.Errorf("firecracker: kill the microVM %s: %w", j.id, err)
	}

	return p.awaitExit(ctx, j, pid)
}

// vmmPID is the process id of this jail's VMM, or zero when there is none.
//
// ZERO IS "NOTHING IS RUNNING" AND AN ERROR IS "BILLET COULD NOT TELL", which the
// caller must not confuse: the first permits teardown to continue and the second
// must stop it, because the next steps unmap a block device the VMM may still hold.
// vmmExited reports whether the pid file names a process that is definitely no
// longer this jail's VMM. No pid file, an unreadable one and a process billet
// cannot inspect are all "could not tell", which is false here.
func (p *Provider) vmmExited(j jail) bool {
	raw, err := readPIDFile(j)
	if err != nil {
		return false
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return false
	}

	owns, err := p.pidOwner(pid, j.id)

	return err == nil && !owns
}

func (p *Provider) vmmPID(j jail) (int, error) {
	raw, err := readPIDFile(j)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// NO PID FILE IS ONLY "NOTHING IS RUNNING" IF NO VMM EVER STARTED, and
			// the API socket is what distinguishes the two. billet creates the jail
			// before it runs the jailer, so a jail with neither is a launch that
			// failed early and has nothing to stop. A jail with a SOCKET and no pid
			// file is a VMM that got far enough to bind one — reading that as
			// "nothing is running" would take the block device out from under a
			// guest in the middle of a job.
			//
			// Not reachable on the measured version, which writes the file either
			// way; reachable if a future one honours its own documentation, where
			// the file appears only with --new-pid-ns.
			//
			// Only a socket that is provably absent is absence; a stat that failed
			// any other way is could-not-tell.
			_, statErr := os.Stat(j.socket())
			if statErr == nil {
				return 0, fmt.Errorf("firecracker: %s has an api socket and no pid file, so "+
					"billet cannot tell whether its vmm is running", j.dir())
			}
			if !errors.Is(statErr, os.ErrNotExist) {
				return 0, fmt.Errorf("firecracker: %s has no pid file and billet cannot tell "+
					"whether it has an api socket: %w", j.dir(), statErr)
			}

			return 0, nil
		}

		return 0, fmt.Errorf("firecracker: read the pid of the microVM %s: %w", j.id, err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("firecracker: %s holds %s, which is not a process id",
			j.pidFile(), bounded(strings.TrimSpace(string(raw))))
	}

	// THE DISCRIMINATOR AGAINST PID REUSE. The jailer execs the VMM with
	// `--id <jail id>`, so the command line is proof that this number is still the
	// process the file was written for.
	owns, err := p.pidOwner(pid, j.id)
	if err != nil {
		return 0, err
	}

	if !owns {
		return 0, nil
	}

	return pid, nil
}

// readPIDFile reads a jail's pid file as a file and nothing else.
//
// IT IS IN THE JAIL ROOT, which the jailed account owns, so the name could be
// anything by the time billet reads it: a FIFO with no writer, on which a plain read
// waits forever while billet holds this lease's locks, or a link to somewhere else.
// So it is opened without following a link and without blocking, refused unless it
// is a regular file, and read no further than a pid could need.
func readPIDFile(j jail) ([]byte, error) {
	fd, err := unix.Open(j.pidFile(), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, os.ErrNotExist
		}

		return nil, fmt.Errorf("open %s: %w", j.pidFile(), err)
	}

	f := os.NewFile(uintptr(fd), j.pidFile())
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("read %s: %w", j.pidFile(), err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("%s is not a regular file", j.pidFile())
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxPIDFile+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", j.pidFile(), err)
	}

	// LONGER THAN ANY PID IS NOT A PID, and its first bytes are not either: a prefix
	// of a padded file can parse as a pid it does not hold.
	if len(raw) > maxPIDFile {
		return nil, fmt.Errorf("%s is longer than any pid file the jailer writes", j.pidFile())
	}

	return raw, nil
}

// maxPIDFile is far more than any pid and its newline.
const maxPIDFile = 64

// awaitExit waits for a signalled VMM to actually be gone.
//
// IT WATCHES THE PROCESS, not the API socket. A VMM that is mid-exit can stop
// answering while its file descriptors are still open — and what the next step
// needs is not "it stopped serving" but "it has released the block device", which
// only the process ending establishes.
func (p *Provider) awaitExit(ctx context.Context, j jail, pid int) error {
	ctx, cancel := context.WithTimeout(ctx, exitWait)
	defer cancel()

	ticker := time.NewTicker(bootPoll)
	defer ticker.Stop()

	for {
		// A pid that no longer belongs to this microVM is one that has exited —
		// including the case where the number has already been reused, which is
		// equally proof that the VMM billet signalled is gone.
		owns, err := p.pidOwner(pid, j.id)
		if err != nil {
			return err
		}

		if !owns {
			return nil
		}

		select {
		case <-ctx.Done():
			// REPORTED, NOT SWALLOWED. A VMM that will not stop is holding a mapped
			// device open, so the discard after it is going to fail too — and the
			// caller reads any error here as "the compute may still exist", which is
			// exactly right.
			return fmt.Errorf("firecracker: the microVM %s (pid %d) was signalled and is still "+
				"running: %w", j.id, pid, ctx.Err())
		case <-ticker.C:
		}
	}
}

// exitWait bounds how long a killed VMM is given to be gone. SIGKILL ended a jailed
// VMM at once when measured; a VMM still there after this is reported as could not
// stop, and teardown goes no further.
const exitWait = 5 * time.Second

// cgroupKillWait bounds how long a killed VMM's cgroup is given to empty before its teardown
// fails (#1554). A VMM killed while the host holds its root device's dirty pages writes them
// back inside its exit before it leaves the cgroup: measured on the reference node on
// 2026-12-06, 3.9-8.1 s for 2 GiB with nothing queued, 4.5 s for 2 GiB written through the
// VMM's own descriptor, and about 4.7 s for a real VMM, longer under load. At exitWait's 5 s
// the teardown failed and the job's capacity stayed held until the control plane asked
// again, 30-55 s later (273 such failures in two days on that node); waiting here frees it
// the moment the cgroup is proved empty. Bounded, since a VMM that never leaves still holds
// this lease's lock and the node's lifecycle gate: a cgroup still populated after it is
// could-not-tell, as before.
const cgroupKillWait = 60 * time.Second

// unwindBeforeClone releases bookkeeping established before any host device,
// cgroup or root disk could exist.
//
// ON A FRESH CONTEXT, BOUNDED, as unwind's: the usual reason a launch failed is that
// its caller's ended, and the claims lock waits only within the context it is given.
func (p *Provider) unwindBeforeClone(ctx context.Context, j jail, res resources) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.bootWait)
	defer cancel()

	// NO CLONE WAS ASKED FOR (#1494), so a cleanup after the jail asks no store about one.
	p.markRootReleased(j.id)

	if err := p.removeJailFn(j); err != nil {
		return err
	}
	if err := p.syncDir(filepath.Dir(j.dir())); err != nil {
		return fmt.Errorf("firecracker: sync removal of the failed jail %s: %w", j.dir(), err)
	}
	if err := p.releaseResources(ctx, res, j.id); err != nil {
		return err
	}

	return p.releaseLifecycle(j.id)
}

// unwind reclaims what a failed launch made, retaining its jail if the root clone
// cannot be discarded so a later Destroy can find and retry it.
//
// Its errors are RETURNED to be joined with the launch failure rather than logged
// and dropped: a root disk that could not be discarded is pool space nothing will
// reclaim, and a caller deciding whether to hold a lease in custody needs to know
// the difference between "nothing started" and "something may still be here".
func (p *Provider) unwind(
	ctx context.Context, j jail, spec provider.Spec, res resources, cause error,
) error {
	// A FRESH CONTEXT, because the usual reason a launch failed is that the
	// caller's was cancelled — and asking a cancelled context to clean up
	// guarantees the cleanup fails too.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.bootWait)
	defer cancel()

	var failures []error

	// BILLET ENDS THIS ONE, whatever state its VMM is in: a launch that failed is not
	// a guest that ended on its own, so a later destroy of a jail kept here does not
	// count it (noteEndedFirst).
	p.markStopping(j)

	if err := p.stopVMM(ctx, j, false); err != nil {
		// THE SAME GATE Destroy HAS, and for the same reason: everything below
		// destroys the evidence needed to ever stop this VMM. A launch that failed
		// after starting one is exactly the case where that matters.
		return err
	}

	// NOT A DEVICE THIS LAUNCH DID NOT CREATE. billet allocates the name, so a
	// collision means something outside billet holds it — and removing it would cut
	// the network out from under whatever that is, over a launch failure elsewhere.
	//
	// THE NAME GOES BACK ONLY IF THE DEVICE DID. Same reasoning as Destroy: a device
	// left attached while its name returns to the pool makes every later launch that
	// draws that name fail, permanently, because nothing enumerates orphan devices.
	// The errTapTaken case keeps the name for the opposite reason — the device is not
	// billet's to delete, so the name must stay out of the pool rather than be handed
	// to a launch that would fail on it too.
	//
	// AND NOT A DEVICE THIS LAUNCH NEVER MADE. A failure before createTap finds no
	// device under the name, or one whose alias says it is not this jail's, and removeTap
	// deletes neither; a retained jail's later Destroy asks the kernel again.
	keep := resources{Tap: res.Tap}

	if !errors.Is(cause, errTapTaken) {
		// A WORKSPACE'S VETH, deleted only with the kernel's proof it is this microVM's
		// (removeWorkspaceLink), so a name somebody else held is never taken; and while
		// this process still holds the namespace, as Destroy does.
		linkKeep, err := p.removeWorkspaceLink(ctx, res.Tap, j.id)
		if err != nil {
			failures = append(failures, err)
		}

		keep, err = p.removeTap(ctx, res, j.id)
		if err != nil {
			failures = append(failures, err)
		}

		keep = keepEither(keep, linkKeep)
	}

	// AND A WORKSPACE'S NAMESPACE IS LET GO, the VMM that may hold it proved gone.
	p.workspaces.drop(spec.Name)

	// THE RECORD READ AGAIN, WHOLE, BEFORE ANYTHING IS DECIDED FROM IT (#514): a restore records
	// its resume, its checkout and its view after the copy this unwind was given, and the
	// store a root is in and what a capture named are judged, and the record written below
	// written, from what the jail holds.
	current, err := claimedResources(j, res)
	if err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	res = current

	// THE JAIL STAYS UNTIL THE DISK IS GONE. A correlated Ceph failure can make
	// both the launch and this cleanup fail; preserving the owner marker and claims
	// is what turns that from an unattributable RBD orphan into retryable custody.
	// A launch captures nothing, so its record names no capture's generation; one that
	// did is removed first all the same, as Destroy removes it. ONLY IN THE STORE THE CLONE
	// WAS MADE IN (#1285).
	ctx, err = p.rootStoreHolds(ctx, j.id, res)
	if err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	if err := p.removeCaptureGenerations(ctx, j, res); err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	// A RESUME'S SCRATCH, AND ITS ROOT AS ITS RECORDS SAY (#514): one never proved running
	// gives its disk back to its suspension, never to the trash.
	if err := p.releaseScratch(ctx, j, spec.Name, res); err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	// A RESUME'S CHECKOUT, mapped into its slot before its VMM started, which only the VMM now
	// proved gone had open (#514): a launch's is let go of by the Destroy its record is kept for.
	if res.ResumedFrom != nil && res.Checkout != "" {
		if err := p.releaseCheckout(ctx, res); err != nil {
			failures = append(failures, err)

			return errors.Join(failures...)
		}

		res.Checkout, res.CheckoutDevice = "", ""
	}

	if err := p.releaseRoot(ctx, spec.Name, res); err != nil {
		failures = append(failures, fmt.Errorf("firecracker: discard the root disk of %s after a "+
			"failed launch: %w", spec.Name, err))

		return errors.Join(failures...)
	}

	// ONLY WHAT IT LET GO OF: an unwind lets go of no checkout and no fork's view, so a record
	// naming either is left for the Destroy that does.
	if res.Checkout == "" && res.ForkView == "" {
		p.markRootDiscarded(j, &res)
	}

	// ITS ROOT DISK IS LET GO OF ABOVE, WHATEVER ELSE IT NAMES (#1494), and the root record
	// says so before the jail goes.
	p.markRootReleased(spec.Name)

	// A JAIL THAT WOULD NOT GO KEEPS ITS CLAIMS (#1284), for the Destroy that removes it.
	if err := p.removeJailFn(j); err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	// THE CGROUP LAST OF WHAT THE VMM HAD, ONCE ITS JAIL IS GONE (#1392): emptied, it is the
	// stop's proof, so a teardown retried before the jail went finds it and reads the VMM
	// gone from it, never from the chroot's pid file, which the VMM could leave malformed.
	// One that will not go stops this teardown before it releases the claims itself, and the reaper
	// frees none of them while its lifecycle record stands (#1344, #1403): the lifecycle cleanup
	// that finishes it lets them go once the cgroup is removed.
	if err := p.removeCgroupFn(j); err != nil {
		failures = append(failures, err)

		return errors.Join(failures...)
	}

	// AFTER THE JAIL, because releasing a claim while the jail still names it would
	// let another launch take the uid a live VMM is running as — and each release
	// checks the claim still names THIS jail, since the jail is gone by now and a
	// concurrent launch may have legitimately reaped and re-taken it.
	if err := p.releaseResources(ctx, releasable(res, keep), j.id); err != nil {
		failures = append(failures, err)
	}

	if len(failures) > 0 {
		return errors.Join(failures...)
	}

	return p.releaseLifecycle(spec.Name)
}

// Find reports the microVM with that name, and whether there was one: none only where it has neither
// a jail nor a cgroup holding a process (vmmGoneWithJail), since a caller releases on a miss.
func (p *Provider) Find(ctx context.Context, name string) (*Instance, bool, error) {
	if _, ours := provider.LeaseOf(name); !ours {
		return nil, false, nil
	}

	j, found, err := p.findJail(name)
	if err != nil {
		return nil, false, err
	}

	if !found {
		return nil, false, p.vmmGoneWithJail(name)
	}

	owner, err := ownerOf(j)
	if err != nil {
		// NOT "NOT FOUND". The caller's next move on a miss is to conclude nothing
		// started, and a missing or unreadable ownership marker is not authority to
		// adopt a jail another deployment may have created.
		return nil, false, fmt.Errorf("firecracker: read which deployment owns %s: %w", j.dir(), err)
	}

	if owner != p.owner {
		// Another billet's microVM under a name this one also uses. Not ours to
		// report and emphatically not ours to destroy.
		return nil, false, nil
	}

	// ENDED AS List SAYS IT (#1798): its cgroup emptied, or its process proved by its pid and
	// start time to be no longer this jail's VMM; anything it cannot read is not ended.
	run, err := p.observeRun(ctx, j)
	if err != nil {
		return nil, false, err
	}

	inst := &Instance{ID: name, Name: name, Running: run.running, RunningObserved: run.observed, Ended: run.ended,
		Paused: run.paused}
	inst.Interface, inst.InterfaceRouted = recordedInterface(j)
	// ONLY OF A VMM OBSERVED RUNNING (#516): one taken to run because its state could not be read
	// may be a jail its host rebooted under, whose slot names a device number since given to another.
	if run.running && run.observed {
		inst.CheckoutBytes = p.attachedCheckoutBytes(j)
		inst.RootBytes = p.rootDiskBytes(j)
	}

	return inst, true, nil
}

// rootDiskBytes is the size of the root disk j's VMM holds, read from the host device its shape records
// as its root (#516), written by every launch, and only while the chroot's root node is still that
// device: a node the VMM's account could have put there in its place says nothing. Its golden's disk,
// a clone of which a restore never resizes. 0 where the shape names no device, the node is another
// device, or its size could not be read, which says nothing; a find is never failed for it.
func (p *Provider) rootDiskBytes(j jail) int64 {
	shape, err := shapeOf(j)
	if err != nil || shape.Device == "" || !p.slotHolds(j.rootDiskPath(), shape.Device) {
		return 0
	}

	size, err := p.deviceBytes(shape.Device)
	if err != nil || size <= 0 {
		return 0
	}

	return size
}

// attachedCheckoutBytes is the size of the checkout j's VMM holds attached, read from its device as
// a launch reads it (#516): the checkout's own size, which a workspace that launched before its
// size was read is measured by. Asked only of a VMM observed running. 0 where none is recorded
// attached here, the slot no longer holds it, or its size could not be read, which says nothing; a
// find is never failed for it.
func (p *Provider) attachedCheckoutBytes(j jail) int64 {
	res, err := resourcesOf(j)
	if err != nil || res.CheckoutDevice == "" || !p.slotHolds(j.volumePath(checkoutSlot), res.CheckoutDevice) {
		return 0
	}

	size, err := p.deviceBytes(res.CheckoutDevice)
	if err != nil || size <= 0 {
		return 0
	}

	return size
}

// recordedInterface is the host's end of a jail's network as its record names it (#1483): a workspace's
// veth, routed, or its tap otherwise. Read after runState has read the same record, so one that cannot be
// read has failed the List or the Find already; one that stops reading between the two names none, which
// is no answer short: whether the instance runs was told.
func recordedInterface(j jail) (string, bool) {
	res, err := resourcesOf(j)
	if err != nil {
		return "", false
	}

	if res.Workspace != nil {
		return res.Workspace.Link, true
	}

	return res.Tap, false
}

// List reports every microVM this backend is running for billet.
//
// IT FAILS RATHER THAN REPORTING A SHORTER LIST. The control plane reconciles
// against this and frees the capacity of any lease ABSENT from it, so an entry
// silently dropped is capacity handed back for a guest that is still executing a
// job — the exact failure the inventory exists to prevent, caused by the report
// meant to prevent it. The ec2 backend fails its own List for the same reason.
//
// A chroot base that does not exist yet is EMPTY rather than an error: a node that
// has never launched anything has no such directory, and refusing there would make
// the first sweep on a fresh host a failure.
func (p *Provider) List(ctx context.Context) ([]*Instance, error) {
	unlockLifecycle, err := p.lockLifecycle(ctx)
	if err != nil {
		return nil, err
	}
	defer unlockLifecycle()

	dirs, err := p.execDirs()
	if err != nil {
		return nil, err
	}

	var ours []jail
	jails := make(map[string]struct{})

	// A REMOVAL'S EMPTY REMAINDER (#1383), removed, and the names a jail of any exec directory still
	// holds: a remainder hides no jail of its lease in another.
	remainders, held := map[string]bool{}, map[string]bool{}

	// EVERY DIRECTORY A JAILER HAS BUILT IN, not just this binary's — see execDirs.
	// A version bump behind the stable symlink the reference host uses would
	// otherwise make every guest started before it vanish from the inventory, and a
	// vanished lease is one whose capacity is handed back while its job runs.
	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(p.cfg.ChrootBase, dir))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			return nil, fmt.Errorf("firecracker: list the microVMs under %s: %w",
				filepath.Join(p.cfg.ChrootBase, dir), err)
		}

		// WHAT A CLAIM CUT SHORT LEFT, REMOVED UNDER THE WHOLE GATE (#1086): it names no lease,
		// and no claim is in flight while List holds the gate.
		p.sweepClaimStaging(filepath.Join(p.cfg.ChrootBase, dir), entries)

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			name := entry.Name()

			if _, ours := provider.LeaseOf(name); !ours {
				// A jail billet did not name. Nothing else writes into this
				// directory today, but the action this list feeds is destruction,
				// so a name that does not encode a lease is left alone rather than
				// reported.
				continue
			}
			jails[name] = struct{}{}

			j := jail{base: p.cfg.ChrootBase, execName: dir, id: name}

			owner, err := ownerOf(j)
			if err != nil {
				// A REMOVAL'S EMPTY REMAINDER IS NO JAIL (#1383), and its lease's lifecycle cleanup
				// finishes below unless another exec directory holds a jail of it; anything else that
				// names no owner still stops the list, with why the remainder could not go.
				gone, rmErr := j.removeIfRemainder()
				if rmErr == nil && gone {
					remainders[name] = true

					continue
				}

				return nil, errors.Join(fmt.Errorf("firecracker: read which deployment owns %s: %w",
					j.dir(), err), rmErr)
			}

			held[name] = true

			if owner != p.owner {
				continue
			}

			ours = append(ours, j)
		}
	}

	instances, err := p.observeAll(ctx, ours)
	if err != nil {
		return nil, err
	}

	for name := range remainders {
		if !held[name] {
			delete(jails, name)
		}
	}

	unproved, err := p.reconcileLifecycleOnly(ctx, jails)
	if err != nil {
		return nil, err
	}

	// WITH WHAT WAS READ, NOT INSTEAD OF IT: one microVM whose jail is gone fails no sweep (#2574), and a
	// caller that does not ask what was passed over reads a failed List.
	if len(unproved) > 0 {
		return instances, &provider.UnprovedError{Why: unproved}
	}

	return instances, nil
}

// listAsks is how many VMMs a List asks at once: one that does not answer takes its whole apiTimeout, and asked one after
// another a few of those used up the time a node gives the list (#2655).
const listAsks = 8

// observeAll is what List says of each of jails, in their order; the first that cannot be told fails it.
func (p *Provider) observeAll(ctx context.Context, jails []jail) ([]*Instance, error) {
	instances := make([]*Instance, len(jails))

	asks, asked := errgroup.WithContext(ctx)
	asks.SetLimit(listAsks)

	for i, j := range jails {
		asks.Go(func() error {
			// ONCE ONE HAS FAILED NO MORE ARE ASKED: the list is lost, and a jail's files are read without the context while
			// the host's lifecycle lock is held.
			if err := asked.Err(); err != nil {
				return err
			}

			run, err := p.observeRun(asked, j)
			if err != nil {
				return err
			}

			inst := &Instance{ID: j.id, Name: j.id, Running: run.running, RunningObserved: run.observed,
				Ended: run.ended, Paused: run.paused}
			inst.Interface, inst.InterfaceRouted = recordedInterface(j)
			instances[i] = inst

			return nil
		})
	}

	if err := asks.Wait(); err != nil {
		return nil, err
	}

	// A LIST ITS CALLER GAVE UP ON ANSWERS NOTHING: a VMM asked under an ended context reads as one that did not answer.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("firecracker: list the microVMs here: %w", err)
	}

	return instances, nil
}

// running reports whether a microVM is still executing.
//
// THE ASYMMETRY IS DELIBERATE AND IT IS THE Instance CONTRACT'S. The caller
// destroys what is not running, so "billet could not tell" must answer TRUE: a
// timeout, a permission error or a half-read response would otherwise force-kill a
// job that is running perfectly well. Only an answer that PROVES the VMM is not
// there — a refused connection, a socket that is not there — makes it false.
//
// `Not started` is false, and it is the state that looks alive: a VMM which was
// configured and never started has a socket, a pid and a jail, and will never run
// anything, because whatever would have started it is gone. It is this backend's
// `created` container. A state the API does not document is neither, and answers an
// error (#1403), so no caller destroys it as not running.
func (p *Provider) running(ctx context.Context, j jail) (bool, error) {
	running, _, err := p.runState(ctx, j)

	return running, err
}

// runState reports, in order, running's answer and whether the VMM process is
// proved to have exited, which is the only thing firecracker has that says
// execution ENDED: a
// paused VMM and one never started are not running and not ended, and one in a state
// billet does not know is neither, an error (#1403).
//
// A GONE SOCKET IS NOT AN EXITED PROCESS. Unlinking a Unix socket leaves its
// listener and the guest running, so `ended` needs the VMM's cgroup emptied, or
// gone since a boot (cgroupKnown, #1392); only a VMM there never was a cgroup for
// is ended by its pid file naming a process that /proc proves is no longer this
// jail's VMM (vmmExited).
func (p *Provider) runState(ctx context.Context, j jail) (bool, bool, error) {
	run, err := p.observeRun(ctx, j)

	return run.running, run.ended, err
}

// vmmRun is what observeRun found of a VMM: running's answer, which could-not-tell
// answers true, whether that answer is observed (its API, under its own id, saying
// Running, or the kernel's word that its cgroup holds a process), and whether its
// execution is proved ended; and whether it is paused with a guest that was started (startedBefore).
type vmmRun struct {
	running, observed, ended, paused bool
}

// startedBefore says whether a paused VMM's guest had been let run its job, from the record its start left, so that a
// person paused it, or something else that is not its start: a node that died while it restored a fork leaves one
// paused too, which will never run anything.
//
// A COLD START IS NEVER PAUSED BY BILLET: it answers Not started until its guest runs. A fork is loaded paused,
// resumed, proved unique, recorded as proved and only then released, so one with no proof on record was never given
// its job, and one with it was running when it was recorded.
func startedBefore(res resources) bool {
	return res.Workspace == nil || res.Unique != nil || res.Released
}

// observeRun is runState with whether its running answer was observed (#1403): the VMM
// answering Running is, and so is one that did not answer, or whose socket is gone, whose
// cgroup read again holds a process; never one whose cgroup cannot be read, which running
// answers true because a caller destroys what is not running.
func (p *Provider) observeRun(ctx context.Context, j jail) (vmmRun, error) {
	res, err := resourcesOf(j)
	if err != nil {
		return vmmRun{}, err
	}

	// AN EMPTIED CGROUP IS AN ENDED VMM (#1392), whatever its socket and pid file, which are
	// the chroot's, say: asked first, so a socket the VMM left as a loop or a link does not
	// hold a drain for ever.
	cgroup := p.cgroupKnown(j)
	if cgroup == cgroupEmpty {
		return vmmRun{ended: true}, nil
	}

	// WHOSE VMM ANSWERS IS CHECKED (newVMMAPIAs). The socket is in the jail root, so
	// a guest that has run could make it a link to another lease's socket, and an
	// answer from that VMM would describe the wrong microVM. A socket answered by
	// anyone else is neither running nor stopped, which is what an error is for.
	info, err := p.apiAs(j.socket(), res.UID).info(ctx)
	if errors.Is(err, errVMMPeer) {
		return vmmRun{}, err
	}

	if err != nil {
		vmmGone := gone(err)

		// OBSERVED ONLY ON ITS CGROUP, READ, HOLDING A PROCESS (#1403): a VMM that runs wedged or
		// without its socket is one that was started, and a cgroup read again is the kernel's word
		// of it; one that cannot be read is not.
		held := cgroup == cgroupPopulated && p.cgroupHoldsAProcess(j)

		// A VMM WHOSE SOCKET NOTHING ANSWERS IS GONE ONLY IF ITS CGROUP SAYS SO (#1392): the
		// socket and the pid file are in the chroot it had, and a VMM that took them away
		// still runs. A cgroup that cannot be read is could-not-tell, which is running.
		if vmmGone && cgroup == cgroupPopulated {
			return vmmRun{running: true, observed: held}, nil
		}

		return vmmRun{running: !vmmGone, observed: !vmmGone && held, ended: vmmGone && p.vmmExited(j)}, nil
	}

	// A DIFFERENT VMM ON THIS SOCKET IS AN ERROR, NOT A "NO".
	//
	// Answering false would say this microVM has stopped, and the caller destroys
	// what has stopped — so billet would tear down a lease's jail and disk on the
	// strength of a socket it has just established belongs to something else. It
	// cannot say the guest is running either. Neither answer is available, which is
	// what an error is for.
	if info.ID != j.id {
		return vmmRun{}, fmt.Errorf("firecracker: the vmm answering for %s calls itself %s, so "+
			"billet cannot say whether %s is running", j.id, bounded(info.ID), j.id)
	}

	// ONLY THE STATES THE API DOCUMENTS (#1403), as notExecuting holds them: an answer it does not
	// (none, or one a later version adds) is neither running nor stopped, and a recovery destroys
	// what is not running.
	switch info.State {
	case stateRunning:
		return vmmRun{running: true, observed: true}, nil
	case statePaused:
		return vmmRun{paused: startedBefore(res)}, nil
	case stateNotStarted:
		return vmmRun{}, nil
	}

	return vmmRun{}, fmt.Errorf("firecracker: %s answers the state %s, which is not one billet knows, so "+
		"whether it is running cannot be told", j.id, bounded(info.State))
}

// execRunner runs the jailer or ip, and returns standard output.
//
// STDERR IS FOLDED INTO THE ERROR, never into the result. The jailer's own
// diagnostics go there — `Failed to create /dev/net/tun via mknod inside the jail`
// is the sentence that explains a whole class of failure — and a caller told only
// `exit status 1` has nowhere to go.
func execRunner(ctx context.Context, bin string, args []string) ([]byte, error) {
	// #nosec G204 -- the binary is operator configuration and every argument is
	// built here from typed config, never from job or workflow input. There is no
	// shell: exec.CommandContext passes argv directly, so nothing is interpreted.
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = waitDelay

	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && len(exitErr.Stderr) > 0 {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(bin), err,
			bounded(lastLine(string(exitErr.Stderr))))
	}

	return nil, fmt.Errorf("%s: %w", filepath.Base(bin), err)
}

// execRunnerHolding is execRunner with held, a descriptor the child inherits, closed here
// once the child has started (or could not be): the egress exclusion an nft that changes
// the host's tables holds for as long as it runs (#1297).
func execRunnerHolding(ctx context.Context, bin string, args []string, held *os.File) ([]byte, error) {
	// #nosec G204 -- as execRunner's.
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = waitDelay
	cmd.ExtraFiles = []*os.File{held}

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	err := cmd.Start()

	_ = held.Close()

	if err == nil {
		err = cmd.Wait()
	}

	if err == nil {
		return stdout.Bytes(), nil
	}

	if stderr.Len() > 0 {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(bin), err, bounded(lastLine(stderr.String())))
	}

	return nil, fmt.Errorf("%s: %w", filepath.Base(bin), err)
}

// waitDelay bounds how long the pipes may outlive the process.
//
// exec.CommandContext kills the direct child when the deadline passes, but Output
// waits for the pipes to reach EOF — and the jailer's whole job is to leave a
// DAEMONIZED grandchild behind. Without this the call would block until that
// grandchild, which is the microVM, exits.
const waitDelay = 2 * time.Second

// lastLine keeps the line a command ended on.
//
// The jailer prints its usage hint and its error on separate lines and the last
// one carries the reason. `Resource busy` at the end of a cgroup complaint is the
// difference between a fixable configuration and an unreadable exit code.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")

	return strings.TrimSpace(lines[len(lines)-1])
}

// completionRootResolver is the disk a completion microVM's root is resolved
// through (ceph's ResolveCompletionRoot). A disk without it has no completion
// roots, and a spec naming one is refused.
type completionRootResolver interface {
	ResolveCompletionRoot(ctx context.Context, ref, guestContract string) (string, error)
}

// launchDisk is the disk a launch of use makes its root on.
func (p *Provider) launchDisk(use RootUse) RootDisk {
	if disks, ok := p.disk.(LaunchRootDisks); ok {
		if disk := disks.RootDiskFor(use); disk != nil {
			return disk
		}
	}

	return p.disk
}

// resolveRoot turns spec.Image into the exact snapshot the launch clones: a
// generation through ResolveGeneration, which refuses a completion root, or, for a
// spec marked CompletionRoot, a completion root and nothing else.
func (p *Provider) resolveRoot(ctx context.Context, disk RootDisk, spec provider.Spec) (string, error) {
	if !spec.CompletionRoot {
		return disk.ResolveGeneration(ctx, spec.Image, GuestContract)
	}

	resolver, ok := disk.(completionRootResolver)
	if !ok {
		return "", fmt.Errorf("firecracker: %s asks for a completion root and this node's disk has none",
			spec.Name)
	}

	return resolver.ResolveCompletionRoot(ctx, spec.Image, GuestContract)
}

// BootKernel is the kernel file a launch of image, a resolved generation, boots, resolved as
// the launch resolves it (#1544): a node says it holds a guest image only where this answers.
// An error wrapping fs.ErrNotExist is a generation verified against a kernel that is not on
// this host.
func (p *Provider) BootKernel(ctx context.Context, image string) (string, error) {
	return p.kernelFor(ctx, image)
}

// kernelFor resolves which kernel file a generation must boot.
//
// THE GENERATION'S OWN KERNEL WINS OVER THE NODE'S CONFIGURATION, because the two
// are published together and a mismatch fails inside somebody's job rather than at
// launch. A generation that records none falls back, since build-guest-image.sh
// installs no kernel and its generations arrive unpaired.
//
// A RECORDED KERNEL THAT IS NOT ON THIS HOST IS A HARD FAILURE, not a fallback.
// Quietly booting the node's default instead is exactly the mismatch this exists
// to prevent, and it would do it while reporting success.
func (p *Provider) kernelFor(ctx context.Context, image string) (string, error) {
	return p.kernelForOn(ctx, p.disk, image)
}

// kernelForOn is kernelFor, the generation's recorded kernel asked of disk.
func (p *Provider) kernelForOn(ctx context.Context, disk RootDisk, image string) (string, error) {
	name, generation, found := strings.Cut(image, "@")
	if !found {
		return "", fmt.Errorf("firecracker: %q names no generation", image)
	}

	recorded, ok, err := disk.KernelFor(ctx, name, generation)
	if err != nil {
		return "", err
	}

	if !ok {
		recorded = ""
	}

	kernel, err := kernelForGeneration(recorded, p.cfg.KernelDir, p.cfg.KernelImage)
	if err != nil {
		return "", err
	}

	if recorded != "" {
		if _, err := os.Stat(kernel); err != nil {
			return "", fmt.Errorf("firecracker: %s was verified against kernel %s, which is "+
				"not on this host. Pull the image on this node so its kernel is installed; "+
				"booting the configured kernel instead is the mismatch that fails inside a "+
				"job rather than at launch: %w", image, recorded, err)
		}
	}

	return kernel, nil
}

// VerifiedAlias is the reference a tier uses to mean "the newest proved one".
//
// SPELLED HERE RATHER THAN IMPORTED, because the provider may not import the
// store. A test asserts the two agree, since a drift would make every alias look
// like a pinned generation and quietly disable the re-resolve below.
const VerifiedAlias = "verified"

// aliasResolveAttempts bounds the re-resolve loop.
//
// SMALL, BECAUSE THE THING IT SURVIVES IS A RACE AND NOT AN OUTAGE. A reap
// removing several generations at once could invalidate two answers in a row; one
// removing every generation is not a race this should paper over, and the second
// failure should be reported rather than retried into a loop nobody bounded.
const aliasResolveAttempts = 3

// cloneResolved clones the resolved generation, re-resolving if it vanishes.
//
// THE WINDOW THIS CLOSES. `@verified` is resolved, then cloned; a reap landing
// between those two deletes the generation that was just chosen. Without this the
// job fails on a missing snapshot -- and the message names the snapshot rather
// than the alias that chose it, which is what makes it hard to read.
//
// HOLDING THE PUBLISH LOCK ACROSS THE PAIR WOULD BE WORSE. That lock is held for
// the length of a publish, which writes gigabytes, so every launch would queue
// behind image builds. A launch is on the path to starting somebody's job; a
// publish is not.
//
// A REFERENCE THAT NAMED A GENERATION IS NOT RETRIED. It asked for one exact
// thing, and answering with a different one is precisely what naming a generation
// exists to prevent.
//
// RECORD IS GIVEN TO A DISK THAT CAN MAKE THE CLONE ELSEWHERE (RecordingRootDisk), which
// calls it with the store before a clone there; nil makes none elsewhere. UNRECORD runs
// before each retry, to discard what a try that recorded a store may have left there
// and set the record back, so a retry made on the pool is not recorded in the store.
func (p *Provider) cloneResolved(
	ctx context.Context,
	disk RootDisk,
	requested string,
	spec *provider.Spec,
	record func(store string) error,
	unrecord func() error,
	hold func(ctx context.Context, generation string) error,
) (string, error) {
	clone := disk.CloneRoot
	if recording, ok := disk.(RecordingRootDisk); ok && record != nil {
		clone = func(ctx context.Context, image, name string, capacity config.ByteSize) (string, error) {
			return recording.CloneRootRecording(ctx, image, name, capacity, record)
		}
	}

	// A HELD BUILD THAT ENDS BEFORE ANY CLONE WAS ASKED LEFT NOTHING TO DISCARD (#516 stage 4c), whichever
	// attempt it ended on: its error says so (nothingCloned), and one after a clone was asked never does.
	cloned := false
	fail := func(err error) (string, error) {
		if hold != nil && !cloned {
			return "", nothingCloned{err}
		}

		return "", err
	}

	for attempt := 1; ; attempt++ {
		// HELD BEFORE EVERY CLONE, of whatever generation it is (#516 stage 4c): one an alias took after the
		// first was removed is held as the first was, and one gone before its size was read is resolved again
		// as a clone of it would be.
		var err error
		if hold != nil {
			err = hold(ctx, spec.Image)
		}

		if err == nil {
			cloned = true

			device, cloneErr := clone(ctx, spec.Image, spec.Name, spec.Disk)
			if cloneErr == nil {
				return device, nil
			}

			err = cloneErr
		}

		if !disk.GenerationGone(err) || !isAlias(requested) || attempt >= aliasResolveAttempts {
			return fail(err)
		}

		resolved, resolveErr := disk.ResolveGeneration(ctx, requested, GuestContract)
		if resolveErr != nil {
			// THE ORIGINAL FAILURE IS THE HEADLINE. Failing to re-resolve is a
			// consequence of the generation being gone, not a separate problem.
			return fail(errors.Join(err, resolveErr))
		}

		if resolved == spec.Image {
			// THE SAME ANSWER, SO RETRYING WOULD LOOP. The generation is gone and the
			// alias still names it, which is a state a retry cannot improve.
			return fail(err)
		}

		if unrecord != nil {
			if undoErr := unrecord(); undoErr != nil {
				return fail(errors.Join(err, undoErr))
			}
		}

		p.log.Warn("the generation this alias resolved to was removed before it could be "+
			"cloned; taking the next one",
			"requested", requested, "was", spec.Image, "now", resolved)

		spec.Image = resolved
	}
}

// isAlias reports whether a tier's image reference names a moving target.
func isAlias(image string) bool {
	_, generation, found := strings.Cut(image, "@")

	return !found || generation == VerifiedAlias
}

// generationSizer is a root disk that says a generation's provisioned size (#516 stage 4c).
type generationSizer interface {
	GenerationBytes(ctx context.Context, image string) (int64, error)
}

// rootHold is what holds spec's root to its reservation before each clone (#516 stage 4c), nil where it holds
// nothing: the generation's provisioned size, grown to spec.Disk, past spec.RootReserved is refused with what it
// needs, and a size disk cannot say is refused as unmeasured; nothing is cloned either way.
func (p *Provider) rootHold(disk RootDisk, spec *provider.Spec) func(ctx context.Context, generation string) error {
	if !spec.RootHeld {
		return nil
	}

	return func(ctx context.Context, generation string) error {
		sizer, ok := disk.(generationSizer)
		if !ok {
			return &provider.RootRefused{Reason: provider.RootUnmeasured, Generation: generation,
				Detail: "this node's root disk says no generation's size"}
		}

		size, err := sizer.GenerationBytes(ctx, generation)
		if err != nil && disk.GenerationGone(err) {
			return err
		}

		if err != nil || size <= 0 {
			return &provider.RootRefused{Reason: provider.RootUnmeasured, Generation: generation,
				Detail: fmt.Sprintf("read %s's size: %v", bounded(generation), err)}
		}

		if needed := max(size, spec.Disk.WholeMiB()); needed > spec.RootReserved {
			return &provider.RootRefused{Reason: provider.RootOverReservation, Bytes: needed, Generation: generation,
				Detail: fmt.Sprintf("%s's root needs %d bytes, past the %d its build reserved", bounded(generation),
					needed, spec.RootReserved)}
		}

		return nil
	}
}

var _ provider.RootHolder = (*Provider)(nil)

// HoldsGoldenRoot says a golden build's root is held to its reservation here (#516 stage 4c).
func (*Provider) HoldsGoldenRoot() {}

// nothingCloned is a hold's refusal before any clone of a launch was asked (#516 stage 4c).
type nothingCloned struct{ error }

func (e nothingCloned) Unwrap() error { return e.error }

// storeBinder is a root disk whose store operations can be bound to one cluster (#2369).
type storeBinder interface {
	PinStore(ctx context.Context, expected string) (context.Context, string, error)
}

// RootStorePinner is a root disk that binds a teardown of a root disk to the store recorded as the one it was made
// in (#2369): ctx bound to that store's cluster once it is proved the store recorded, as RootStoreHolds proves it,
// so that the discard that follows is answered there however the configuration moves.
type RootStorePinner interface {
	PinRootStore(ctx context.Context, name, recorded string) (context.Context, error)
}

var _ provider.StorePinner = (*Provider)(nil)

// PinStore binds ctx's store operations to the cluster this node's disk names now and answers its store (#2369),
// where the disk binds; one that binds nothing answers its store unbound.
func (p *Provider) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	if binder, ok := p.disk.(storeBinder); ok {
		return binder.PinStore(ctx, expected)
	}

	id, err := p.StoreID(ctx)
	if err == nil && expected != "" && id != expected {
		return ctx, "", fmt.Errorf("firecracker: this node's store is %s, not %s", id, expected)
	}

	return ctx, id, err
}

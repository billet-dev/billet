//go:build linux

package guestbrowser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/deadline"
	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/regularfile"
)

// The engine's bounds.
// vmstatPath is the kernel's counters over the whole guest, which any account may read: a
// process's own are its account's alone, and Chrome's is not the engine's.
const vmstatPath = "/proc/vmstat"

const (
	versionBound  = 30 * time.Second
	portFileBound = 10 * time.Second
	displayBound  = 10 * time.Second
	setupBound    = 10 * time.Second
	closeBound    = 20 * time.Second
	exitBound     = 30 * time.Second
	xvfbExitBound = 5 * time.Second
	// drainBound is how long a browser that ended is given for its pipe to say what it
	// last wrote, its answer to a close among it, before the connection is ended.
	drainBound = 5 * time.Second
	// killBound is how long a process killed is given to exit before its stop stops
	// waiting for it: one held in the kernel can outlast any signal.
	killBound = 5 * time.Second
	// reclaimTries and reclaimPause bound how long an engine waits for an earlier one's
	// leftovers to be removable before it refuses to serve.
	reclaimTries    = 5
	reclaimPause    = time.Second
	portFileName    = "DevToolsActivePort"
	savedPrefix     = "saved-"
	partialSuffix   = ".partial"
	maxPortFile     = 512
	maxDisplayLine  = 16
	stateDirMode    = 0o711
	savedPackMode   = 0o600
	verifyPageTitle = "billet"
)

// kept is a saved pack, answered again to a stop of its launch that asks again.
type kept struct {
	launch string
	path   string
	size   int64
}

// Engine runs one browser at a time and answers the control server.
//
// TWO LOCKS: op is held across a whole start or stop and only ever tried, so a second
// one answers busy at once; mu guards what a status, a proxy or a viewer reads, and is
// held for no longer than that read.
type Engine struct {
	cfg Config

	// marker and markerOwner are the barrier's proof: UniqueMarker and root. stateOwner
	// is who must own the state and policy directories: root, and every directory above them
	// too, in a Firecracker guest; the engine's own account, in a MicroVM.
	marker      string
	markerOwner uint32
	// hardened is the proof Chrome's whole path was taken (HardenedMarker), owned as the
	// barrier's marker is.
	hardened   string
	stateOwner uint32
	// namespaced is ServeOn's proof that a MicroVM's engine runs in the namespace its agent
	// makes it (proveNamespace), without which it starts nothing: what it leaves to the agent
	// is left only there. browser is the account the proof found mapped beside the engine's,
	// which every launch is held to.
	namespaced bool
	browser    ids
	// freshBoot is a container started fresh from its image (newFreshEngine), which no fork's
	// engine is: nothing it holds was any other guest's, so a start asks no fork's proof of it.
	freshBoot bool
	// observedBy and exitedBy are the real tests' views: what a verification read, with
	// the Accept-Language header Chrome sent for it, and
	// a profile after its browser exited cleanly and before it is packed.
	observedBy func(version, observed, string)
	exitedBy   func(profile string)
	// accountEnded ends every process of the browser account and says none remains: an
	// error is one that would not end, or could not be told. A unit test stands in for
	// it, since its own account is no browser's.
	accountEnded func(uid uint32) error
	// reapOrphans reaps every child of the engine that has exited, where its launches have
	// leaves and the engine is their child subreaper; a test whose process is none stands in for
	// it.
	reapOrphans func()

	op       sync.Mutex
	kept     *kept
	pending  *browser
	launches int
	// helpers counts the helpers run, each in a leaf named for its number.
	helpers int

	mu       sync.Mutex
	cur      *browser
	starting bool
	stopping bool
	unsaved  string
}

// NewEngine is an engine with cfg's defaults filled.
func NewEngine(cfg Config) *Engine {
	if cfg.PolicyDir == "" {
		cfg.PolicyDir = PolicyDir
	}

	if cfg.FontDirs == nil {
		cfg.FontDirs = FontDirs
	}

	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}

	return &Engine{cfg: cfg, marker: UniqueMarker, hardened: HardenedMarker, accountEnded: endAccount,
		reapOrphans: reapExited}
}

// browser is one launch.
type browser struct {
	id Identity
	// learn is a launch whose guest fields are read from its verification page (#1022).
	learn   bool
	uid     uint32
	gid     uint32
	launch  string
	dir     string
	profile string
	home    string
	chrome  *exec.Cmd
	xvfb    *exec.Cmd
	// cg is the launch's leaf of the delegated subtree, in a MicroVM: every process of the
	// launch starts into it, and it is removed only once nothing of it runs. Nil elsewhere,
	// and once removed.
	cg *guestcgroup.Launch
	// rec is a recording launch's hosts (#1587), nil for one that records none; recording
	// arms it once the start has verified its identity.
	rec       *hostRecorder
	recording atomic.Bool
	cdp       *cdpConn
	hub       *hub
	port      int
	path      string
	scripts   []string
	// clock measures the start's steps into steps, which are written before the launch is the
	// engine's running one and never after.
	clock  *stepClock
	steps  StartSteps
	cancel context.CancelFunc
	exited chan struct{}
	// closedClean is whether Chrome closed cleanly when it was stopped, and saveAsked
	// whether that stop asked for its profile, both kept for a stop asked again of a
	// launch whose cleanup could not be proved.
	closedClean bool
	saveAsked   bool
	lost        *atomic.Bool
	// xvfbExited and xvfbLost watch the display once its stop has begun.
	xvfbExited <-chan struct{}
	xvfbLost   *atomic.Bool
	// loops are the launch's own goroutines (the events loop, the hub's, each page's
	// preparation), joined before a stop answers.
	loops sync.WaitGroup

	// clients is how many connections an application has open to its DevTools.
	clients atomic.Int64

	attachMu sync.Mutex
	attached map[string]string
	ready    map[string]bool
	waiting  map[string]chan string
	// info is each attached target's latest address and title, as Chrome last said
	// them, which its page is published with once it is prepared.
	info map[string]targetInfo
	// order is each attached target's place, by when it attached.
	order    map[string]uint64
	attaches uint64
	// reaped is closed once the launch's Chrome is reaped, so nothing waits on a watch
	// that was lost.
	reaped     chan struct{}
	reapedOnce sync.Once
	// chromeWait and xvfbWait are a lost watch's recovery: the one wait on each process's
	// own handle, and its answer.
	chromeWait fallbackWait
	xvfbWait   fallbackWait
}

// child watches cmd's process without reaping it, and closes the returned channel once
// it has exited. UNREAPED, its pid and so its process group's id stay its own, so a
// signal to the group after it exits still reaches only what it started. A watch that
// failed proves nothing: the channel stays open and lost says so, and no group is
// signalled on the strength of a pid the engine cannot show is still its own.
func child(cmd *exec.Cmd) (<-chan struct{}, *atomic.Bool, <-chan struct{}) {
	done := make(chan struct{})
	lost := new(atomic.Bool)
	gone := make(chan struct{})

	go func() {
		var info unix.Siginfo

		for {
			err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)

			switch {
			case err == nil:
				close(done)

				return
			case !errors.Is(err, unix.EINTR):
				lost.Store(true)
				close(gone)

				return
			}
		}
	}()

	return done, lost, gone
}

// within waits up to d for ch to close, and says whether it did.
func within(ch <-chan struct{}, d time.Duration) bool {
	wait := time.NewTimer(d)
	defer wait.Stop()

	select {
	case <-ch:
		return true
	case <-wait.C:
		return false
	}
}

// ioClass names what kind of failure err was, for a log line that must not carry a
// profile's path: an IndexedDB directory is named for the site that made it.
func ioClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "no space"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	case errors.Is(err, syscall.EROFS):
		return "read-only"
	case errors.Is(err, ErrPackTooLarge):
		return "too large"
	case errors.Is(err, ErrPackInvalid):
		return "not a profile pack can hold"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, errNotListening):
		return "nothing answered at the port"
	case deadline.Timeout(err):
		return "out of time"
	case errors.Is(err, errPortUnproved):
		return "not proved Chrome's"
	default:
		return "other"
	}
}

// account is the browser account's uid and gid: 32-bit, not root, and not the invalid
// id, read so no larger number can narrow to root.
func (e *Engine) account() (uint32, uint32, error) {
	u, err := user.Lookup(e.cfg.User)
	if err != nil {
		return 0, 0, err
	}

	return parseIDs(u.Uid, u.Gid)
}

// parseIDs reads an account's uid and gid as 32-bit numbers, refusing root's and the
// invalid id's.
func parseIDs(uidText, gidText string) (uint32, uint32, error) {
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil {
		return 0, 0, err
	}

	gid, err := strconv.ParseUint(gidText, 10, 32)
	if err != nil {
		return 0, 0, err
	}

	if uid == 0 || gid == 0 || uid == math.MaxUint32 || gid == math.MaxUint32 {
		return 0, 0, errors.New("guestbrowser: the browser account is root or not a valid id")
	}

	return uint32(uid), uint32(gid), nil
}

// rootsAlone answers whether path, absolute and clean, leads to something root (or owner, in
// tests) owns that no other account may change, through names no other account may change: the
// name it resolves to, and what it is. A path not there is false; one that could not be read is an
// error, as is one another account owns or may change on the way.
func rootsAlone(path string, owner uint32) (string, fs.FileInfo, bool, error) {
	// THE FILE CHECKED IS THE FILE OPENED: a bare name is found through PATH and a relative
	// one from the launch's own directory, neither what is checked here.
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", nil, false, errors.New("guestbrowser: " + path + " is not an absolute, clean path")
	}

	resolved, steps, err := walkPath(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, false, nil
	}

	if err != nil {
		return "", nil, false, err
	}

	// AND NO ONE BUT ROOT CAN CHANGE WHAT IT IS: every directory and link the path passes
	// through, and the program, root's (or the engine's owner's, in tests) and written by
	// no other account; a world-writable directory with its sticky bit may be passed, as
	// no one may replace another's names in it. The path the launch runs then leads to
	// this file whenever it is run.
	for _, step := range steps {
		st, ok := step.info.Sys().(*syscall.Stat_t)
		if !ok || (st.Uid != 0 && st.Uid != owner) {
			return "", nil, false, fmt.Errorf("%w: %s passes through a name another account owns", errUntrustedPath, path)
		}

		if step.info.Mode()&fs.ModeSymlink == 0 && step.info.Mode().Perm()&0o022 != 0 &&
			(!step.info.IsDir() || step.info.Mode()&fs.ModeSticky == 0) {
			return "", nil, false, fmt.Errorf("%w: %s passes through a name another account may write", errUntrustedPath,
				path)
		}
	}

	info := steps[len(steps)-1].info

	// AND THE PATH ITSELF LEADS THERE, as exec will open it.
	opened, err := os.Stat(path)
	if err != nil || !os.SameFile(opened, info) {
		return "", nil, false, errors.New("guestbrowser: " + path + " does not lead where it was resolved")
	}

	return resolved, info, true, nil
}

// errUntrustedPath is a program's path that some account but root (or the engine's owner,
// in tests) owns or may change: the engine never runs it, whatever is asked again.
var errUntrustedPath = errors.New("guestbrowser: the program's path is not root's alone")

// executable answers whether path is a regular file someone may run, root's alone
// (rootsAlone): false for one absent, an error for one whose answer could not be read.
func executable(path string, owner uint32) (bool, error) {
	resolved, info, ok, err := rootsAlone(path, owner)
	if err != nil || !ok {
		return false, err
	}

	if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return false, nil
	}

	// A PROGRAM THAT GRANTS ITSELF MORE, by a set-ID bit or a file capability, would run as
	// more than the account its credentials name: the kernel applies either at exec,
	// after the engine has dropped to the account.
	if info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return false, fmt.Errorf("%w: %s is set-ID", errUntrustedPath, path)
	}

	if _, err := unix.Getxattr(resolved, "security.capability", nil); !errors.Is(err, unix.ENODATA) {
		if err == nil {
			return false, fmt.Errorf("%w: %s carries file capabilities", errUntrustedPath, path)
		}

		if !errors.Is(err, unix.ENOTSUP) {
			return false, err
		}
	}

	return true, nil
}

// passable answers whether the account uid:gid may search every directory from / to
// dir, and, with file, read file there: the permission bits of the class the kernel
// would judge it by, owner, group or other, never a laxer class's.
func passable(dir, file string, uid, gid uint32) error {
	allowed := func(info fs.FileInfo, bit fs.FileMode) bool { return permits(info, uid, gid, bit) }

	if !filepath.IsAbs(dir) {
		return errors.New("guestbrowser: " + dir + " is not absolute")
	}

	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return err
		}

		if !info.IsDir() || !allowed(info, 0o001) {
			return errors.New("guestbrowser: the browser account cannot pass " + p)
		}

		// A FILE THERE IS FOUND BY LISTING ITS DIRECTORY, as Chrome finds its policies.
		if p == filepath.Clean(dir) && file != "" && !allowed(info, 0o004) {
			return errors.New("guestbrowser: the browser account cannot list " + p)
		}

		if p == "/" {
			break
		}
	}

	if file == "" {
		return nil
	}

	info, err := os.Lstat(filepath.Join(dir, file))
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() || !allowed(info, 0o004) {
		return errors.New("guestbrowser: the browser account cannot read " + file)
	}

	return nil
}

// Status is what the engine is doing.
func (e *Engine) Status() Report {
	e.mu.Lock()
	defer e.mu.Unlock()

	switch {
	case e.starting:
		return Report{State: StateStarting}
	case e.cur == nil && e.unsaved != "":
		return Report{State: StateUnsaved, Launch: e.unsaved}
	case e.cur == nil:
		return Report{State: StateIdle}
	case e.stopping:
		return Report{State: StateStopping, Launch: e.cur.launch}
	}

	select {
	case <-e.cur.exited:
		return Report{State: StateExited, Launch: e.cur.launch}
	default:
		return Report{State: StateRunning, Launch: e.cur.launch}
	}
}

// Start launches from id, restoring pack first when it is not nil; with learn, the
// guest fields are read from the verification page rather than held to id's.
func (e *Engine) Start(ctx context.Context, id Identity, learn bool, hosts []string, record bool, pack io.Reader,
) (Started, error) {
	if !e.op.TryLock() {
		return Started{}, ErrBusy
	}
	defer e.op.Unlock()

	e.mu.Lock()
	busy := e.cur != nil
	e.starting = !busy
	e.mu.Unlock()

	if busy {
		return Started{}, ErrBusy
	}

	defer func() {
		e.mu.Lock()
		e.starting = false
		e.mu.Unlock()
	}()

	// NOTHING STARTS BEFORE THE BARRIER: nothing of the pack is unpacked and nothing run. In a
	// MicroVM the barrier is the agent's proof of a fork, which it makes before it starts the
	// engine at all (guestmicrovm); a marker of root's could not be told from another's there.
	switch {
	case e.cfg.MicroVM:
		if !e.namespaced {
			e.cfg.Log.Warn("a MicroVM's engine not proved in its agent's namespace starts nothing")

			return Started{}, ErrInternal
		}
	case e.freshBoot:
		// A CONTAINER STARTED FRESH FROM ITS IMAGE (ServeFresh) shares no snapshot with any other
		// guest: there is no fork to prove unique.
	default:
		if err := proveUnique(e.marker, e.markerOwner); err != nil {
			return Started{}, err
		}
	}

	clock := newStepClock(vmstatPath)

	b, add, err := e.admit(id, learn, hosts)
	if err != nil {
		return Started{}, err
	}

	b.clock = clock
	b.clock.mark(&b.steps.Admit)

	// A RECORDING LAUNCH (#1587) holds its recorder from its start, and records only once its
	// start has verified its identity (armed below), so nothing of the engine's own pages is
	// ever kept.
	if record {
		b.rec = newHostRecorder()
	}

	if err := e.prepare(ctx, b, pack); err != nil {
		return Started{}, err
	}

	b.clock.mark(&b.steps.Prepare)

	b.scripts = add.DocumentScripts

	started, err := e.launch(ctx, b, add)
	if err != nil {
		// A LAUNCH THAT FAILED IS REMOVED ONLY ONCE NOTHING OF IT RUNS. One whose processes
		// could not be proved ended is kept, its handles with it, for the next start to end
		// before it starts anything: a launch forgotten could not be reaped.
		if !e.stopProcesses(ctx, b) {
			b.closedClean, b.saveAsked = false, false
			e.keepPending(b)
			e.cfg.Log.Warn("a launch that failed could not be proved ended, so it is kept")

			return Started{}, ErrInternal
		}

		e.removeDir(ctx, b)

		return Started{}, err
	}

	if b.rec != nil {
		b.recording.Store(true)
	}

	e.mu.Lock()
	e.cur = b
	e.mu.Unlock()

	e.cfg.Log.Info("a browser started")

	return started, nil
}

// admit checks everything a launch needs before anything is made for it, and answers
// the launch to make. A launch that learns names no guest field, and takes the guest's
// fonts as the engine reads them.
func (e *Engine) admit(id Identity, learn bool, hosts []string) (*browser, Addition, error) {
	// A LIST THAT IS NOT ONE IS REFUSED before anything is made, never written as a filter wider
	// than it says.
	if err := checkHosts(hosts); err != nil {
		return nil, Addition{}, err
	}

	validate := id.Validate
	if learn {
		validate = id.ValidateChosen
	}

	if err := validate(); err != nil {
		return nil, Addition{}, err
	}

	// IN A MICROVM, CHROME'S AND XVFB'S PATHS ARE THE AGENT'S TO PROVE, as real root, before it
	// starts the engine: from inside the engine's namespace root's files read as the overflow
	// id, which proves nothing.
	// What it may still read is whether they are there: a Chrome absent is said as absent, so its
	// node ends the fork rather than asking again.
	if e.cfg.MicroVM {
		switch ok, err := present(e.cfg.Chrome); {
		case err != nil:
			e.cfg.Log.Warn("could not tell whether Chrome is installed", "error", ioClass(err))

			return nil, Addition{}, ErrInternal
		case !ok:
			return nil, Addition{}, ErrChromeAbsent
		}

		if id.Mode == ModeHeadful {
			if ok, err := present(e.cfg.Xvfb); err != nil || !ok {
				return nil, Addition{}, ErrStartFailed
			}
		}

		return e.admitAccount(id, learn, hosts)
	}

	// NO CHROME WHOSE WHOLE PATH WAS NOT TAKEN: the program's own path may be root's while
	// a library beside it is not, which the check below never reads (#1022). The proof names
	// the Chrome it took, and a proof that could not be read is could-not-tell.
	switch taken, err := pathTaken(e.hardened, e.markerOwner, e.cfg.Chrome); {
	case err != nil:
		e.cfg.Log.Warn("could not read whether Chrome's path was taken", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	case !taken:
		e.cfg.Log.Warn("Chrome's path was not taken, so it is not run")

		return nil, Addition{}, ErrChromeAbsent
	}

	switch ok, err := executable(e.cfg.Chrome, e.stateOwner); {
	case errors.Is(err, errUntrustedPath):
		// A CHROME ANOTHER ACCOUNT COULD CHANGE IS NO CHROME THE ENGINE RUNS, and asking
		// again changes nothing: said as absent, so its node ends the fork rather than
		// ask again for ever (#1022).
		e.cfg.Log.Warn("Chrome's path is one another account may change, so it is not run")

		return nil, Addition{}, ErrChromeAbsent
	case err != nil:
		e.cfg.Log.Warn("could not tell whether Chrome is installed", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	case !ok:
		return nil, Addition{}, ErrChromeAbsent
	}

	if id.Mode == ModeHeadful {
		if ok, err := executable(e.cfg.Xvfb, e.stateOwner); err != nil || !ok {
			return nil, Addition{}, ErrStartFailed
		}
	}

	return e.admitAccount(id, learn, hosts)
}

// present says whether path, absolute and clean, names a regular file some account may run, its
// link followed as exec follows it: whether a program is there, never whose it is. A name absent
// is no; one that could not be read is an error, never no.
func present(path string) (bool, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false, errors.New("guestbrowser: " + path + " is not an absolute, clean path")
	}

	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return info.Mode().IsRegular() && info.Mode()&0o111 != 0, nil
}

// admitAccount is admit's part past the programs' paths: the account, the fonts, the hook, the
// policy, and the launch's id.
func (e *Engine) admitAccount(id Identity, learn bool, hosts []string) (*browser, Addition, error) {
	uid, gid, err := e.account()
	if err != nil {
		e.cfg.Log.Warn("could not find the browser account", "error", err)

		return nil, Addition{}, ErrStartFailed
	}

	// IN A MICROVM, THE ACCOUNT ITS NAMESPACE WAS PROVED FOR, and no other.
	if e.cfg.MicroVM && (ids{uid, gid}) != e.browser {
		e.cfg.Log.Warn("the browser account is not the one the engine's namespace maps")

		return nil, Addition{}, ErrInternal
	}

	fonts, err := FontDigest(e.cfg.FontDirs)
	if err != nil {
		e.cfg.Log.Warn("could not read the guest's fonts", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	}

	switch {
	case learn:
		id.Fonts = fonts
	case fonts != id.Fonts:
		return nil, Addition{}, &Error{Code: CodeIdentityMismatch, Field: "fonts"}
	}

	var add Addition

	if e.cfg.Hook != nil {
		// A COPY OF ITS OWN: what the hook does to it is never what is applied or verified.
		if add, err = e.cfg.Hook.Launch(id.clone()); err != nil {
			return nil, Addition{}, ErrStartFailed
		}

		// AND WHAT IT ANSWERS IS COPIED before it is checked, so what is checked is what
		// is used, whatever the hook does with its own slices after.
		add = Addition{Args: slices.Clone(add.Args), Env: slices.Clone(add.Env),
			DocumentScripts: slices.Clone(add.DocumentScripts)}

		if err := checkAddition(add); err != nil {
			return nil, Addition{}, err
		}
	}

	if err := installPolicyIn(e.cfg.PolicyDir, e.proveDir, e.stateOwner, uid, gid, hosts); err != nil {
		e.cfg.Log.Warn("could not install the browser policy", "error", err)

		return nil, Addition{}, ErrInternal
	}

	// A POLICY CHROME CANNOT READ IS NO POLICY: read as Chrome's account would.
	if err := passable(e.cfg.PolicyDir, policyFile, uid, gid); err != nil {
		e.cfg.Log.Warn("the browser account cannot read the browser policy", "error", err)

		return nil, Addition{}, ErrInternal
	}

	launch, err := newLaunch()
	if err != nil {
		return nil, Addition{}, ErrInternal
	}

	// A NEW LAUNCH ENDS THE LAST ONE'S KEPT PACK, which a stop of this launch could not
	// name; a profile kept for a stop asked again goes only once the account is proved
	// empty, in prepare.
	e.dropKept()

	return &browser{id: id, learn: learn, uid: uid, gid: gid, launch: launch, exited: make(chan struct{}),
		reaped: make(chan struct{}), attached: map[string]string{}, ready: map[string]bool{},
		waiting: map[string]chan string{}, info: map[string]targetInfo{}, order: map[string]uint64{}}, add, nil
}

// prepare makes the launch's directory, its profile and a home of its own, and restores
// pack into the profile.
func (e *Engine) prepare(ctx context.Context, b *browser, pack io.Reader) error {
	if e.cfg.MicroVM {
		return e.prepareMicroVM(ctx, b, pack)
	}

	uid, gid := b.uid, b.gid

	if err := e.stateDir(); err != nil {
		e.cfg.Log.Warn("the browser state directory is not one the engine trusts", "error", err)

		return ErrInternal
	}

	if err := passable(e.cfg.State, "", uid, gid); err != nil {
		e.cfg.Log.Warn("the browser account cannot reach the browser state directory", "error", err)

		return ErrInternal
	}

	// NOTHING OF AN EARLIER LAUNCH RUNS ON BESIDE THIS ONE, as the same account, and only
	// then does a profile the last launch kept go: nothing is removed while a process of
	// the account may still be writing it.
	if err := e.accountEnded(uid); err != nil {
		e.cfg.Log.Warn("a process of the browser account is still running, so none starts", "error", err)

		return ErrInternal
	}

	// A KEPT LAUNCH GOES ONLY ONCE ITS OWN PROCESSES ARE PROVED ENDED, by its own handles
	// and its own account, whatever the account is now.
	if e.pending != nil && !e.processesEnded(ctx, e.pending) {
		return ErrInternal
	}

	e.dropPending(ctx)

	// NOTHING OF AN EARLIER LAUNCH IS LEFT FOR THIS ONE TO FIND: its Chrome runs as the
	// same account, and a profile that outlived its launch would be in reach.
	if err := e.sweep(ctx); err != nil {
		e.cfg.Log.Warn("an earlier launch could not be removed, so none starts", "error", ioClass(err))

		return ErrInternal
	}

	e.launches++
	b.dir = filepath.Join(e.cfg.State, launchPrefix+strconv.Itoa(e.launches))
	b.profile = filepath.Join(b.dir, "profile")
	b.home = filepath.Join(b.dir, "home")

	// ITS MODE IS SET, not left to the umask: the account must pass it.
	if err := os.Mkdir(b.dir, stateDirMode); err != nil || os.Chmod(b.dir, stateDirMode) != nil {
		e.cfg.Log.Warn("could not make a launch directory", "error", ioClass(err))

		return ErrInternal
	}

	// A HOME OF THE LAUNCH'S OWN, so nothing a session wrote there (a font, a font
	// configuration, a cache) reaches the next.
	for _, d := range []string{b.profile, b.home} {
		if err := os.Mkdir(d, profileDirMode); err != nil || os.Chown(d, int(uid), int(gid)) != nil {
			e.removeDir(ctx, b)

			return ErrInternal
		}
	}

	if pack == nil {
		return nil
	}

	root, err := os.OpenRoot(b.profile)
	if err != nil {
		e.removeDir(ctx, b)

		return ErrInternal
	}

	err = Unpack(pack, root, int(uid), int(gid))
	_ = root.Close()

	if err != nil {
		e.cfg.Log.Info("a profile pack was refused", "error", ioClass(err))
		e.removeDir(ctx, b)

		return packErr(err)
	}

	return nil
}

// launch starts the display and Chrome, prepares every page, and verifies the identity.
func (e *Engine) launch(ctx context.Context, b *browser, add Addition) (Started, error) {
	// THE ACCOUNT THE LAUNCH WAS PREPARED FOR, not looked up again: what owns its profile
	// and what a stop ends is what runs.
	cred := &syscall.Credential{Uid: b.uid, Gid: b.gid, Groups: []uint32{}}

	// A MICROVM'S DEVTOOLS PORT IS FIXED, below the ephemeral range, so no connection the guest
	// makes is ever given it first.
	if e.cfg.MicroVM && !fixedPort(e.cfg.DevToolsPort) {
		e.cfg.Log.Warn("a MicroVM's DevTools port is not a fixed one below the ephemeral range")

		return Started{}, ErrStartFailed
	}

	if err := e.makeLeaf(b); err != nil {
		e.cfg.Log.Warn("could not make the launch's cgroup", "error", ioClass(err))

		return Started{}, ErrStartFailed
	}

	var (
		display, xauth string
		err            error
	)

	if b.id.Mode == ModeHeadful {
		if display, xauth, err = e.startDisplay(ctx, b, cred); err != nil {
			e.cfg.Log.Warn("could not start the virtual display", "error", err)

			return Started{}, ErrStartFailed
		}
	}

	b.clock.mark(&b.steps.Display)

	if err := e.startChrome(ctx, b, add, cred, display, xauth); err != nil {
		e.cfg.Log.Warn("could not start the browser", "error", err)

		return Started{}, ErrStartFailed
	}

	loops, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b.cancel = cancel
	b.hub = newHub(b.cdp, e.cfg.Log)

	b.watchCommits(loops)

	b.loops.Go(func() { b.hub.run(loops) })
	b.loops.Go(func() { e.events(loops, b) })
	b.loops.Go(func() { b.keepSignInsNewest(loops) })

	// A BROWSER THAT ENDS ON ITS OWN ENDS ITS VIEWERS and its loops; the stop that
	// follows reaps it. ITS PIPE IS READ TO ITS END FIRST: what Chrome wrote before it
	// exited, its answer to a close among it, is still in the pipe, and a connection
	// closed under it would lose that answer and call a clean exit unclean.
	b.loops.Go(func() {
		select {
		case <-b.exited:
			b.hub.close()

			if !within(b.cdp.Done(), drainBound) {
				_ = b.cdp.Close()
			}

			cancel()
		case <-loops.Done():
		}
	})

	var v version

	vctx, vcancel := context.WithTimeout(ctx, e.firstStart(versionBound))
	defer vcancel()

	if err := b.cdp.Call(vctx, "", "Browser.getVersion", nil, &v); err != nil {
		e.cfg.Log.Warn("the browser did not answer", "error", err)

		return Started{}, ErrStartFailed
	}

	b.clock.mark(&b.steps.Answer)

	if err := e.devtoolsEndpoint(vctx, b); err != nil {
		e.cfg.Log.Warn("the browser did not say where DevTools is", "error", ioClass(err))

		return Started{}, ErrStartFailed
	}

	b.clock.mark(&b.steps.Port)

	if err := b.cdp.Call(vctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil); err != nil {
		return Started{}, ErrStartFailed
	}

	// A RECORDING LAUNCH ATTACHES WORKERS TOO (#1587), whose requests a page's fetch from one
	// names; they are given the Network domain and let run, nothing of a page's.
	filter := []map[string]any{{"type": "page"}}
	if b.rec != nil {
		filter = append(filter, map[string]any{"type": "worker"}, map[string]any{"type": "shared_worker"},
			map[string]any{"type": "service_worker"})
	}

	if err := b.cdp.Call(vctx, "", "Target.setAutoAttach", map[string]any{"autoAttach": true,
		"waitForDebuggerOnStart": true, "flatten": true, "filter": filter}, nil); err != nil {
		return Started{}, ErrStartFailed
	}

	verified, field, err := e.verify(ctx, b, v)
	if err != nil {
		e.cfg.Log.Warn("the identity could not be read from a page", "error", err)

		return Started{}, ErrStartFailed
	}

	if field != "" {
		return Started{}, &Error{Code: CodeIdentityMismatch, Field: field}
	}

	b.clock.mark(&b.steps.Page)

	return Started{Product: v.Product, Launch: b.launch, Identity: verified}, nil
}

// startDisplay starts Xvfb as the account on a display it chooses, admitting only the
// holder of the cookie, and answers its DISPLAY and the cookie's file.
func (e *Engine) startDisplay(ctx context.Context, b *browser, cred *syscall.Credential) (string, string, error) {
	cookie, err := xauthority()
	if err != nil {
		return "", "", err
	}

	xauth := filepath.Join(b.dir, "Xauthority")

	if err := e.writeCookie(ctx, b, xauth, cookie, cred); err != nil {
		return "", "", err
	}

	r, w, err := os.Pipe()
	if err != nil {
		return "", "", err
	}
	defer r.Close()

	size := b.id.displaySize()

	// ITS LIFE IS THE LAUNCH'S, not the request's that started it: teardown ends it.
	//nolint:gosec // G204: the configured Xvfb, with the engine's own arguments
	cmd := exec.CommandContext(context.WithoutCancel(ctx), e.cfg.Xvfb, "-displayfd", "3", "-auth", xauth,
		"-nolisten", "tcp", "-screen", "0", strconv.Itoa(size.Width)+"x"+strconv.Itoa(size.Height)+"x24")
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + b.home}
	cmd.Dir = b.home
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = e.attr(b, cred)

	err = cmd.Start()
	_ = w.Close()

	if err != nil {
		return "", "", err
	}

	b.xvfb = cmd

	line := make(chan string, 1)

	go func() {
		s, err := bufio.NewReader(io.LimitReader(r, maxDisplayLine)).ReadString('\n')
		if err != nil {
			s = ""
		}

		line <- s
	}()

	wait := time.NewTimer(e.firstStart(displayBound))
	defer wait.Stop()

	select {
	case s := <-line:
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 0 {
			return "", "", errors.New("guestbrowser: the display did not say which it is")
		}

		return ":" + strconv.Itoa(n), xauth, nil
	case <-wait.C:
		return "", "", errors.New("guestbrowser: the display did not start in time")
	}
}

// launchArgs is what Chrome is started with: its identity's switches, in a MicroVM the relay as
// its proxy, then the hook's, then its first page.
func (e *Engine) launchArgs(b *browser, add Addition) []string {
	args := b.id.chromeArgs(b.profile, e.cfg.DevToolsPort)

	// IN A MICROVM CHROME'S ONE WAY OUT is the engine's relay: its proxy names it; the loopback
	// stays direct, as Chrome keeps it by default (a loopback page loaded under a proxy nothing
	// served, measured 2026-12-09).
	if e.cfg.MicroVM {
		args = append(args, "--proxy-server=http://127.0.0.1:"+strconv.Itoa(e.cfg.EgressPort))
	}

	// A FRESH CONTAINER'S ONE WAY OUT is its deployment's gateway, where it names one: its container's
	// network reaches nothing else (#1031).
	if e.freshBoot && !e.cfg.MicroVM && e.cfg.Proxy != "" {
		// WEBRTC'S UDP NEVER GOES AROUND IT: Chrome sends none it cannot proxy.
		args = append(args, "--proxy-server="+e.cfg.Proxy, "--force-webrtc-ip-handling-policy=disable_non_proxied_udp")
	}

	args = append(args, add.Args...)

	return append(args, "about:blank")
}

// startChrome starts Chrome as the account, in the launch's own home, with its CDP pipe
// on fds 3 and 4.
func (e *Engine) startChrome(ctx context.Context, b *browser, add Addition, cred *syscall.Credential, display,
	xauth string,
) error {
	toChrome, ours, err := os.Pipe()
	if err != nil {
		return err
	}

	theirs, fromChrome, err := os.Pipe()
	if err != nil {
		_ = toChrome.Close()
		_ = ours.Close()

		return err
	}

	args := e.launchArgs(b, add)

	// ITS LIFE IS THE LAUNCH'S, not the request's that started it: a stop ends it.
	//nolint:gosec // G204: the configured Chrome, with the engine's own arguments and the hook's checked ones
	cmd := exec.CommandContext(context.WithoutCancel(ctx), e.cfg.Chrome, args...)
	cmd.Env = append(b.id.chromeEnv(b.home, display, xauth), add.Env...)
	cmd.Dir = b.home
	cmd.ExtraFiles = []*os.File{toChrome, fromChrome}
	cmd.SysProcAttr = e.attr(b, cred)

	err = cmd.Start()
	_ = toChrome.Close()
	_ = fromChrome.Close()

	if err != nil {
		_ = ours.Close()
		_ = theirs.Close()

		return err
	}

	b.chrome = cmd
	b.cdp = newCDP(theirs, ours)

	exited, lost, watchLost := child(cmd)
	b.lost = lost

	go b.observe(exited, watchLost)

	return nil
}

// errNotSubreaper is an engine asked for a MicroVM's launch that is not its launches' subreaper:
// what a launch left would go to the agent above it, which reaps nothing it did not start, and no
// stop could prove the launch ended.
var errNotSubreaper = errors.New("guestbrowser: the engine is not its launches' subreaper")

// ownDir proves dir, a clean absolute path, a directory owner owns that no other account may
// write, not reached through a link: the engine's own, in a MicroVM, which the agent made and
// whose ancestors it proved. Nor may the browser account change any directory above it, which
// would let it put another in its place. Nothing is made: a directory absent is the agent's
// failure, and refuses.
func ownDir(dir string, owner uint32, browser ids) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return errors.New("guestbrowser: " + dir + " is not a clean absolute path")
	}

	// NOT THROUGH A LINK ANYWHERE: each directory above it is one, as the agent proved it, and
	// what a link would lead to the agent never proved. No owner is read above it.
	for p := filepath.Dir(dir); p != "/"; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}

		if !info.IsDir() {
			return fmt.Errorf("guestbrowser: %s passes through what is not a directory: %w", dir, errUntrustedDir)
		}

		// ONLY THE BROWSER ACCOUNT'S OWN IDS ARE READ HERE, which its namespace maps: one it
		// owns, one its group may write, or one any account may write without its sticky bit.
		st, ok := info.Sys().(*syscall.Stat_t)
		perm := info.Mode().Perm()

		if !ok || st.Uid == browser.uid || (st.Gid == browser.gid && perm&0o020 != 0) ||
			(perm&0o002 != 0 && info.Mode()&fs.ModeSticky == 0) {
			return fmt.Errorf("guestbrowser: the browser account could change %s, above %s: %w", p, dir, errUntrustedDir)
		}
	}

	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || st.Uid != owner {
		return fmt.Errorf("guestbrowser: %s is not a directory the engine's account owns: %w", dir, errUntrustedDir)
	}

	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("guestbrowser: %s may be written by another account: %w", dir, errUntrustedDir)
	}

	return nil
}

// errNotEngineNamespace is a MicroVM's engine not in the namespace its agent makes it: root, or
// a user namespace mapping anything but its own account and the browser account's, each to
// itself.
var errNotEngineNamespace = errors.New("guestbrowser: the engine is not in the namespace a MicroVM's agent makes it")

// proveNamespace proves a MicroVM's engine runs in the namespace its agent makes it, and records
// it, with its own account as the owner of its state and policy: refused for root, or for a user
// namespace whose maps are not exactly the engine's own account and the browser account's, each
// to itself, neither root's nor the overflow id (ADR-057). Only the agent makes that namespace
// (two lines of ids, neither the writer's own alone, need privilege over both in the namespace
// above), and in no other may the engine trust what it leaves to the agent.
func (e *Engine) proveNamespace() error {
	uidMap, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return err
	}

	gidMap, err := os.ReadFile("/proc/self/gid_map")
	if err != nil {
		return err
	}

	overflowUID, err := readID("/proc/sys/kernel/overflowuid")
	if err != nil {
		return err
	}

	overflowGID, err := readID("/proc/sys/kernel/overflowgid")
	if err != nil {
		return err
	}

	// THE MAPS' SHAPE FIRST, so an engine outside its agent's namespace is refused as such
	// whatever its accounts are.
	self, overflow := ids{uint32(os.Geteuid()), uint32(os.Getegid())}, ids{overflowUID, overflowGID}
	if !identityPair(string(uidMap), self.uid, self.uid, overflow.uid) ||
		!identityPair(string(gidMap), self.gid, self.gid, overflow.gid) {
		return errNotEngineNamespace
	}

	buid, bgid, err := e.account()
	if err != nil {
		return fmt.Errorf("guestbrowser: the browser account: %w", err)
	}

	browser := ids{buid, bgid}
	if err := engineMaps(string(uidMap), string(gidMap), self, browser, overflow); err != nil {
		return err
	}

	e.stateOwner, e.browser, e.namespaced = self.uid, browser, true

	return nil
}

// ids is an account's uid and gid.
type ids struct{ uid, gid uint32 }

// readID reads one id, as a /proc/sys/kernel file holds it.
func readID(path string) (uint32, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}

	id, err := strconv.ParseUint(strings.TrimSuffix(string(raw), "\n"), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("guestbrowser: %s holds %q", path, raw)
	}

	return uint32(id), nil
}

// engineMaps judges a user namespace's maps for an engine running as self, beside the browser
// account: each map exactly the two, each to itself, the two different, neither root's nor the
// overflow id.
func engineMaps(uidMap, gidMap string, self, browser, overflow ids) error {
	if self.uid == browser.uid || self.gid == browser.gid ||
		!identityPair(uidMap, self.uid, browser.uid, overflow.uid) || !identityPair(gidMap, self.gid, browser.gid, overflow.gid) {
		return errNotEngineNamespace
	}

	return nil
}

// identityPair says whether a map is exactly two lines, each one id to itself, the ids a and b,
// neither root's nor overflow.
func identityPair(m string, a, b, overflow uint32) bool {
	lines := strings.Split(strings.TrimSuffix(m, "\n"), "\n")
	if len(lines) != 2 {
		return false
	}

	var seen []uint64

	for _, line := range lines {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != f[1] || f[2] != "1" {
			return false
		}

		id, err := strconv.ParseUint(f[0], 10, 32)
		if err != nil || id == 0 || id == uint64(overflow) || strconv.FormatUint(id, 10) != f[0] {
			return false
		}

		seen = append(seen, id)
	}

	return slices.Contains(seen, uint64(a)) && slices.Contains(seen, uint64(b))
}

// devtoolsEndpoint finds where Chrome's DevTools listens: in a MicroVM, its fixed port, proved its
// pipe's Chrome's (provePort); elsewhere, as Chrome writes it in its DevToolsActivePort.
func (e *Engine) devtoolsEndpoint(ctx context.Context, b *browser) error {
	if e.cfg.MicroVM {
		return e.provePort(ctx, b)
	}

	return e.readPortFile(ctx, b)
}

// makeLeaf makes b's leaf of the delegated subtree, where there is one (a MicroVM's, or a
// Firecracker guest's own unit's, #2156); elsewhere it makes nothing.
// The leaf is named for the launch, which no other launch shares. It refuses unless the engine
// is a child subreaper, as ServeOn makes it.
func (e *Engine) makeLeaf(b *browser) error {
	if e.cfg.Launches == "" {
		return nil
	}

	// THE KERNEL WRITES AN INT THROUGH THE POINTER, so the call is the syscall itself, which
	// keeps what the pointer names in place for its length (unsafe.Pointer's rule for Syscall).
	var subreaper int32
	if _, _, errno := unix.Syscall(unix.SYS_PRCTL, unix.PR_GET_CHILD_SUBREAPER,
		uintptr(unsafe.Pointer(&subreaper)), 0); errno != 0 {
		return errno
	}

	if subreaper == 0 {
		return errNotSubreaper
	}

	cg, err := guestcgroup.NewLaunch(e.cfg.Launches, b.launch)
	if err != nil {
		return err
	}

	b.cg = cg

	return nil
}

// attr is how a process of b's launch is started as cred: in a group of its own, killed with
// the engine. Given a leaf it starts in a session of its own instead, so nothing of it shares
// the engine's session or its terminal; a session's leader leads a group of its own too, which
// signalGroup's kill reaches (a group asked as well is refused, as setpgid always is of a
// session's leader). And it is cloned into the launch's leaf, so it is never outside it.
func (e *Engine) attr(b *browser, cred *syscall.Credential) *syscall.SysProcAttr {
	if b.cg == nil {
		return &syscall.SysProcAttr{Credential: cred, Setpgid: true, Pdeathsig: syscall.SIGKILL}
	}

	return &syscall.SysProcAttr{Credential: cred, Setsid: true, Pdeathsig: syscall.SIGKILL,
		UseCgroupFD: true, CgroupFD: b.cg.FD()}
}

// leafEnded ends whatever still runs in b's leaf, reaps what that left the engine until the leaf
// is charged for nothing, and removes the leaf, which the kernel refuses while anything of it
// runs (ADR-057): nothing of the launch runs, and nothing of it is left unreaped. Without a leaf
// it is true at once. A leaf not proved so is kept for a stop asked again. Its bound is its
// own, not the request's: a stop finishes what it began even once the request that asked for it
// is gone.
func (e *Engine) leafEnded(ctx context.Context, b *browser) bool {
	if b.cg == nil {
		return true
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killBound)
	defer cancel()

	if err := b.cg.End(ctx); err != nil {
		e.cfg.Log.Warn("the launch's cgroup could not be emptied", "error", ioClass(err))

		return false
	}

	// WHAT THE LAUNCH LEFT IS REAPED before its leaf goes: a zombie runs nothing, but stays
	// charged to the launches' pids.max until it is reaped (measured 2026-12-09), and its
	// parent, once the launch's processes are gone, is the engine. A leaf reads unpopulated a
	// moment before its last process can be waited for (the kernel leaves the cgroup before it
	// notifies its parent), so the reap goes on until the leaf is charged for nothing.
	if err := b.cg.Reap(ctx, e.reapOrphans); err != nil {
		e.cfg.Log.Warn("what the launch left could not be reaped", "error", ioClass(err))

		return false
	}

	if err := b.cg.Remove(); err != nil {
		e.cfg.Log.Warn("the launch's cgroup could not be removed", "error", ioClass(err))

		return false
	}

	b.cg = nil

	return true
}

// reapExited reaps every child of the process that has exited, and returns once none that
// has is left. It is asked only once a launch's own Chrome and display are reaped, so what it
// reaps is only what those left behind, which came to the engine as their subreaper: the
// engine starts nothing but a launch's processes and, in a MicroVM, its helpers, which is what
// makes a wait for any child safe wherever its launches have leaves. A helper is asked for the same
// way, after its own run is reaped, and so runs only while no launch's process is unreaped
// (prepare before Xvfb, save and removal after Chrome and its display are reaped): a helper
// beside Chrome would let this reap what Chrome's watch waits on.
func reapExited() {
	for {
		var ws unix.WaitStatus

		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil || pid <= 0 {
			return
		}
	}
}

// firstStart is the bound d a launch's display or Chrome is given to come up, to be set up, or to
// verify its identity, or the engine's FirstStart where that is longer.
func (e *Engine) firstStart(d time.Duration) time.Duration { return max(d, e.cfg.FirstStart) }

// readPortFile reads Chrome's DevToolsActivePort, which names its loopback port and the
// browser target's path, once Chrome has written it.
func (e *Engine) readPortFile(ctx context.Context, b *browser) error {
	// IN A MICROVM THE PROFILE IS THE BROWSER ACCOUNT'S, which the engine cannot read, and no
	// helper runs beside Chrome: Chrome's DevTools endpoint is found another way there.
	if e.cfg.MicroVM {
		return errNoPortFile
	}

	ctx, cancel := context.WithTimeout(ctx, e.firstStart(portFileBound))
	defer cancel()

	for {
		data, err := regularfile.ReadFile(filepath.Join(b.profile, portFileName), maxPortFile,
			regularfile.Options{NoFollow: true})
		if err == nil {
			port, path, ok := parsePortFile(string(data))
			if ok {
				b.port, b.path = port, path

				return nil
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		wait := time.NewTimer(verifyPoll)

		select {
		case <-ctx.Done():
			wait.Stop()

			return ctx.Err()
		case <-wait.C:
		}
	}
}

// parsePortFile reads "port\npath\n".
func parsePortFile(s string) (int, string, bool) {
	portText, rest, ok := strings.Cut(s, "\n")
	if !ok {
		return 0, "", false
	}

	port, err := strconv.Atoi(portText)
	path := strings.TrimSuffix(rest, "\n")

	return port, path, err == nil && port > 0 && port < 65536 && validBrowserPath(path)
}

// targetInfo is the parts of a TargetInfo the engine reads.
type targetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	URL      string `json:"url"`
	Title    string `json:"title"`
}

// clipped is t with its address and title clipped as the live view shows them, so a
// page's text is held at its bound wherever it is kept.
func (t targetInfo) clipped() targetInfo {
	t.URL, t.Title = clip(t.URL), clip(t.Title)

	return t
}

// events handles the browser's events until its connection ends. What a page's
// lifetime is (attached, gone) is recorded here, in the order Chrome said it, so a
// page's preparation, which runs apart, never publishes a page already gone.
func (e *Engine) events(ctx context.Context, b *browser) {
	// THE FRAMES' ACKNOWLEDGEMENTS THIS LOOP STARTED END BEFORE IT DOES: it alone adds
	// them, so it alone waits for them.
	defer b.hub.acks.Wait()

	for ev := range b.cdp.Events() {
		switch ev.Method {
		case "Target.attachedToTarget":
			var p struct {
				SessionID  string     `json:"sessionId"`
				TargetInfo targetInfo `json:"targetInfo"`
				Waiting    bool       `json:"waitingForDebugger"`
			}

			if json.Unmarshal(ev.Params, &p) != nil || p.SessionID == "" || p.TargetInfo.TargetID == "" {
				continue
			}

			b.attachMu.Lock()

			// THE ENGINE'S OWN SECOND SESSION ON A PAGE, which its sign-ins are taken on (#2452), is no
			// page of its own.
			if s, ok := b.attached[p.TargetInfo.TargetID]; ok && s != p.SessionID && p.TargetInfo.Type == "page" {
				b.attachMu.Unlock()

				continue
			}

			b.attaches++
			b.attached[p.TargetInfo.TargetID] = p.SessionID
			b.info[p.TargetInfo.TargetID] = p.TargetInfo.clipped()
			b.order[p.TargetInfo.TargetID] = b.attaches
			b.attachMu.Unlock()

			// NOTHING NEW ONCE THE LAUNCH IS ENDING: its loops are being joined.
			if ctx.Err() != nil {
				continue
			}

			if recordedChild(p.TargetInfo.Type) {
				if p.TargetInfo.Type == "iframe" {
					b.hub.frameAttached(p.SessionID, ev.Session)
				}

				b.loops.Go(func() { e.setupWorker(ctx, b, p.SessionID, p.TargetInfo.Type == "iframe", p.Waiting) })

				continue
			}

			b.loops.Go(func() { e.setupPage(ctx, b, p.SessionID, p.TargetInfo, p.Waiting) })
		case "Network.requestWillBeSent", "Network.responseReceived", "Network.loadingFailed",
			"Network.loadingFinished", "Network.webSocketCreated", "Network.webSocketHandshakeResponseReceived",
			"Network.webSocketClosed":
			b.recordNetwork(ev)
		case "Target.detachedFromTarget":
			var p struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.SessionID != "" {
				b.forget(ctx, "", p.SessionID)
			}
		case "Target.targetDestroyed":
			var p struct {
				TargetID string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.TargetID != "" {
				b.forget(ctx, p.TargetID, "")
			}
		case "Target.targetInfoChanged":
			var p struct {
				TargetInfo targetInfo `json:"targetInfo"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.TargetInfo.Type == "page" {
				b.changed(p.TargetInfo)
			}
		case "Page.screencastFrame":
			b.hub.onFrame(ctx, ev.Session, ev.Params, ev.Frame)
		}
	}
}

// changed is a target's new address or title: kept for its page's publishing, and told
// to the live view, in one step under attachMu, so a page published at the same time is
// published with it.
func (b *browser) changed(info targetInfo) {
	b.attachMu.Lock()
	defer b.attachMu.Unlock()

	if _, ok := b.attached[info.TargetID]; ok {
		b.info[info.TargetID] = info.clipped()
	}

	b.hub.updatePage(info.TargetID, info.URL, info.Title)
}

// observe tells the launch its Chrome exited, by its watch or, once that is lost, by the
// wait on Chrome's own handle, whenever that answers: a Chrome that exits by itself is
// never left reported running. A reap the launch made first ends it.
func (b *browser) observe(exited, watchLost <-chan struct{}) {
	select {
	case <-exited:
		close(b.exited)
	case <-watchLost:
		<-b.chromeWait.start(b.chrome, b.reap)

		// TOLD ONLY ON A STATUS: a wait that failed proved no exit.
		if reaped, _ := b.chromeWait.result(); reaped { //nolint:errcheck // only whether it was reaped is told
			close(b.exited)
		}
	case <-b.reaped:
	}
}

// watchCommits makes a commit of a page's main frame a new document, whatever its
// address, from the moment the reader reads it: input for the last document is dropped
// from then, not from when the events loop reaches it.
//
// A FRAME IS STAMPED WITH ITS DOCUMENT AS IT IS READ, too: read before a commit, it is the
// last document's pixels, whenever the events loop reaches it.
func (b *browser) watchCommits(ctx context.Context) {
	b.cdp.tellOnRead(func(ev *cdpEvent) {
		// A SIGN-IN SESSION GONE IS KNOWN AS IT IS READ, before a command written after it is decided on.
		if ev.Method == "Target.detachedFromTarget" {
			var p struct {
				SessionID string `json:"sessionId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.SessionID != "" {
				b.hub.sessionDetached(p.SessionID)
			}

			return
		}

		if ev.Method == "Page.screencastFrame" {
			ev.Frame = b.hub.frameDocOf(ev.Session)

			return
		}

		switch ev.Method {
		case "Page.javascriptDialogOpening":
			b.hub.dialogOpened(ev.Session, ev.Params)

			return
		case "Page.javascriptDialogClosed":
			b.hub.dialogClosed(ev.Session)

			return
		case "FedCm.dialogShown":
			b.hub.accountsAsked(ev.Session, ev.Params)

			return
		case "FedCm.dialogClosed":
			b.hub.accountsClosed(ev.Session, ev.Params)

			return
		case "Fetch.requestPaused":
			b.answerSignInRead(ctx, b.hub.documentAsked, ev)

			return
		case "Fetch.authRequired":
			b.answerSignInRead(ctx, b.hub.challenged, ev)

			return
		case "Page.frameStartedNavigating":
			var p struct {
				FrameID  string `json:"frameId"`
				LoaderID string `json:"loaderId"`
				Type     string `json:"navigationType"`
			}

			// ONE WITHIN A DOCUMENT, back in its history or not, asks for none and commits none.
			if json.Unmarshal(ev.Params, &p) == nil && p.FrameID != "" && p.Type != "sameDocument" &&
				p.Type != "historySameDocument" {
				b.hub.navigating(ev.Session, p.FrameID, p.LoaderID)
			}

			return
		case "Page.frameDetached", "Page.frameStoppedLoading":
			var p struct {
				FrameID string `json:"frameId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.FrameID != "" {
				if ev.Method == "Page.frameStoppedLoading" {
					b.hub.loadStopped(ev.Session, p.FrameID)
				} else {
					b.hub.frameCommitted(ev.Session, p.FrameID, false, "", "")
				}
			}

			return
		}

		if strings.HasPrefix(ev.Method, "Network.") {
			ev.Armed = b.recording.Load()

			return
		}

		// A FIRST PAINT, read in its place among the frames (#2191): the hub holds it to its page's
		// main frame, which the commit before it named.
		if ev.Method == "Page.lifecycleEvent" && ev.Session != "" {
			var p struct {
				FrameID  string `json:"frameId"`
				LoaderID string `json:"loaderId"`
				Name     string `json:"name"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.Name == "firstPaint" {
				b.hub.painted(ev.Session, p.FrameID, p.LoaderID)
			}

			return
		}

		if ev.Method != "Page.frameNavigated" || ev.Session == "" {
			return
		}

		var p struct {
			Frame struct {
				ID       string `json:"id"`
				ParentID string `json:"parentId"`
				LoaderID string `json:"loaderId"`
				URL      string `json:"url"`
			} `json:"frame"`
			Type string `json:"type"`
		}

		// A DOCUMENT RESTORED FROM THE BACK-FORWARD CACHE has painted, and says no first paint again.
		if json.Unmarshal(ev.Params, &p) != nil {
			return
		}

		if p.Frame.ParentID == "" {
			b.hub.navigated(ev.Session, p.Frame.ID, p.Frame.LoaderID, p.Type == "BackForwardCacheRestore")
		}

		// AFTER ITS PAGE IS THE NEW DOCUMENT'S: a sign-in it shows is answered by reloading that one.
		// ONE RESTORED FROM HISTORY is no 401 page, whatever its address. It names another loader than its start did,
		// and comes after its load was said to have stopped (measured 2026-12-29, Chrome 159), so it ends no load
		// begun since.
		if p.Type == "BackForwardCacheRestore" {
			p.Frame.URL = ""
		}

		b.hub.frameCommitted(ev.Session, p.Frame.ID, p.Frame.ParentID == "", p.Frame.URL, p.Frame.LoaderID)
	})
}

// answerSignInRead sends the command read says answers ev, apart from the reader, which waits on no
// call. The events loop, which ends after the reader's last event, keeps the launch's loops from
// being joined before it.
func (b *browser) answerSignInRead(ctx context.Context, read func(string, json.RawMessage) (signInCall, bool),
	ev *cdpEvent) {
	call, ok := read(ev.Session, ev.Params)
	if !ok {
		return
	}

	b.loops.Go(func() {
		_ = b.hub.deliver(ctx, call) //nolint:errcheck // a request already over, or a browser that is
	})
}

// joinSignIns gives page target, whose own session is page, a sign-in session of the engine's, unless
// the page has been attached anew since: what is taken is then that one's.
func (b *browser) joinSignIns(ctx context.Context, page, target string) error {
	b.attachMu.Lock()

	if b.attached[target] != page {
		b.attachMu.Unlock()

		return nil
	}

	s, old, left := b.hub.ownSignIns(page, target)
	b.attachMu.Unlock()

	b.hub.leaveSignIns(ctx, old, left)

	return b.hub.takeSignIns(ctx, s)
}

// signInsGone forgets the sign-ins of the page whose own session is page, and leaves the sessions they
// were taken on: a page that is still there would have a request held on one wait for ever.
func (b *browser) signInsGone(ctx context.Context, page string) {
	if left := b.hub.signInsGone(page); len(left) > 0 {
		b.loops.Go(func() { b.hub.leaveSignIns(ctx, page, left) })
	}
}

// keepSignInsNewest joins every page's sign-ins again while an application is connected, so an
// application that answers them, whose session is then the older, is told of them and the engine is
// not.
func (b *browser) keepSignInsNewest(ctx context.Context) {
	tick := time.NewTicker(signInRejoin)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// EACH APART, so a page slow to answer keeps no other behind an application.
			for _, target := range b.hub.signInPages(b.clients.Load() > 0) {
				b.loops.Go(func() {
					jctx, cancel := context.WithTimeout(ctx, castCallBound)
					defer cancel()

					_ = b.hub.rejoinSignIns(jctx, target) //nolint:errcheck // a page gone, or the one it had stays
				})
			}
		}
	}
}

// reap says the launch's Chrome is reaped, once however often it is said: a wait that
// failed leaves the process unreaped to exec, and a second stop waits again.
func (b *browser) reap() { b.reapedOnce.Do(func() { close(b.reaped) }) }

// forget is a page gone, by its target or by its session: its records go with it, and
// it leaves the live view in the same step, under attachMu, so a preparation finishing
// at the same time can never add it back.
func (b *browser) forget(ctx context.Context, target, session string) {
	b.attachMu.Lock()
	defer b.attachMu.Unlock()

	if target == "" {
		for t, s := range b.attached {
			if s == session {
				target = t
			}
		}
	}

	// A PAGE GONE BEFORE IT WAS LISTED is known to the live view by its session alone.
	gone := b.attached[target]

	if s, ok := b.attached[target]; ok && (session == "" || s == session) {
		delete(b.attached, target)
		delete(b.ready, target)
		delete(b.info, target)
		delete(b.order, target)
		b.signInsGone(ctx, s)
	}

	if session != "" {
		b.hub.removePage(session, "")
	} else {
		b.hub.removePage(gone, target)
	}
}

// pageStep is one command a page is given before it runs.
type pageStep struct {
	method string
	params any
}

// setupPage gives an attached page what every page gets before it runs: its page
// events, which a screencast needs, the hook's scripts and a compact device's
// emulation, its lifecycle events best-effort (#2191), and then lets it run. A page any of that failed for is closed rather than
// let run with less than the identity, and is never shown to a viewer.
func (e *Engine) setupPage(ctx context.Context, b *browser, session string, info targetInfo, waiting bool) {
	steps := []pageStep{{"Page.enable", nil}}

	// A RECORDING LAUNCH'S PAGE GIVES ITS NETWORK EVENTS AND ITS CHILDREN (#1587), best-effort and
	// before anything of the identity, so a page whose recording failed still runs with all of
	// its identity; a page's network events are not what Runtime.enable is, and no page can see them.
	if b.rec != nil {
		e.recordTarget(ctx, b, session, true)
	}

	for _, s := range b.scripts {
		steps = append(steps, pageStep{"Page.addScriptToEvaluateOnNewDocument",
			map[string]any{"source": s, "runImmediately": true}})
	}

	if em := b.id.emulated(); em != nil {
		steps = append(steps,
			pageStep{"Emulation.setDeviceMetricsOverride", map[string]any{"width": em.viewport.Width,
				"height": em.viewport.Height, "deviceScaleFactor": em.scale, "mobile": false,
				"screenWidth": em.screen.Width, "screenHeight": em.screen.Height}},
			pageStep{"Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true, "maxTouchPoints": em.touch}},
		)
	}

	prepared := true

	sctx, cancel := context.WithTimeout(ctx, e.firstStart(setupBound))

	for _, s := range steps {
		if err := b.cdp.Call(sctx, session, s.method, s.params, nil); err != nil {
			prepared = false

			break
		}
	}

	// ITS LIFECYCLE EVENTS, best-effort (#2191): a page's first paint after its commit releases its
	// held frame, which Chrome says only once they are enabled, and nothing a page runs sees them; a
	// page without them has its held frames take input at the cap, and runs all the same.
	if prepared {
		if err := b.cdp.Call(sctx, session, "Page.setLifecycleEventsEnabled", map[string]any{"enabled": true},
			nil); err != nil && ctx.Err() == nil && !closedChan(b.cdp.Done()) {
			e.cfg.Log.Warn("a page's lifecycle events were not enabled: its live view's held frames take input at "+
				"their cap", "error", err)
		}
	}

	// ITS SIGN-INS, best-effort and before it asks for its first document (#2452): a page without them
	// has Chrome's own window for one, which the live view says takes the page's input.
	if prepared {
		if err := b.joinSignIns(sctx, session, info.TargetID); err != nil && ctx.Err() == nil &&
			!closedChan(b.cdp.Done()) {
			e.cfg.Log.Warn("a page's sign-ins are not taken: Chrome's own window for one takes the page's input",
				"error", err)
		}

		// ITS ACCOUNTS' WINDOWS, best-effort as well: Chrome tells of one already open, too.
		if err := e.takeAccounts(sctx, b, session); err != nil && ctx.Err() == nil && !closedChan(b.cdp.Done()) {
			e.cfg.Log.Warn("a page's choices of account are not taken: Chrome's own window for one takes the page's input",
				"error", err)
		}
	}

	cancel()

	// A FRESH BOUND for what follows, whatever the steps took of theirs.
	rctx, rcancel := context.WithTimeout(ctx, e.firstStart(setupBound))
	defer rcancel()

	if prepared && waiting {
		prepared = b.cdp.Call(rctx, session, "Runtime.runIfWaitingForDebugger", nil, nil) == nil
	}

	if !prepared {
		b.signInsGone(ctx, session)
		e.unprepared(ctx, b, session, info.TargetID)

		return
	}

	b.attachMu.Lock()
	defer b.attachMu.Unlock()

	if b.attached[info.TargetID] != session {
		b.signInsGone(ctx, session)

		return
	}

	b.ready[info.TargetID] = true

	if ch, ok := b.waiting[info.TargetID]; ok {
		ch <- session
		delete(b.waiting, info.TargetID)
	}

	// PUBLISHED AS CHROME LAST SAID IT IS, not as it was when it attached, and in its
	// place by when it attached, not when its preparation ended.
	latest := b.info[info.TargetID]
	b.hub.addPageAt(b.order[info.TargetID], session, info.TargetID, latest.URL, latest.Title)
}

// unprepared ends a page that could not be prepared. A page that might run without its
// identity is closed; one already gone, as a page closed while it was being prepared
// is, needs nothing; and one that can be neither closed nor shown gone ends its
// browser, since nothing runs with less than it was promised. Each step has a bound of
// its own, whatever the preparation spent of its.
func (e *Engine) unprepared(ctx context.Context, b *browser, session, target string) {
	// A BROWSER ENDING, OR A PAGE ALREADY GONE, IS NOTHING TO END: the preparation
	// failed because it went.
	b.attachMu.Lock()
	current := b.attached[target] == session
	b.attachMu.Unlock()

	select {
	case <-b.cdp.Done():
		return
	default:
	}

	if ctx.Err() != nil || !current {
		return
	}

	if callBoundedErr(ctx, b.cdp, "", "Target.closeTarget", map[string]any{"targetId": target}, setupBound) == nil {
		e.cfg.Log.Info("a page could not be prepared, so it was closed")

		return
	}

	var targets struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}

	if callResult(ctx, b.cdp, "", "Target.getTargets", nil, &targets) == nil &&
		!slices.ContainsFunc(targets.TargetInfos, func(t targetInfo) bool { return t.TargetID == target }) {
		e.cfg.Log.Info("a page closed while it was being prepared")

		return
	}

	e.cfg.Log.Warn("a page could not be prepared or closed, so its browser was ended")

	_ = b.cdp.Close()
}

// sessionFor waits for target's session, once its page is prepared.
func (b *browser) sessionFor(ctx context.Context, target string) (string, error) {
	b.attachMu.Lock()

	if b.ready[target] {
		s := b.attached[target]
		b.attachMu.Unlock()

		return s, nil
	}

	ch := make(chan string, 1)
	b.waiting[target] = ch
	b.attachMu.Unlock()

	select {
	case s := <-ch:
		return s, nil
	case <-ctx.Done():
		b.attachMu.Lock()
		delete(b.waiting, target)
		b.attachMu.Unlock()

		return "", ctx.Err()
	}
}

// verify opens the engine's own page on the guest's loopback and reads the identity
// back from it and from the request Chrome sent for it, answering the identity it held
// the launch to and the first field that differs. A launch that learns is held to its
// own identity with the guest fields as Chrome and the page reported them, which must
// be ones an identity may pin: a value Validate refuses is that field's mismatch.
func (e *Engine) verify(ctx context.Context, b *browser, v version) (Identity, string, error) {
	ctx, cancel := context.WithTimeout(ctx, e.firstStart(verifyBound))
	defer cancel()

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return Identity{}, "", err
	}

	// A PATH OF THE VERIFICATION'S OWN, so the header compared is the one Chrome sent for
	// this page, and only the first.
	token, err := newLaunch()
	if err != nil {
		_ = l.Close()

		return Identity{}, "", err
	}

	pagePath := "/" + token

	var (
		headerMu sync.Mutex
		header   *string
	)

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == pagePath {
				headerMu.Lock()
				if header == nil {
					h := r.Header.Get("Accept-Language")
					header = &h
				}
				headerMu.Unlock()
			}

			w.Header().Set("Content-Type", "text/html; charset=utf-8")

			if _, err := io.WriteString(w, "<!doctype html><title>"+verifyPageTitle+"</title>"); err != nil {
				return
			}
		}),
		ReadHeaderTimeout: cdpHeaderBound,
	}

	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			e.cfg.Log.Info("the verification page stopped serving", "error", err)
		}
	}()
	defer srv.Close()

	url := "http://" + l.Addr().String() + pagePath

	var created struct {
		TargetID string `json:"targetId"`
	}

	if err := b.cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": url}, &created); err != nil {
		return Identity{}, "", err
	}

	defer callBounded(context.WithoutCancel(ctx), b.cdp, "", "Target.closeTarget",
		map[string]any{"targetId": created.TargetID})

	session, err := b.sessionFor(ctx, created.TargetID)
	if err != nil {
		return Identity{}, "", err
	}

	if err := awaitReady(ctx, b.cdp, session, url); err != nil {
		return Identity{}, "", err
	}

	var o observed
	if err := evaluate(ctx, b.cdp, session, observeScript, &o); err != nil {
		return Identity{}, "", err
	}

	headerMu.Lock()
	defer headerMu.Unlock()

	if e.observedBy != nil {
		sent := ""
		if header != nil {
			sent = *header
		}

		e.observedBy(v, o, sent)
	}

	// WHAT A LAUNCH THAT LEARNS IS HELD TO is its own identity with the guest's fields
	// as this one reading reported them: never read twice, so the verification below is
	// of the same values the answer carries.
	want := b.id
	if b.learn {
		want = b.id.learned(v, o, b.id.Fonts)

		if err := want.Validate(); err != nil {
			e, ok := errors.AsType[*Error](err)
			if !ok {
				return Identity{}, "", err
			}

			return Identity{}, e.Field, nil
		}
	}

	if field := want.mismatch(v, o); field != "" {
		return Identity{}, field, nil
	}

	if header == nil || *header != acceptLanguage(want.Languages) {
		return Identity{}, "languages", nil
	}

	return want, "", nil
}

// Probe opens p's URL in a page of launch's running browser and answers whether its
// profile is signed in (#1032). It holds the engine's operation for its length, so a stop
// asked meanwhile is answered busy and asked again, and never ends the browser under it.
func (e *Engine) Probe(ctx context.Context, launch string, p Probe) (ProbeAnswer, error) {
	if !e.op.TryLock() {
		return ProbeAnswer{}, ErrBusy
	}
	defer e.op.Unlock()

	b, err := e.runningLaunch(launch)
	if err != nil {
		return ProbeAnswer{}, err
	}

	return runProbe(ctx, b.cdp, b.sessionFor, p), nil
}

// runningLaunch is launch's running browser, or ErrNotRunning. Its caller holds e.op.
func (e *Engine) runningLaunch(launch string) (*browser, error) {
	e.mu.Lock()
	b, stopping := e.cur, e.stopping
	e.mu.Unlock()

	if b == nil || b.launch != launch || stopping {
		return nil, ErrNotRunning
	}

	select {
	case <-b.exited:
		return nil, ErrNotRunning
	default:
	}

	return b, nil
}

const (
	// passkeyWait is how soon each request must be answered to be refused at once, where 3 to 13 ms
	// were measured: later, a dialog may have taken a person's input and closed again.
	passkeyWait = 2 * time.Second
	// passkeyFocusWait is how long the page is given to have the focus.
	passkeyFocusWait = 5 * time.Second
)

// passkeyScript makes one request, of the kind formatted in, and answers what it was told: the
// error's name, or a word of its own. A page a request could be refused for its own sake (no focus,
// no secure context, no API), before it or after, says so: the same NotAllowedError would name
// Chrome's filter and prove nothing of it. One not answered in time is waiting, and is aborted and
// its end seen, so Chrome's dialog closes and nothing is ever made of it.
const passkeyScript = `(async () => {
  const ready = () => isSecureContext && document.hasFocus() && !!window.PublicKeyCredential;
  if (!ready()) return "unready";
  const challenge = new Uint8Array(32), id = new Uint8Array(16), rp = location.hostname;
  const stop = new AbortController(), signal = stop.signal;
  const asks = {
    create: () => navigator.credentials.create({signal, publicKey: {challenge, rp: {name: "billet", id: rp},
      user: {id, name: "billet", displayName: "billet"}, pubKeyCredParams: [{type: "public-key", alg: -7}]}}),
    get: () => navigator.credentials.get({signal, publicKey: {challenge, rpId: rp}}),
  };
  const late = (ms) => new Promise((done) => setTimeout(() => done("waiting"), ms));
  const wait = %[2]d, began = performance.now();
  const asked = asks[%[1]q]().then(() => "satisfied", (e) => String(e.name))
    .then((told) => told !== "satisfied" && performance.now() - began >= wait ? "waiting" : told);
  const said = await Promise.race([asked, late(wait)]);
  if (said === "waiting") {
    stop.abort();
    const end = await Promise.race([asked, late(wait).then(() => "unsettled")]);
    if (end !== "waiting") return end;
  }
  else if (!ready()) return "unready";
  return said;
})()`

// askPasskey makes one passkey request of the kind what in session, as a person's click would
// (Chrome is told of a gesture), once its page has the focus. One left waiting is asked once more:
// a Chrome that had not yet read what the first needed is quick by the second, and a dialog is not.
func askPasskey(ctx context.Context, c cdpCaller, session, what string) (string, error) {
	until := time.Now().Add(passkeyFocusWait)

	for again := true; ; {
		var said string

		err := evaluateWith(ctx, c, session, map[string]any{"userGesture": true,
			"expression": fmt.Sprintf(passkeyScript, what, passkeyWait.Milliseconds())}, &said)
		switch {
		case err != nil:
			return "", err
		case said == "unsettled":
			return "", errors.New("guestbrowser: a passkey request did not end when it was aborted")
		case said == "waiting" && again:
			again = false
		case said == passkeyUnready && time.Now().Before(until):
			sleepCtx(ctx, verifyPoll)
		default:
			return said, nil
		}
	}
}

// Passkeys asks launch's browser for a passkey from a page of the engine's own and answers whether
// it was refused (#2452). The page is served on the guest's loopback and named localhost, a secure
// context whose name a passkey may be asked for, which an address's is not. It holds the engine's
// operation, as a probe does.
func (e *Engine) Passkeys(ctx context.Context, launch string) (PasskeyAnswer, error) {
	if !e.op.TryLock() {
		return "", ErrBusy
	}
	defer e.op.Unlock()

	b, err := e.runningLaunch(launch)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, passkeyBound-probeCloseBound)
	defer cancel()

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")

			_, _ = io.WriteString(w, "<!doctype html><title>billet</title>") //nolint:errcheck // a page that did not load is said by its wait
		}),
		ReadHeaderTimeout: cdpHeaderBound,
	}

	served := make(chan struct{})

	go func() {
		defer close(served)

		if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			e.cfg.Log.Info("the passkey page stopped serving", "error", err)
		}
	}()

	defer func() {
		_ = srv.Close()
		<-served
	}()

	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		return "", err
	}

	page := PasskeyPageOrigin + ":" + port + "/"

	var created struct {
		TargetID string `json:"targetId"`
	}

	if err := b.cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": page}, &created); err != nil {
		return "", err
	}

	defer callBoundedErr(context.WithoutCancel(ctx), b.cdp, "", "Target.closeTarget", //nolint:errcheck // a page left open ends with its browser
		map[string]any{"targetId": created.TargetID}, probeCloseBound)

	session, err := b.sessionFor(ctx, created.TargetID)
	if err != nil {
		return "", err
	}

	if err := awaitReady(ctx, b.cdp, session, page); err != nil {
		return "", err
	}

	// IN FRONT, since Chrome refuses a passkey to a page without the focus, by the same error.
	if err := b.cdp.Call(ctx, session, "Page.bringToFront", nil, nil); err != nil {
		return "", err
	}

	told := make([]string, 0, 2)

	for _, what := range []string{"create", "get"} {
		said, err := askPasskey(ctx, b.cdp, session, what)
		if err != nil {
			return "", err
		}

		told = append(told, said)
	}

	return judgePasskeys(told)
}

// Stop ends launch's browser and, if save, packs its profile.
func (e *Engine) Stop(ctx context.Context, launch string, save bool) (*Saved, error) {
	if !e.op.TryLock() {
		return nil, ErrBusy
	}
	defer e.op.Unlock()

	e.mu.Lock()
	b := e.cur

	if b != nil && b.launch == launch {
		e.stopping = true
	}
	e.mu.Unlock()

	switch {
	case b != nil && b.launch == launch:
		return e.stopRunning(ctx, b, save)
	case e.pending != nil && e.pending.launch == launch:
		return e.retryPending(ctx, save)
	case e.kept != nil && e.kept.launch == launch:
		// A KEPT PACK IS A SAVE THE FIRST STOP ASKED FOR: a stop asked again without one is
		// not the same stop, and the pack, the node's only copy, stays.
		if !save {
			return nil, ErrRequestInvalid
		}

		return e.openKept()
	default:
		return nil, ErrNotRunning
	}
}

// stopRunning ends the running browser b and, if save, packs its profile; a pack that
// could not be made leaves the profile, cleanly closed, for a save asked again.
func (e *Engine) stopRunning(ctx context.Context, b *browser, save bool) (*Saved, error) {
	defer func() {
		e.mu.Lock()
		e.cur = nil
		e.stopping = false
		e.mu.Unlock()
	}()

	clean := e.end(ctx, b)
	b.closedClean, b.saveAsked = clean, save

	// NOTHING IS PACKED OR REMOVED UNTIL NOTHING OF THE LAUNCH RUNS: a helper of Chrome's
	// still running could be writing the profile. One that could not be proved gone keeps
	// the profile and the launch, and a stop of it asked again tries again; a clean
	// profile is never lost to a cleanup that could not tell.
	if !e.stopProcesses(ctx, b) {
		e.keepPending(b)
		e.cfg.Log.Warn("a browser stopped but its account could not be proved empty, so its profile is kept")

		return nil, ErrInternal
	}

	if !save {
		e.removeDir(ctx, b)
		e.cfg.Log.Info("a browser stopped")

		return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
	}

	if !clean {
		e.removeDir(ctx, b)
		e.cfg.Log.Info("a browser stopped uncleanly, so its profile is not saved")

		return nil, ErrUncleanExit
	}

	if e.exitedBy != nil {
		e.exitedBy(b.profile)
	}

	if err := e.save(ctx, b); err != nil {
		e.keepPending(b)

		return nil, err
	}

	e.removeDir(ctx, b)
	e.cfg.Log.Info("a browser stopped and its profile was packed")

	return e.openKept()
}

// retryPending is a stop of the launch whose profile is kept, after a save that failed
// or a cleanup that could not be proved: once nothing of the account runs, packed now,
// or discarded without a save, or refused as unclean if Chrome did not close cleanly.
func (e *Engine) retryPending(ctx context.Context, save bool) (*Saved, error) {
	b := e.pending

	// THE STOP ASKED AGAIN ASKS WHAT THE FIRST ASKED: a discard is never made a save, nor
	// a save a discard, by a node that lost its first answer.
	if save != b.saveAsked {
		return nil, ErrRequestInvalid
	}

	if !e.processesEnded(ctx, b) {
		e.cfg.Log.Warn("the launch's processes could still not be proved ended")

		return nil, ErrInternal
	}

	if !save {
		e.dropPending(ctx)

		return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
	}

	if !b.closedClean {
		e.dropPending(ctx)

		return nil, ErrUncleanExit
	}

	if err := e.save(ctx, b); err != nil {
		return nil, err
	}

	e.dropPending(ctx)
	e.cfg.Log.Info("a kept profile was packed")

	return e.openKept()
}

// keepPending keeps b's profile for a save asked again.
func (e *Engine) keepPending(b *browser) {
	e.pending = b

	e.mu.Lock()
	e.unsaved = b.launch
	e.mu.Unlock()
}

// dropPending discards a profile kept for a save asked again.
func (e *Engine) dropPending(ctx context.Context) {
	if e.pending != nil {
		e.removeDir(ctx, e.pending)
	}

	e.pending = nil

	e.mu.Lock()
	e.unsaved = ""
	e.mu.Unlock()
}

// end closes the browser and reaps it, answering whether it exited cleanly: closed
// when asked, with status zero.
func (e *Engine) end(ctx context.Context, b *browser) bool {
	asked := false

	select {
	case <-b.exited:
	default:
		cctx, cancel := context.WithTimeout(ctx, closeBound)
		asked = b.cdp.Call(cctx, "", "Browser.close", nil, nil) == nil
		cancel()
	}

	if !chromeExited(b, exitBound) {
		asked = false
	}

	reaped, err := reapChrome(b)

	return asked && reaped && err == nil
}

// chromeExited waits up to d for Chrome to exit, by its watch or, once that is lost, by
// the one wait on its own handle, which it starts then: a lost watch is never read as a
// Chrome that went on running, so a clean exit is not taken for an unclean one.
func chromeExited(b *browser, d time.Duration) bool {
	until := time.Now().Add(d)

	for {
		if b.lost != nil && b.lost.Load() {
			return within(b.chromeWait.start(b.chrome, b.reap), max(time.Until(until), 0))
		}

		select {
		case <-b.exited:
			return true
		default:
		}

		left := time.Until(until)
		if left <= 0 {
			return false
		}

		if within(b.exited, min(left, exitPoll)) {
			return true
		}
	}
}

// exitPoll is how often a wait for Chrome's exit looks again for its watch lost.
const exitPoll = 100 * time.Millisecond

// fallbackWait is a process's one wait by its own handle: started once, by the reap once its
// watch says it exited or by whichever finds the watch lost first, and from then the only answer
// to whether it was reaped, answered again to a stop asked again.
type fallbackWait struct {
	mu     sync.Mutex
	done   chan struct{}
	err    error
	reaped bool
}

// start begins the wait if it has not begun, calling after once the process is reaped
// and before the channel it answers says so.
func (f *fallbackWait) start(cmd *exec.Cmd, after func()) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.done != nil {
		return f.done
	}

	done := make(chan struct{})
	f.done = done

	go func() {
		err := cmd.Wait()

		// REAPED ON A STATUS, or on ECHILD from the wait on the process's own handle: the kernel's
		// word that it is no longer this process's child to reap, so it exited and was reaped
		// already, its status lost (#1093), which no wait asked again would change. Any other
		// failure proved nothing.
		reaped := cmd.ProcessState != nil || errors.Is(err, syscall.ECHILD)

		f.mu.Lock()
		f.err, f.reaped = err, reaped
		f.mu.Unlock()

		if reaped && after != nil {
			after()
		}

		close(done)
	}()

	return done
}

// signalGroup sends sig to cmd's process group, which is its pid while its leader is
// unreaped, but only while no wait on its handle has begun and its watch was not lost:
// UNDER THE LOCK THAT WAIT BEGINS UNDER, so no wait reaps the leader, and frees its
// group's id for reuse, between the decision and the signal. It answers whether cmd was
// reaped already, or whether the wait on its handle has begun instead.
func (f *fallbackWait) signalGroup(cmd *exec.Cmd, lost *atomic.Bool, sig syscall.Signal) groupSignal {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case f.done != nil:
		return groupHanded
	// DEFENSIVE: the state is written only by the one wait, which this answers groupHanded for.
	case cmd.ProcessState != nil:
		return groupReaped
	case lost != nil && lost.Load():
		return groupUnsignalled
	}

	_ = syscall.Kill(-cmd.Process.Pid, sig) //nolint:errcheck // a group already gone

	return groupSignalled
}

// groupSignal is what signalGroup found.
type groupSignal int

const (
	groupSignalled groupSignal = iota
	groupUnsignalled
	groupReaped
	groupHanded
)

// started is the wait's channel, nil before it began.
func (f *fallbackWait) started() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.done
}

// result is what the wait found, read once its channel is closed.
func (f *fallbackWait) result() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.reaped, f.err
}

// reapProcess ends cmd and what its group holds, and reaps it once it has exited,
// answering whether it was reaped and its wait's error; after is called once it is.
// WHAT IT LEFT BEHIND GOES WITH IT, and its group is still its own: it is unreaped. Its
// leader is ended besides through its own handle. A process that does not exit within
// killBound of being killed (one held in the kernel) is not waited for: the stop holds no
// lock for good on it, and the launch is kept, unproved, for a stop asked again. It is reaped
// by its one wait (fallbackWait), begun once it exited or once its watch was lost, which
// closes nothing, and that wait alone answers from then; a process still running then is killed
// through its handle all the same.
func reapProcess(cmd *exec.Cmd, exited <-chan struct{}, lost *atomic.Bool, fb *fallbackWait, after func()) (bool, error) {
	if cmd == nil {
		return true, nil
	}

	switch fb.signalGroup(cmd, lost, syscall.SIGKILL) {
	case groupHanded:
		return joinFallback(cmd, fb.started(), fb)
	case groupReaped:
		return true, nil
	case groupSignalled, groupUnsignalled:
	}

	_ = cmd.Process.Kill() //nolint:errcheck // a process already gone

	if lost != nil && lost.Load() {
		return joinFallback(cmd, fb.start(cmd, after), fb)
	}

	if !within(exited, killBound) {
		return false, nil
	}

	// THE ONE WAIT ON ITS HANDLE, begun now or by a watch lost while this waited, answers, and
	// answers again a stop asked again: a wait asked again on a process reaped elsewhere would
	// only fail again, keeping the launch until the engine restarts (#1093), and one on a Cmd
	// whose context could be cancelled would block on it.
	return joinFallback(cmd, fb.start(cmd, after), fb)
}

// joinFallback kills cmd through its handle unless its wait has answered, and joins that
// wait within killBound.
func joinFallback(cmd *exec.Cmd, done <-chan struct{}, fb *fallbackWait) (bool, error) {
	select {
	case <-done:
	default:
		_ = cmd.Process.Kill() //nolint:errcheck // a process already gone

		if !within(done, killBound) {
			return false, nil
		}
	}

	return fb.result()
}

// reapChrome is reapProcess for the launch's Chrome.
func reapChrome(b *browser) (bool, error) {
	return reapProcess(b.chrome, b.exited, b.lost, &b.chromeWait, b.reap)
}

// reapDisplay ends the launch's display, asked first, and reaps it, answering whether it
// was reaped, within the same bounds as Chrome.
func reapDisplay(b *browser) bool {
	if b.xvfb == nil {
		return true
	}

	// ITS STATE IS WRITTEN ONLY BY ITS ONE WAIT, so the second test is defensive.
	if b.xvfbWait.started() == nil && b.xvfb.ProcessState == nil {
		if b.xvfbExited == nil {
			b.xvfbExited, b.xvfbLost, _ = child(b.xvfb)
		}

		b.xvfbWait.signalGroup(b.xvfb, b.xvfbLost, syscall.SIGTERM)

		if within(b.xvfbExited, xvfbExitBound) {
			// THE ONE WAIT ON ITS HANDLE, as Chrome's: its answer stands for a stop asked again.
			<-b.xvfbWait.start(b.xvfb, nil)

			reaped, _ := b.xvfbWait.result() //nolint:errcheck // only whether it was reaped is asked

			return reaped
		}
	}

	ok, _ := reapProcess(b.xvfb, b.xvfbExited, b.xvfbLost, &b.xvfbWait, nil) //nolint:errcheck // only whether it was reaped is asked

	return ok
}

// stopProcesses ends what a launch runs and reaps it: its viewers, its loops, Chrome if
// it is still there, its display, and every other process of the browser account. It
// answers whether none of the account's remains.
func (e *Engine) stopProcesses(ctx context.Context, b *browser) bool {
	if b.hub != nil {
		b.hub.close()
	}

	if b.cancel != nil {
		b.cancel()
	}

	if b.cdp != nil {
		_ = b.cdp.Close()
	}

	reaped, _ := reapChrome(b) //nolint:errcheck // its wait's status says nothing a stop without a close asks

	// THE LAUNCH'S OWN WORK HAS ENDED before its stop answers: nothing of it acts or
	// logs after.
	b.loops.Wait()

	return e.processesEnded(ctx, b) && reaped
}

// processesEnded reaps what of the launch is still unreaped, Chrome and its display, and
// ends every other process of the browser account, answering whether none remains: a
// process that would not exit, or an account not proved empty, is no proof.
func (e *Engine) processesEnded(ctx context.Context, b *browser) bool {
	if ok, _ := reapChrome(b); !ok { //nolint:errcheck // only whether it was reaped is asked here
		e.cfg.Log.Warn("Chrome did not exit when it was killed")

		return false
	}

	if !reapDisplay(b) {
		e.cfg.Log.Warn("the display did not exit when it was killed")

		return false
	}

	// A PROCESS REAPED OUTSIDE ITS OWN WAIT is reaped, its status lost; but something reaped it
	// that should not have, and its group may have been signalled once it was freed, so it is said.
	for what, fb := range map[string]*fallbackWait{"Chrome": &b.chromeWait, "the display": &b.xvfbWait} {
		if _, err := fb.result(); errors.Is(err, syscall.ECHILD) {
			e.cfg.Log.Warn("a launch's process was reaped outside its own wait, its status lost", "process", what)
		}
	}

	if !e.leafEnded(ctx, b) {
		return false
	}

	if b.uid == 0 {
		return false
	}

	if err := e.accountEnded(b.uid); err != nil {
		e.cfg.Log.Warn("a process of the browser account outlived its launch", "error", err)

		return false
	}

	return true
}

// removeDir removes a launch's directory, its profile and home with it.
func (e *Engine) removeDir(ctx context.Context, b *browser) {
	if b.dir == "" {
		return
	}

	// IN A MICROVM THE LAUNCH'S TREE IS THE BROWSER ACCOUNT'S, removed as it by the helper.
	if e.cfg.MicroVM {
		if err := e.runHelper(ctx, b.uid, b.gid, HelperRemove, filepath.Base(b.dir), nil, nil); err != nil {
			e.cfg.Log.Warn("a launch directory was not removed", "error", ioClass(err))
		}

		return
	}

	if err := os.RemoveAll(b.dir); err != nil {
		e.cfg.Log.Warn("a launch directory was not removed", "error", ioClass(err))
	}
}

// save packs b's profile into a kept pack of b's launch.
func (e *Engine) save(ctx context.Context, b *browser) error {
	e.dropKept()

	// WRITTEN APART AND PUBLISHED WHOLE: an attempt that fails leaves nothing under the
	// pack's name, and the next attempt starts from nothing whatever the last left.
	path := filepath.Join(e.cfg.State, savedPrefix+b.launch)
	partial := path + partialSuffix

	if err := os.Remove(partial); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		return ErrInternal
	}

	f, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, savedPackMode)
	if err != nil {
		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		return ErrInternal
	}

	var size int64

	if e.cfg.MicroVM {
		size, err = e.packByHelper(ctx, b, f)
	} else {
		size, err = packInto(b.profile, f)
	}

	if err == nil {
		err = os.Rename(partial, path)
	}

	if err != nil {
		_ = os.Remove(partial)

		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		if errors.Is(err, ErrPackTooLarge) || errors.Is(err, ErrPackInvalid) {
			return packErr(err)
		}

		return ErrInternal
	}

	e.kept = &kept{launch: b.launch, path: path, size: size}

	return nil
}

// packInto packs the profile at dir into f, durably, and closes f: a write, a sync or a
// close that failed is the pack's failure. It answers the pack's size.
func packInto(dir string, f *os.File) (int64, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		_ = f.Close()

		return 0, err
	}

	err = Pack(root, f)
	_ = root.Close()

	if err == nil {
		err = f.Sync()
	}

	info, statErr := f.Stat()
	closeErr := f.Close()

	if err := errors.Join(err, statErr, closeErr); err != nil {
		return 0, err
	}

	return info.Size(), nil
}

// openKept is the kept pack, to be answered. One that could not be opened is still
// kept, for a stop of its launch that asks again.
func (e *Engine) openKept() (*Saved, error) {
	f, err := os.OpenFile(e.kept.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		e.cfg.Log.Warn("a kept profile pack could not be opened", "error", ioClass(err))

		return nil, ErrInternal
	}

	return &Saved{Size: e.kept.size, Body: f}, nil
}

// dropKept forgets the kept pack.
func (e *Engine) dropKept() {
	if e.kept != nil {
		_ = os.Remove(e.kept.path)
	}

	e.kept = nil
}

// stateDir proves the state directory one the engine trusts, making it if it is absent:
// the nearest of it and its ancestors that exists is proved before anything is made
// under it, so nothing is made through a link or in another account's directory.
func (e *Engine) stateDir() error { return e.proveDir(e.cfg.State, stateDirMode) }

// proveDir proves dir one the engine may trust, made with mode where the engine makes it: every
// directory from / down root's or the engine owner's, in a Firecracker guest; in a MicroVM, dir
// itself the engine's own account's and written by no other, its ancestors the agent's to prove,
// as real root, before it started the engine.
func (e *Engine) proveDir(dir string, mode os.FileMode) error {
	if e.cfg.MicroVM {
		return ownDir(dir, e.stateOwner, e.browser)
	}

	return provedDir(dir, e.stateOwner, mode)
}

// engineName says name is one the engine makes in its state directory: a launch's
// directory or a saved pack, by its exact shape.
func engineName(name string) bool {
	if n, ok := strings.CutPrefix(name, launchPrefix); ok {
		_, err := strconv.ParseUint(n, 10, 63)

		return err == nil && n == strings.TrimLeft(n, "0") && n != ""
	}

	if l, ok := strings.CutPrefix(name, savedPrefix); ok {
		return launchShape.MatchString(strings.TrimSuffix(l, partialSuffix))
	}

	return false
}

// sweep removes every launch directory and saved pack in the state directory that the
// engine is not keeping, and answers the first that could not be: a directory that
// cannot be read is no proof it holds none.
func (e *Engine) sweep(ctx context.Context) error {
	entries, err := os.ReadDir(e.cfg.State)
	if err != nil {
		return err
	}

	var first error

	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(e.cfg.State, name)

		if !engineName(name) || (e.kept != nil && path == e.kept.path) ||
			(e.pending != nil && path == e.pending.dir) {
			continue
		}

		if err := os.RemoveAll(path); err != nil && first == nil {
			first = err
		}
	}

	if !e.cfg.MicroVM || first != nil {
		return first
	}

	// IN A MICROVM THE LAUNCH TREES ARE THE BROWSER ACCOUNT'S, swept as it, the account the
	// engine's namespace was proved for, by the helper, all but the one kept for a stop asked
	// again.
	keep := ""
	if e.pending != nil && e.pending.dir != "" {
		keep = filepath.Base(e.pending.dir)
	}

	return e.runHelper(ctx, e.browser.uid, e.browser.gid, HelperSweep, keep, nil, nil)
}

// reclaim removes what an earlier engine left in the state directory, none of which
// this engine's stops can name, once the directory is proved one the engine trusts.
func (e *Engine) reclaim(ctx context.Context) error {
	if err := e.stateDir(); err != nil {
		return fmt.Errorf("guestbrowser: the browser state directory: %w", err)
	}

	// NOTHING OF AN EARLIER ENGINE'S BROWSER RUNS ON, as its account, before what it left
	// is removed: a helper of its Chrome's could still be writing there.
	if e.cfg.User != "" {
		uid, _, err := e.account()
		if err != nil {
			return fmt.Errorf("guestbrowser: the browser account: %w", err)
		}

		if err := e.accountEnded(uid); err != nil {
			return fmt.Errorf("guestbrowser: an earlier engine's browser account: %w", err)
		}
	}

	// WHAT AN EARLIER ENGINE LEFT MUST GO before this one serves: a profile it could not
	// remove would be in reach of the next launch's Chrome. A process of the last engine's
	// still ending under it can keep a directory from going for a moment, so the sweep is
	// tried again a few times before the engine gives up.
	var err error

	for range reclaimTries {
		if err = e.sweep(ctx); err == nil {
			return nil
		}

		time.Sleep(reclaimPause)
	}

	return fmt.Errorf("guestbrowser: an earlier engine's launch could not be removed: %s", ioClass(err))
}

// Shutdown ends any browser without saving, and discards what was kept, for the
// engine's own stop, waiting for a start or stop under way to finish first.
func (e *Engine) Shutdown(ctx context.Context) {
	e.op.Lock()
	defer e.op.Unlock()

	e.mu.Lock()
	b := e.cur
	e.mu.Unlock()

	if b != nil {
		_, _ = e.stopRunning(ctx, b, false) //nolint:errcheck // a stop without a save refuses nothing
	}

	// A KEPT PROFILE GOES ONLY ONCE NOTHING OF THE ACCOUNT RUNS; otherwise the next
	// engine's reclaim, which asks the same, removes it.
	if e.pending != nil && e.processesEnded(ctx, e.pending) {
		e.dropPending(ctx)
	}

	e.dropKept()
}

// devtools is where the running browser's DevTools endpoint is, and its launch.
func (e *Engine) devtools() (endpoint, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cur == nil || e.stopping {
		return endpoint{}, false
	}

	select {
	case <-e.cur.exited:
		return endpoint{}, false
	default:
	}

	return endpoint{port: e.cur.port, path: e.cur.path, launch: e.cur.launch, clients: &e.cur.clients}, true
}

// liveHub is the running browser's live view, or nil.
func (e *Engine) liveHub() *hub {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cur == nil || e.stopping {
		return nil
	}

	select {
	case <-e.cur.exited:
		return nil
	default:
	}

	return e.cur.hub
}

// ServeOn serves the engine on ls until ctx ends or one of them fails, then ends any
// browser without saving. What an earlier engine left is removed first.
func ServeOn(ctx context.Context, e *Engine, ls Listeners) error {
	closeAll := func() {
		for _, l := range []net.Listener{ls.Control, ls.CDP, ls.View, ls.Input} {
			_ = l.Close()
		}
	}

	// A MICROVM'S ENGINE HAS ITS LAUNCHES' LEAVES ALWAYS: its agent delegated them.
	if e.cfg.MicroVM && e.cfg.Launches == "" {
		closeAll()

		return errors.New("guestbrowser: a MicroVM's engine is given no launches' subtree")
	}

	if e.cfg.MicroVM {
		if err := e.relayConfig(); err != nil {
			closeAll()

			return err
		}

		if err := e.proveNamespace(); err != nil {
			closeAll()

			return err
		}

		// ITS NETWORK IS ITS OWN LOOPBACK ALONE before the relay binds there.
		if err := e.proveNetwork(); err != nil {
			closeAll()

			return err
		}
	}

	// WHERE LAUNCHES HAVE LEAVES THE ENGINE REAPS what a launch leaves: in a MicroVM the agent
	// above it, PID 1, reaps only what it started, so a launch's orphans would otherwise stay
	// zombies charged to the launches' pids.max until no launch could start (measured
	// 2026-12-09), and in a Firecracker guest they would go to systemd, out of the engine's
	// reach while its leaf still counts them. The engine starts nothing but a launch's processes
	// (and, in a MicroVM, its helpers), so a wait for any child takes no other's.
	if e.cfg.Launches != "" {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			closeAll()

			return fmt.Errorf("guestbrowser: become the launches' subreaper: %w", err)
		}
	}

	if err := e.reclaim(ctx); err != nil {
		for _, l := range []net.Listener{ls.Control, ls.CDP, ls.View, ls.Input} {
			_ = l.Close()
		}

		return err
	}

	if !e.cfg.MicroVM {
		return serveAll(ctx, e, e.devtools, e.liveHub, ls, e.cfg.Log, e.Shutdown)
	}

	// IN A MICROVM THE RELAY IS SERVED BESIDE THE REST, on the loopback of the engine's own
	// namespace, which it alone can bind.
	relay, err := e.relayListener(ctx)
	if err != nil {
		for _, l := range []net.Listener{ls.Control, ls.CDP, ls.View, ls.Input} {
			_ = l.Close()
		}

		return fmt.Errorf("guestbrowser: listen for the relay: %w", err)
	}

	return serveAll(ctx, e, e.devtools, e.liveHub, ls, e.cfg.Log, e.Shutdown, func(ctx context.Context) error {
		return serveRelay(ctx, relay, e.cfg.EgressSocket, maxRelayed, e.cfg.Log)
	})
}

// Serve listens on the four vsock ports, admitting only the host, and serves the
// engine on them until ctx ends.
func Serve(ctx context.Context, cfg Config) error {
	var ls Listeners

	ports := []struct {
		port uint32
		into *net.Listener
	}{{ControlPort, &ls.Control}, {CDPPort, &ls.CDP}, {ViewPort, &ls.View}, {InputPort, &ls.Input}}

	for _, p := range ports {
		l, err := ListenVsock(p.port)
		if err != nil {
			for _, q := range ports {
				if *q.into != nil {
					_ = (*q.into).Close()
				}
			}

			return err
		}

		*p.into = l
	}

	return ServeOn(ctx, NewEngine(cfg), ls)
}

// recordedChild says a target type is one a recording launch attaches beside its pages (#1587): a
// worker, which the browser attaches when it is shared or a service worker's and a page attaches
// when it is a page's own, and an out-of-process iframe, which its page or its parent iframe
// attaches. Their requests are no page's, and only their own Network domain says them.
func recordedChild(t string) bool {
	return t == "worker" || t == "shared_worker" || t == "service_worker" || t == "iframe"
}

// recordedChildren is the auto-attach a recording launch's page or iframe asks of its own
// session (#1587): its iframes and its dedicated workers, each held until it is given its
// Network domain.
var recordedChildren = map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
	"filter": []map[string]any{{"type": "iframe"}, {"type": "worker"}}}

// networkRecording is the Network domain a recording launch's target is given (#1587): asking for
// no request body in an event (maxPostDataSize 0; the engine reads only a request's URL, and
// whether Chrome then leaves a form's body out is not measured), and the smallest buffers Chrome
// keeps responses in, since the engine reads no response. Chrome takes these (measured 2026-12-13:
// every page given them was recorded).
var networkRecording = map[string]any{"maxPostDataSize": 0, "maxTotalBufferSize": 1,
	"maxResourceBufferSize": 1}

// pageFrames is the auto-attach a launch that records nothing asks of a page or a frame (#2452): its
// frames of another site, none of them held.
var pageFrames = map[string]any{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true,
	"filter": []map[string]any{{"type": "iframe"}}}

// takeAccounts has Chrome tell of its windows about accounts on session, a page's or a frame's, and
// attach the frames of another site in it, each of which is told of on its own; a recording launch's
// are attached already.
func (e *Engine) takeAccounts(ctx context.Context, b *browser, session string) error {
	err := b.cdp.Call(ctx, session, "FedCm.enable", nil, nil)

	if b.rec == nil {
		err = errors.Join(err, b.cdp.Call(ctx, session, "Target.setAutoAttach", pageFrames, nil))
	}

	return err
}

// setupWorker gives an attached worker or iframe of a recording launch its network events, an
// iframe its own children and any launch's its accounts' windows, and lets it run. One that could not be given them still runs: a record
// is the guest's word, and a target held paused would break the page that started it.
func (e *Engine) setupWorker(ctx context.Context, b *browser, session string, iframe, waiting bool) {
	if b.rec != nil {
		e.recordTarget(ctx, b, session, iframe)
	}

	if iframe {
		actx, cancel := context.WithTimeout(ctx, e.firstStart(setupBound))
		_ = e.takeAccounts(actx, b, session) //nolint:errcheck // a frame gone, or one whose windows the live view says take the input

		cancel()
	}

	// A FRESH BOUND FOR THE RESUME, whatever the recording's steps took of theirs: a target held
	// paused holds the page that started it.
	if waiting {
		rctx, cancel := context.WithTimeout(ctx, e.firstStart(setupBound))
		defer cancel()

		_ = b.cdp.Call(rctx, session, "Runtime.runIfWaitingForDebugger", nil, nil) //nolint:errcheck // a target that cannot be let run is its page's to find out, as Chrome's own
	}
}

// recordTarget gives a recording launch's target its Network domain and, for a page or an
// iframe, its own children, each step best-effort within one bound (#1587): a target that could
// not be given them runs unrecorded, since a record is the guest's word and decides nothing,
// and is never closed or held for it.
func (e *Engine) recordTarget(ctx context.Context, b *browser, session string, children bool) {
	wctx, cancel := context.WithTimeout(ctx, e.firstStart(setupBound))
	defer cancel()

	_ = b.cdp.Call(wctx, session, "Network.enable", networkRecording, nil) //nolint:errcheck // a target not recorded still runs; the record is the guest's word

	if children {
		_ = b.cdp.Call(wctx, session, "Target.setAutoAttach", recordedChildren, nil) //nolint:errcheck // a target whose children are not recorded still runs
	}
}

// recordNetwork puts one network event to a recording launch's record (#1587): a request's
// URL, of which only the host is kept; a redirect, which answered the request's earlier
// host; a response; and the request's end. A request id is unique within its target's
// session, so it is keyed by both.
func (b *browser) recordNetwork(ev cdpEvent) {
	// ARMED WHEN IT WAS READ, not when it is handled (#1587).
	if b.rec == nil || !ev.Armed {
		return
	}

	var p struct {
		RequestID string `json:"requestId"`
		Request   struct {
			URL string `json:"url"`
		} `json:"request"`
		Redirect json.RawMessage `json:"redirectResponse"`
		// URL is a WebSocket's, which webSocketCreated names alone.
		URL string `json:"url"`
	}

	if json.Unmarshal(ev.Params, &p) != nil || p.RequestID == "" {
		return
	}

	id := ev.Session + "/" + p.RequestID

	switch ev.Method {
	case "Network.requestWillBeSent":
		if len(p.Redirect) != 0 && string(p.Redirect) != "null" {
			b.rec.answered(id)
		}

		b.rec.request(id, p.Request.URL)
	case "Network.webSocketCreated":
		b.rec.request(id, p.URL)
	case "Network.responseReceived", "Network.webSocketHandshakeResponseReceived":
		b.rec.answered(id)
	default:
		b.rec.finished(id)
	}
}

// LaunchMode is how the engine ends a launch's processes (#2156): by its leaf, given a delegated
// subtree, or by its sweep of the browser account.
func (e *Engine) LaunchMode() LaunchMode {
	if e.cfg.Launches != "" {
		return LaunchesInLeaves
	}

	return LaunchesSwept
}

// Steps is how launch started, step by step, for a log alone.
func (e *Engine) Steps(launch string) (StartSteps, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cur == nil || e.cur.launch != launch {
		return StartSteps{}, ErrNotRunning
	}

	return e.cur.steps, nil
}

// Hosts is what launch's requests named so far, for a recording launch (#1587).
func (e *Engine) Hosts(_ context.Context, launch string) (RecordedHosts, error) {
	e.mu.Lock()
	b := e.cur
	e.mu.Unlock()

	switch {
	case b == nil || b.launch != launch:
		return RecordedHosts{}, ErrNotRunning
	case b.rec == nil:
		return RecordedHosts{}, ErrNotRecording
	}

	return b.rec.snapshot(), nil
}

// The refusals of a fresh container's engine, each before anything listens.
var (
	// ErrFreshMicroVM is a fresh start asked of a MicroVM's engine.
	ErrFreshMicroVM = errors.New("guestbrowser: a fresh container's engine is no MicroVM's")
	// ErrFreshVM is a fresh start asked in a guest whose /dev has vsock, which is a VM's and may be
	// a fork's.
	ErrFreshVM = errors.New("guestbrowser: a guest whose /dev has vsock is a VM's, never a fresh container")
	// ErrFreshSockets is a directory for the sockets that is not one the engine makes and
	// trusts: not absolute and clean, under a directory another account may write, or holding
	// something other than a socket under a socket's name.
	ErrFreshSockets = errors.New("guestbrowser: not a directory a fresh engine's sockets are made in")
	// ErrFreshHeld is a directory another engine serves from.
	ErrFreshHeld = errors.New("guestbrowser: another engine serves from this directory")
)

// The paths a fresh start reads: the lock it serves under, and vsock's device, whose presence says
// the guest is a VM's.
const (
	freshLock   = "lock"
	vsockDevice = "/dev/vsock"
)

// ServeFresh serves the engine of a container started fresh from its image, for local development:
// never a fork of a snapshot, so nothing it holds was any other guest's and ADR-042's proof that a
// fork was made unique has nothing to prove. Its four ports are Unix sockets in FreshSocketDir,
// which it makes root's alone; a container has no vsock, and a guest whose /dev has vsock is refused, since
// it is a VM's and may be a fork's. Its node reaches the sockets through the container.
func ServeFresh(ctx context.Context, cfg Config) error {
	return serveFresh(ctx, cfg, freshPlace{dir: FreshSocketDir, vsock: vsockDevice}, ServeOn)
}

// freshPlace is where a fresh engine serves: its sockets' directory, whose owner is root but in a
// test, and the vsock device whose presence refuses it.
type freshPlace struct {
	dir   string
	owner uint32
	vsock string
}

// serveFresh is ServeFresh, in place, with what serves the engine its caller's.
func serveFresh(ctx context.Context, cfg Config, place freshPlace, serve func(context.Context, *Engine, Listeners) error) error {
	// A FRESH ENGINE IS NEITHER A MICROVM'S NOR GIVEN LEAVES: its container's processes are ended
	// with the container.
	if cfg.MicroVM || cfg.Launches != "" {
		return ErrFreshMicroVM
	}

	// NO VSOCK IN ITS /DEV, OR NO FRESH START: a guest that cannot show it has none is refused. A
	// fork's own unit never asks for one: the image gate holds it to the engine without the flag.
	switch _, err := os.Lstat(place.vsock); {
	case err == nil:
		return ErrFreshVM
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("guestbrowser: whether this guest has vsock: %w", err)
	}

	fresh, err := freshListeners(ctx, place.dir, place.owner)
	if err != nil {
		return err
	}
	defer fresh.unlock()

	return serve(ctx, newFreshEngine(cfg), fresh.ls)
}

// newFreshEngine is a fresh container's engine: the only engine a start asks no fork's proof of.
func newFreshEngine(cfg Config) *Engine {
	e := NewEngine(cfg)
	e.freshBoot = true

	return e
}

// freshSockets are a fresh engine's listeners and the lock it serves its directory under.
type freshSockets struct {
	ls   Listeners
	lock *os.File
}

// unlock closes the listeners' lock, once they are closed.
func (f freshSockets) unlock() { _ = f.lock.Close() }

// freshListeners makes a fresh container's four sockets in dir, an absolute, clean directory under
// directories no other account could replace, which it makes owner's alone;
// under a lock no other engine holds; each socket made afresh, a stale one cleared and anything
// else under its name refused.
func freshListeners(ctx context.Context, dir string, owner uint32) (freshSockets, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return freshSockets{}, fmt.Errorf("%w: %q is not an absolute, clean directory", ErrFreshSockets, dir)
	}

	// WHAT LEADS TO IT IS PROVED BEFORE ANYTHING IS MADE THERE: no other account could have put a
	// link or a directory of its own on the way.
	parent := filepath.Dir(dir)

	if err := os.MkdirAll(parent, 0o755); err != nil {
		return freshSockets{}, fmt.Errorf("guestbrowser: make %s: %w", parent, err)
	}

	if err := trustedFresh(parent, owner); err != nil {
		return freshSockets{}, err
	}

	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return freshSockets{}, fmt.Errorf("guestbrowser: make %s: %w", dir, err)
	}

	if err := trustedFresh(dir, owner); err != nil {
		return freshSockets{}, err
	}

	// NOBODY ELSE MAY REACH IN AT ALL, whatever an earlier engine left the directory as.
	if err := os.Chmod(dir, 0o700); err != nil {
		return freshSockets{}, fmt.Errorf("guestbrowser: hold %s to its owner: %w", dir, err)
	}

	lock, err := os.OpenFile(filepath.Join(dir, freshLock), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return freshSockets{}, fmt.Errorf("guestbrowser: open %s's lock: %w", dir, err)
	}

	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()

		if errors.Is(err, unix.EWOULDBLOCK) {
			return freshSockets{}, fmt.Errorf("%w: %s", ErrFreshHeld, dir)
		}

		return freshSockets{}, fmt.Errorf("guestbrowser: lock %s: %w", dir, err)
	}

	f := freshSockets{lock: lock}

	sockets := []struct {
		name string
		into *net.Listener
	}{{FreshControlSocket, &f.ls.Control}, {FreshCDPSocket, &f.ls.CDP}, {FreshViewSocket, &f.ls.View}, {FreshInputSocket, &f.ls.Input}}

	for _, s := range sockets {
		path := filepath.Join(dir, s.name)

		if err := clearSocket(path); err != nil {
			closeListeners(&f.ls)
			f.unlock()

			return freshSockets{}, err
		}

		l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
		if err != nil {
			closeListeners(&f.ls)
			f.unlock()

			return freshSockets{}, fmt.Errorf("guestbrowser: listen on %s: %w", path, err)
		}

		*s.into = l

		if err := os.Chmod(path, 0o600); err != nil {
			closeListeners(&f.ls)
			f.unlock()

			return freshSockets{}, fmt.Errorf("guestbrowser: hold %s to its owner: %w", path, err)
		}
	}

	return f, nil
}

// trustedFresh is trusted for a fresh engine's directory: one another account may write is
// ErrFreshSockets, and one that could not be read is said as that, never as untrusted.
func trustedFresh(dir string, owner uint32) error {
	err := trusted(dir, owner)

	switch {
	case err == nil:
		return nil
	case errors.Is(err, errUntrustedDir):
		return fmt.Errorf("%w: %w", ErrFreshSockets, err)
	default:
		return fmt.Errorf("guestbrowser: read what leads to %s: %w", dir, err)
	}
}

// clearSocket removes what an earlier engine's socket left at path, and refuses anything else there.
func clearSocket(path string) error {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("guestbrowser: read %s: %w", path, err)
	case info.Mode().Type() != fs.ModeSocket:
		return fmt.Errorf("%w: %s is no socket", ErrFreshSockets, path)
	}

	if err := os.Remove(path); err != nil {
		return fmt.Errorf("guestbrowser: clear %s: %w", path, err)
	}

	return nil
}

// closeListeners closes whichever of ls were made.
func closeListeners(ls *Listeners) {
	for _, l := range []net.Listener{ls.Control, ls.CDP, ls.View, ls.Input} {
		if l != nil {
			_ = l.Close()
		}
	}
}

// closedChan says whether ch is closed, without waiting.
func closedChan(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func callResult(ctx context.Context, c cdpCaller, session, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, castCallBound)
	defer cancel()

	return c.Call(ctx, session, method, params, result)
}

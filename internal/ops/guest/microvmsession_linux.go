package guest

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
)

// The accounts a MicroVM's session runs (ADR-057): the engine's, billet-engine, and the browser's.
const microvmEngineUser = "billet-engine"

// microvmLayout is where a MicroVM's session lives. Every directory is made by the agent at the
// session's start, emptied first if it was there, and proved as made.
type microvmLayout struct {
	// Sockets holds the engine's four listeners, root's alone; the bridge dials them by name.
	Sockets string
	// State is the engine's own state, BrowserDir the browser account's, Policy Chrome's managed
	// policy directory (the engine's, empty at the start), and Egress the directory the
	// forwarder's socket is made in, root's and the engine's group's to pass.
	State, BrowserDir, Policy, Egress string
	// MachineID is where the fork's own machine id is written, DmesgRestrict the kernel's
	// setting that keeps the kernel's log from every account but root's.
	MachineID, DmesgRestrict string
	// Scratch are the directories every account may write, where a validation removes what the
	// browser's account made.
	Scratch []string
	// Chrome and Xvfb are the programs the engine runs, which the session proves root's before it
	// starts the engine (the engine, in its namespace, cannot), Marker the proof that Chrome's path
	// was taken, and Fonts the font directories the engine and Chrome read, proved the same way.
	Chrome, Xvfb, Marker string
	Fonts                []string
	// CgroupMount is the cgroup v2 mount, AgentLeaf the leaf the agent's own processes move to
	// out of its root, Subtree the subtree delegated to the engine, and ForwarderLeaf the
	// forwarder's own leaf beside them.
	CgroupMount, AgentLeaf, Subtree, ForwarderLeaf string
}

// The session's bounds: how long the engine has to end on a stop before its whole subtree is
// killed, how long a killed subtree has to empty (its own, whatever is left of a stop's context),
// how long the bridge has to close, and how often a start asks whether the engine serves.
const (
	microvmEngineStop  = 10 * time.Second
	microvmEmptyBound  = 10 * time.Second
	microvmBridgeClose = 5 * time.Second
	microvmServePoll   = 50 * time.Millisecond
	// microvmServeAsk bounds one ask of the control socket: its listener is the agent's, there
	// before the engine, so a connection is taken before anything answers it.
	microvmServeAsk = time.Second
)

// rootDirs are the directories a session makes its own under and writes in, which must be root's
// alone: the parents of its directories, and the machine id's and the proof's own, sorted.
func (l microvmLayout) rootDirs() []string {
	parents := map[string]bool{filepath.Dir(l.Marker): true, filepath.Dir(l.MachineID): true}
	for _, d := range []string{l.Sockets, l.State, l.BrowserDir, l.Policy, l.Egress} {
		parents[filepath.Dir(d)] = true
	}

	return slices.Sorted(maps.Keys(parents))
}

// engineStreams are the engine's ports, by the name of the socket each listens on.
var engineStreams = []microvmbridge.Stream{microvmbridge.StreamControl, microvmbridge.StreamCDP,
	microvmbridge.StreamView, microvmbridge.StreamInput}

// machineIDShape is a machine id as systemd writes it.
var machineIDShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// microvmSession is a MicroVM's session as its agent runs it (guestmicrovm.Session): started once
// /run has proved its fork, it writes the fork's machine id, keeps the kernel's log root's, makes
// the session's directories and the engine's listeners, delegates the cgroup subtree, starts the
// engine as `guest browser serve --microvm` in its own user and network namespace and its leaf,
// and opens the bridge, which joins the node's streams to the engine's sockets by name. Stop ends
// all of it, whatever Start reached, and proves the engine's subtree empty before it is removed.
type microvmSession struct {
	layout microvmLayout
	// bin is the billet binary the engine is started from.
	bin    string
	limits guestcgroup.Limits
	// bridge is the listener the bridge serves on: the port the MicroVM's endpoint reaches.
	bridge net.Listener
	// logs, when set, is the tail of the agent's and its engine's output a log stream answers; a
	// session without one refuses the stream.
	logs *logTail
	// engineLog is where the engine writes: a file, so a wait for the engine never waits on what
	// its children hold of it.
	engineLog *os.File
	log       *slog.Logger

	// procs is what the session started, shared with the agent's reaper.
	procs *procSet

	mu         sync.Mutex
	started    bool
	stopped    bool
	engineGID  uint32
	fwd        forwarder
	subtree    string
	engine     *exec.Cmd
	engineDone chan struct{}
	server     *http.Server
	served     chan struct{}
	b          *microvmbridge.Bridge
}

var errSessionUsed = errors.New("billet guest microvm: a session starts once")

// newMicroVMSession is a session over layout, starting the engine from bin with limits, serving
// its bridge on bridge, the engine writing to engineLog.
func newMicroVMSession(layout microvmLayout, bin string, limits guestcgroup.Limits, bridge net.Listener,
	engineLog *os.File, log *slog.Logger,
) (*microvmSession, error) {
	if bin == "" || bridge == nil || engineLog == nil || log == nil {
		return nil, errors.New("billet guest microvm: a session needs its binary, its bridge's listener and its logs")
	}

	return &microvmSession{layout: layout, bin: bin, limits: limits, bridge: bridge, engineLog: engineLog, log: log,
		procs: &procSet{}}, nil
}

// Start starts the session for s, whose fork /run proved.
func (m *microvmSession) Start(ctx context.Context, s guestmicrovm.Started) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.started || m.stopped {
		return errSessionUsed
	}

	m.started = true

	var digest [32]byte

	raw, err := hex.DecodeString(s.Digest)
	if err != nil || len(raw) != len(digest) {
		return errors.New("billet guest microvm: the bridge's digest is not 32 bytes in hex")
	}

	copy(digest[:], raw)

	if _, err := m.begin(ctx, s.MachineID, "session "+hex.EncodeToString(digest[:])+"\n"); err != nil {
		return err
	}

	m.openBridge(digest)

	return nil
}

// Validate is /validate's one start of Chrome, on a fork its agent proved, so that what a start
// touches is fetched before a session's restore needs it (ADR-057): the session begun as a run's
// is, the engine started for a validation (its first start given longer), one launch started
// with the default identity, learning, and stopped unsaved; then the session stopped whole, its
// subtree proved empty, and what the browser's account made where it may write removed (the
// browser's directory, and its names at the top of the scratch directories; not a name of its in
// a directory of root's there, nor an IPC object, which go with the validation's MicroVM, which
// nothing restores). No bridge is served and no forwarder started: nothing reaches a validation,
// and it reaches nothing.
func (m *microvmSession) Validate(ctx context.Context, v guestmicrovm.Validation) error {
	m.mu.Lock()

	if m.started || m.stopped {
		m.mu.Unlock()

		return errSessionUsed
	}

	m.started = true

	browser, err := m.begin(ctx, v.MachineID, microvmValidateWord)
	m.mu.Unlock()

	if err == nil {
		err = m.prefetch(ctx)
	}

	// ENDED WHOLE, AND ONLY THEN SCRUBBED: once its subtree is proved empty, nothing of the
	// browser's account runs to make anything again.
	stopErr := m.Stop(context.WithoutCancel(ctx))
	if stopErr == nil && browser.UID != 0 {
		stopErr = m.scrubBrowser(browser.UID)
	}

	return errors.Join(err, stopErr)
}

// prefetch starts one launch with the default identity, learning, and stops it unsaved.
func (m *microvmSession) prefetch(ctx context.Context) error {
	control := filepath.Join(m.layout.Sockets, string(microvmbridge.StreamControl))

	dial := func() (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "unix", control) }

	conn, err := dial()
	if err != nil {
		return fmt.Errorf("billet guest microvm: reach the engine to validate: %w", err)
	}

	started, err := guestbrowser.StartLearning(ctx, conn, guestbrowser.DefaultIdentity(), nil, 0)
	_ = conn.Close()

	if err != nil {
		return fmt.Errorf("billet guest microvm: the validation's start of Chrome: %w", err)
	}

	// AN IMAGE WHOSE CHROME WOULD NOT REFUSE A PASSKEY FAILS HERE (#2452), before a person's sign-in
	// freezes behind a dialog no live view shows: Chrome ignores a filter it no longer knows.
	passkeys := m.passkeysRefused(ctx, dial, started)

	conn, err = dial()
	if err != nil {
		return errors.Join(passkeys,
			fmt.Errorf("billet guest microvm: reach the engine to stop the validation's Chrome: %w", err))
	}

	_, err = guestbrowser.Stop(ctx, conn, started.Launch, false, io.Discard)
	_ = conn.Close()

	if err != nil {
		return errors.Join(passkeys, fmt.Errorf("billet guest microvm: stop the validation's Chrome: %w", err))
	}

	return passkeys
}

// passkeysRefused is nil only when the engine proved that started's Chrome refuses passkey requests.
func (m *microvmSession) passkeysRefused(ctx context.Context, dial func() (net.Conn, error),
	started guestbrowser.Started,
) error {
	conn, err := dial()
	if err != nil {
		return fmt.Errorf("billet guest microvm: reach the engine to ask about passkeys: %w", err)
	}
	defer conn.Close()

	answer, err := guestbrowser.PasskeysOn(ctx, conn, started.Launch, false)

	switch {
	case err != nil:
		return fmt.Errorf("billet guest microvm: could not tell whether the image's Chrome refuses passkeys: %w", err)
	case answer != guestbrowser.PasskeysRefused:
		return fmt.Errorf("billet guest microvm: the image's %s does not refuse passkey requests, "+
			"so a site that asks for one would freeze a person's live view (#2452)", started.Product)
	}

	return nil
}

// scrubBrowser removes everything the browser's account uid made where it may write: the whole
// of the session's browser directory, and each name it owns in the scratch directories. It runs
// only once nothing of the account runs, so nothing it removes is made again meanwhile; each name
// is judged without following a link, and a link it made is removed as itself.
func (m *microvmSession) scrubBrowser(uid uint32) error {
	var errs []error

	entries, err := os.ReadDir(m.layout.BrowserDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("billet guest microvm: read the browser's directory: %w", err))
	}

	for _, e := range entries {
		errs = append(errs, os.RemoveAll(filepath.Join(m.layout.BrowserDir, e.Name())))
	}

	for _, dir := range m.layout.Scratch {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("billet guest microvm: read %s: %w", dir, err))
			}

			continue
		}

		for _, e := range entries {
			path := filepath.Join(dir, e.Name())

			info, err := os.Lstat(path)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}

				continue
			}

			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == uid {
				errs = append(errs, os.RemoveAll(path))
			}
		}
	}

	return errors.Join(errs...)
}

// begin is a session's start up to its engine serving, for a run's session or a validation alike:
// the directories proved and made, the machine id written, the kernel's log kept root's, root's
// own paths proved, the subtree delegated, and the engine started with word and serving. It
// answers the browser's account.
func (m *microvmSession) begin(ctx context.Context, machineID, word string) (guestmicrovm.Account, error) {
	engine, err := lookupAccount(microvmEngineUser)
	if err != nil {
		return guestmicrovm.Account{}, err
	}

	browser, err := lookupAccount(defaultBrowserUser)
	if err != nil {
		return guestmicrovm.Account{}, err
	}

	m.engineGID = engine.GID

	if err := m.beginAs(ctx, machineID, word, engine, browser); err != nil {
		return browser, err
	}

	return browser, nil
}

// beginAs is begin for the engine's and the browser's accounts.
func (m *microvmSession) beginAs(ctx context.Context, machineID, word string, engine, browser guestmicrovm.Account) error {
	// THE DIRECTORIES THE SESSION MAKES ITS OWN UNDER, AND WRITES IN, each proved, as root, before
	// anything is made under it, as far as it is there, and again whole once the layout is made.
	dirs := m.layout.rootDirs()

	if err := guestbrowser.ProveRootDirs(dirs...); err != nil {
		return err
	}

	if err := m.writeMachineID(machineID); err != nil {
		return err
	}

	if err := m.restrictKernelLog(); err != nil {
		return err
	}

	if err := m.makeLayout(engine, browser); err != nil {
		return err
	}

	// THE ENGINE'S WAY TO ITS FORWARDER, which nothing else of the start would see closed.
	if err := proveSearchable(m.layout.Egress, engine.UID, engine.GID); err != nil {
		return err
	}

	// ROOT'S OWN PATHS PROVED, AS ROOT, before the engine starts: the programs it runs, its fonts,
	// and every directory the session made its own under. A session that ever starts an engine
	// another way (/validate's) proves them the same way first.
	if err := guestbrowser.ProveRootPaths(m.layout.Chrome, m.layout.Xvfb, m.layout.Marker, m.layout.Fonts, dirs...); err != nil {
		return err
	}

	listeners, err := m.makeListeners(ctx)
	if err != nil {
		return err
	}

	defer func() {
		for _, f := range listeners {
			_ = f.Close()
		}
	}()

	if err := guestcgroup.Vacate(m.layout.CgroupMount, m.layout.AgentLeaf); err != nil {
		return err
	}

	subtree, err := guestcgroup.Delegate(m.layout.CgroupMount, m.layout.Subtree, int(engine.UID), int(engine.GID), m.limits)
	if err != nil {
		return err
	}

	m.subtree = subtree

	if err := m.startEngine(ctx, engine, browser, listeners, word); err != nil {
		return err
	}

	// THE ENGINE ALONE HOLDS ITS LISTENERS from here: one that ended is then refused at once.
	closeFiles(listeners)
	listeners = nil

	// ANSWERED ONLY ONCE THE ENGINE SERVES, so a node is never told a session started whose
	// engine ended or never answered.
	return m.awaitEngine(ctx)
}

// awaitEngine waits, within ctx, for the engine to answer on its control socket that it serves,
// idle: an engine that ended, or answered anything else, fails the start.
func (m *microvmSession) awaitEngine(ctx context.Context) error {
	control := filepath.Join(m.layout.Sockets, string(microvmbridge.StreamControl))

	for {
		ask, cancel := context.WithTimeout(ctx, microvmServeAsk)

		conn, err := (&net.Dialer{}).DialContext(ask, "unix", control)
		if err == nil {
			report, serr := guestbrowser.Status(ask, conn)
			_ = conn.Close()
			cancel()

			if serr == nil {
				if report.State != guestbrowser.StateIdle {
					return fmt.Errorf("billet guest microvm: the engine answered %s at its start, not idle", report.State)
				}

				return nil
			}
		} else {
			cancel()
		}

		if waitFor(m.engineDone, microvmServePoll) {
			return errors.New("billet guest microvm: the engine ended before it served")
		}

		if ctx.Err() != nil {
			return fmt.Errorf("billet guest microvm: the engine did not serve: %w", ctx.Err())
		}
	}
}

// lookupAccount is name's account and group.
func lookupAccount(name string) (guestmicrovm.Account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return guestmicrovm.Account{}, fmt.Errorf("billet guest microvm: the %s account: %w", name, err)
	}

	uid, uerr := strconv.ParseUint(u.Uid, 10, 32)
	gid, gerr := strconv.ParseUint(u.Gid, 10, 32)

	if uerr != nil || gerr != nil || uid == 0 || gid == 0 {
		return guestmicrovm.Account{}, fmt.Errorf("billet guest microvm: the %s account is not one past root's", name)
	}

	return guestmicrovm.Account{UID: uint32(uid), GID: uint32(gid)}, nil
}

// writeMachineID installs id as the fork's machine id, root's to read, before anything of the
// session's starts.
func (m *microvmSession) writeMachineID(id string) error {
	if !machineIDShape.MatchString(id) {
		return errors.New("billet guest microvm: the fork's machine id is not 32 hex digits")
	}

	tmp := m.layout.MachineID + ".billet"

	// A FILE OF ITS OWN, made here, never one there before nor one a link names.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("billet guest microvm: clear the machine id's staging: %w", err)
	}

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o444)
	if err != nil {
		return fmt.Errorf("billet guest microvm: stage the machine id: %w", err)
	}

	// ITS MODE SET, not left to the umask, which masks a create's.
	_, werr := f.WriteString(id + "\n")
	merr := f.Chmod(0o444)
	serr := f.Sync()

	if cerr := f.Close(); werr != nil || merr != nil || serr != nil || cerr != nil {
		return fmt.Errorf("billet guest microvm: write the machine id: %w", errors.Join(werr, merr, serr, cerr))
	}

	if err := os.Rename(tmp, m.layout.MachineID); err != nil {
		return fmt.Errorf("billet guest microvm: install the machine id: %w", err)
	}

	// INSTALLED AS WRITTEN: a regular file of this process's, every account's to read and none's to
	// change.
	info, err := os.Lstat(m.layout.MachineID)
	if err != nil {
		return fmt.Errorf("billet guest microvm: the installed machine id: %w", err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 || st.Uid != uint32(os.Geteuid()) {
		return errors.New("billet guest microvm: the installed machine id is not the file written")
	}

	return nil
}

// restrictKernelLog keeps the kernel's log from every account but root's, and reads it back: the
// log holds the records a fork is proved from.
func (m *microvmSession) restrictKernelLog() error {
	if err := os.WriteFile(m.layout.DmesgRestrict, []byte("1\n"), 0); err != nil {
		return fmt.Errorf("billet guest microvm: restrict the kernel's log: %w", err)
	}

	got, err := os.ReadFile(m.layout.DmesgRestrict)
	if err != nil || strings.TrimSpace(string(got)) != "1" {
		return errors.New("billet guest microvm: the kernel's log reads as not restricted")
	}

	return nil
}

// makeLayout makes each of the session's directories afresh, as its owner and mode, and proves it.
func (m *microvmSession) makeLayout(engine, browser guestmicrovm.Account) error {
	for _, d := range []struct {
		path     string
		uid, gid uint32
		mode     os.FileMode
	}{
		{m.layout.Sockets, 0, 0, 0o700},
		{m.layout.State, engine.UID, engine.GID, 0o700},
		{m.layout.BrowserDir, browser.UID, browser.GID, 0o700},
		{m.layout.Policy, engine.UID, engine.GID, 0o755},
		{m.layout.Egress, 0, engine.GID, 0o710},
	} {
		if err := makeDirAfresh(d.path, d.uid, d.gid, d.mode); err != nil {
			return err
		}
	}

	return nil
}

// proveSearchable proves every directory from the root down to dir lets the account uid:gid search
// it, read as the kernel reads a mode (the owner's bits for its owner, the group's for its group,
// the others' for anyone else), and is a directory, not a link, so the path judged is the path
// dialled: the engine dials its forwarder's socket under dir, and a parent it cannot search denies
// every dial, failing a session's every page and reaching nothing.
func proveSearchable(dir string, uid, gid uint32) error {
	for p := dir; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("billet guest microvm: %s: %w", p, err)
		}

		if !info.IsDir() {
			return fmt.Errorf("billet guest microvm: %s, on the engine's way to its forwarder, is no directory", p)
		}

		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("billet guest microvm: %s has no owner to read", p)
		}

		var bit os.FileMode

		switch mode := info.Mode().Perm(); {
		case st.Uid == uid:
			bit = mode & 0o100
		case st.Gid == gid:
			bit = mode & 0o010
		default:
			bit = mode & 0o001
		}

		if bit == 0 {
			return fmt.Errorf("billet guest microvm: the engine's account may not search %s, so its relay could "+
				"not reach the forwarder", p)
		}

		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// makeDirAfresh removes path whole if it is there, makes it as uid:gid with mode, and proves it
// so: a directory, not a link, its owner and mode as made.
func makeDirAfresh(path string, uid, gid uint32, mode os.FileMode) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("billet guest microvm: %q is no absolute, clean path", path)
	}

	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("billet guest microvm: empty %s: %w", path, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("billet guest microvm: make %s's parent: %w", path, err)
	}

	if err := os.Mkdir(path, mode); err != nil {
		return fmt.Errorf("billet guest microvm: make %s: %w", path, err)
	}

	if err := errors.Join(os.Chown(path, int(uid), int(gid)), os.Chmod(path, mode)); err != nil {
		return fmt.Errorf("billet guest microvm: give %s to its owner: %w", path, err)
	}

	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("billet guest microvm: %s: %w", path, err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != mode || st.Uid != uid || st.Gid != gid {
		return fmt.Errorf("billet guest microvm: %s is not the directory it was made as", path)
	}

	return nil
}

// makeListeners makes the engine's four listeners in the sockets directory, each kept at its path
// once this process lets its copy go, and answers them as the descriptors the engine is handed.
func (m *microvmSession) makeListeners(ctx context.Context) ([]*os.File, error) {
	var files []*os.File

	for _, s := range engineStreams {
		l, err := (&net.ListenConfig{}).Listen(ctx, "unix", filepath.Join(m.layout.Sockets, string(s)))
		if err != nil {
			closeFiles(files)

			return nil, fmt.Errorf("billet guest microvm: listen for the engine's %s: %w", s, err)
		}

		ul, ok := l.(*net.UnixListener)
		if !ok {
			_ = l.Close()
			closeFiles(files)

			return nil, fmt.Errorf("billet guest microvm: the engine's %s listener is a %T", s, l)
		}

		ul.SetUnlinkOnClose(false)

		f, err := ul.File()
		_ = ul.Close()

		if err != nil {
			closeFiles(files)

			return nil, fmt.Errorf("billet guest microvm: the engine's %s listener: %w", s, err)
		}

		files = append(files, f)
	}

	return files, nil
}

func closeFiles(fs []*os.File) {
	for _, f := range fs {
		_ = f.Close()
	}
}

// startEngine starts the engine in its own user and network namespace, in its leaf, handed the
// listeners and the start word word, and waits for it on the thread that started it, which its
// death signal is bound to.
func (m *microvmSession) startEngine(ctx context.Context, engine, browser guestmicrovm.Account, listeners []*os.File,
	word string,
) error {
	attr, err := guestmicrovm.NamespacedNetworkAttr(engine, browser)
	if err != nil {
		return err
	}

	leaf, err := os.Open(filepath.Join(m.subtree, guestcgroup.EngineLeaf))
	if err != nil {
		return fmt.Errorf("billet guest microvm: the engine's leaf: %w", err)
	}

	defer func() { _ = leaf.Close() }()

	attr.UseCgroupFD, attr.CgroupFD = true, int(leaf.Fd())

	wordR, wordW, err := os.Pipe()
	if err != nil {
		return err
	}

	defer func() { _ = wordR.Close() }()

	// THE WORD IS WHOLE AND ITS PIPE CLOSED before the engine starts, so it reads it to its end.
	if _, err := wordW.WriteString(word); err != nil {
		_ = wordW.Close()

		return fmt.Errorf("billet guest microvm: write the start word: %w", err)
	}

	if err := wordW.Close(); err != nil {
		return err
	}

	// ITS LIFE IS THE SESSION'S, which a stop ends, never the start's context's.
	//nolint:gosec // G204: billet's own binary, with the session's own flags
	cmd := exec.CommandContext(context.WithoutCancel(ctx), m.bin, "guest", "browser", "serve", "--microvm",
		"--chrome", m.layout.Chrome, "--xvfb", m.layout.Xvfb, "--state", m.layout.State,
		"--browser-dir", m.layout.BrowserDir, "--launches", m.subtree,
		"--egress-socket", filepath.Join(m.layout.Egress, "forwarder.sock"))
	cmd.Env = []string{}
	cmd.ExtraFiles = append(append([]*os.File{}, listeners...), wordR)
	cmd.Stdout, cmd.Stderr = m.engineLog, m.engineLog
	cmd.SysProcAttr = attr

	started := make(chan error, 1)
	done := make(chan struct{})

	go func() {
		// THE START AND ITS WAIT ON ONE THREAD: the engine's death signal is that thread's.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := m.procs.start(cmd); err != nil {
			started <- err

			return
		}

		started <- nil

		err := m.procs.wait(cmd)
		m.log.Info("the engine ended", "error", err)
		close(done)
	}()

	// THE START'S OUTCOME, ALWAYS: a start is bounded, and an engine started is recorded before
	// anything returns, so a stop ends whatever began, and nothing handed to it is closed under
	// its fork.
	if err := <-started; err != nil {
		return fmt.Errorf("billet guest microvm: start the engine: %w", err)
	}

	m.engine, m.engineDone = cmd, done

	return nil
}

// openBridge serves the bridge on its listener, for the session whose secret's SHA-256 is digest:
// each stream the node opens is joined to the engine's socket of its name.
func (m *microvmSession) openBridge(digest [32]byte) {
	m.b = microvmbridge.NewBridge(digest, m.dialStream, microvmbridge.Options{})
	m.server = m.b.Server("")
	m.served = make(chan struct{})

	go func() {
		defer close(m.served)

		if err := m.server.Serve(m.bridge); err != nil && !errors.Is(err, http.ErrServerClosed) {
			m.log.Warn("the bridge stopped serving", "error", err)
		}
	}()
}

// logStream is a log stream's far end: what it was opened on, read once; anything the node
// writes is taken and dropped.
type logStream struct{ *bytes.Reader }

func (logStream) Write(p []byte) (int, error) { return len(p), nil }

func (logStream) Close() error { return nil }

// dialStream joins a stream the node opens: the agent's own two, the egress grant's and the log's,
// or the engine's socket of its name.
func (m *microvmSession) dialStream(ctx context.Context, s microvmbridge.Stream) (io.ReadWriteCloser, error) {
	switch s {
	case microvmbridge.StreamEgress:
		// THE NODE'S GRANT FOR THE FORWARDER, never the engine's.
		ours, theirs := net.Pipe()
		go m.acceptGrant(context.WithoutCancel(ctx), ours)

		return theirs, nil
	case microvmbridge.StreamLog:
		if m.logs == nil {
			return nil, errors.New("billet guest microvm: no log is kept")
		}

		// THE TAIL AS IT IS NOW, read whole, then the end of the stream: never a timer's cut, which
		// the node would read as a whole log short of its newest lines. The bridge and the
		// session bound a reader that never reads.
		return logStream{bytes.NewReader(m.logs.Snapshot())}, nil
	}

	for _, known := range engineStreams {
		if s == known {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(m.layout.Sockets, string(s)))
		}
	}

	return nil, fmt.Errorf("billet guest microvm: no engine port %q", s)
}

// Stop ends the session, whatever Start reached: the bridge closed, the engine asked to end and,
// past its bound, its whole subtree killed; the subtree proved empty and removed. It waits for a
// Start under way, which the agent never runs beside it (it holds its own lock over both). Its
// own bounds hold it to about 50 seconds whatever ctx allows (the bridge's 5, the forwarder's 12,
// the engine's 10 and its subtree's 10 twice), each end keeping its own share, within the agent's
// minute on a stop; a forwarder granted just before it, still being waited on to say it serves,
// can add a few seconds more.
func (m *microvmSession) Stop(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.stopped {
		return nil
	}

	m.stopped = true

	var errs []error

	if m.server != nil {
		bctx, cancel := context.WithTimeout(ctx, microvmBridgeClose)
		errs = append(errs, m.server.Close(), m.b.Close(bctx))
		cancel()
		<-m.served
	} else if m.bridge != nil {
		errs = append(errs, m.bridge.Close())
	}

	// THE FORWARDER BEFORE THE ENGINE: nothing of the session reaches the gateway once its stop
	// has begun.
	errs = append(errs, m.stopForwarder())

	if m.engine != nil {
		if err := m.engine.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			errs = append(errs, err)
		}

		ectx, cancel := context.WithTimeout(ctx, microvmEngineStop)
		select {
		case <-m.engineDone:
		case <-ectx.Done():
		}
		cancel()
	}

	// THE SUBTREE'S END HAS A BOUND OF ITS OWN, whatever is left of ctx: a subtree left is a
	// session's processes left.
	if m.subtree != "" {
		errs = append(errs, m.endSubtree())
	}

	if m.engine != nil && !waitFor(m.engineDone, microvmEmptyBound) {
		errs = append(errs, errors.New("billet guest microvm: the engine had not ended"))
	}

	return errors.Join(errs...)
}

// waitFor is whether done closed within d, waited for on a timer that is stopped either way.
func waitFor(done <-chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// endSubtree kills every process in the engine's subtree, waits for it to read empty, and removes
// it whole, every cgroup below before the one above it: only a subtree proved empty is removed.
func (m *microvmSession) endSubtree() error {
	kill := filepath.Join(m.subtree, "cgroup.kill")
	deadline := time.Now().Add(microvmEmptyBound)

	for {
		if err := os.WriteFile(kill, []byte("1"), 0); err != nil {
			return fmt.Errorf("billet guest microvm: kill the engine's subtree: %w", err)
		}

		populated, err := guestcgroup.Populated(m.subtree)
		if err != nil {
			return fmt.Errorf("billet guest microvm: read the engine's subtree: %w", err)
		}

		if !populated {
			break
		}

		if time.Now().After(deadline) {
			return errors.New("billet guest microvm: the engine's subtree did not empty")
		}

		time.Sleep(20 * time.Millisecond)
	}

	return removeCgroupTree(m.subtree)
}

// removeCgroupTree removes the cgroup at dir and every cgroup below it, the deepest first: a
// cgroup's interface files go with it, and a directory below one is a cgroup.
func removeCgroupTree(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("billet guest microvm: the cgroup %s: %w", dir, err)
	}

	var errs []error

	for _, e := range entries {
		if e.IsDir() {
			errs = append(errs, removeCgroupTree(filepath.Join(dir, e.Name())))
		}
	}

	return errors.Join(append(errs, os.Remove(dir))...)
}

//go:build linux

package guestbrowser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/guestcgroup"
)

// helperBound bounds one helper's run, a pack of MaxPack's size among them.
const helperBound = 2 * time.Minute

// errHelperUnproved is a helper whose run was not proved alone and ended: another process of the
// browser account ran before or after it, or its leaf could not be emptied and removed. Its answer
// is void, whatever it said.
var errHelperUnproved = errors.New("guestbrowser: the helper's run was not proved alone and ended")

// errNoHelper is a MicroVM's engine with no helper or browser directory to run it in.
var errNoHelper = errors.New("guestbrowser: a MicroVM's engine has no helper")

// errNoPortFile is a MicroVM's engine asked for Chrome's DevToolsActivePort, which it never reads.
var errNoPortFile = errors.New("guestbrowser: a MicroVM's engine reads no DevToolsActivePort")

// runHelper runs op on name as the browser account uid:gid, in a leaf of the delegated subtree of
// its own, with in as its standard input and its standard output written to out. It runs only
// when no other process of the account does, proved before (the account ended) and after (its
// leaf emptied, reaped and removed, and the account ended again): one left after voids its answer
// (errHelperUnproved). An error past that is could-not-tell (ErrInternal), but for a restore's
// pack, or a pack's profile, refused as too large or invalid.
func (e *Engine) runHelper(ctx context.Context, uid, gid uint32, op, name string, in io.Reader, out io.Writer) error {
	if len(e.cfg.Helper) == 0 || e.cfg.BrowserDir == "" {
		return fmt.Errorf("%w: %w", ErrInternal, errNoHelper)
	}

	if err := e.accountEnded(uid); err != nil {
		return fmt.Errorf("%w: %w: %w", ErrInternal, errHelperUnproved, err)
	}

	e.helpers++

	leaf, err := guestcgroup.NewLaunch(e.cfg.Launches, "helper-"+strconv.Itoa(e.helpers))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInternal, err)
	}

	// ITS BOUND IS ITS OWN, not the request's: what it began is ended and proved either way.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), helperBound)
	defer cancel()

	args := append(slices.Clone(e.cfg.Helper[1:]), e.cfg.BrowserDir, op, name)

	//nolint:gosec // G204: the engine's own helper, with the engine's own arguments
	cmd := exec.CommandContext(ctx, e.cfg.Helper[0], args...)
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}},
		Setsid: true, Pdeathsig: syscall.SIGKILL, UseCgroupFD: true, CgroupFD: leaf.FD()}
	// A PROCESS IT LEFT HOLDING A PIPE never keeps the wait: past this the pipes are closed, and
	// what it left is found in its leaf below.
	cmd.WaitDelay = killBound

	runErr := cmd.Run()

	// NOTHING OF IT LEFT, or its answer is void: a process it left is found before it is ended,
	// and a leaf that could not be read is no proof it left none.
	populated, readErr := leaf.Populated()

	endCtx, endCancel := context.WithTimeout(context.WithoutCancel(ctx), killBound)
	defer endCancel()

	if err := errors.Join(readErr, leaf.End(endCtx), leaf.Reap(endCtx, e.reapOrphans), leaf.Remove(),
		e.accountEnded(uid)); err != nil {
		return fmt.Errorf("%w: %w: %w", ErrInternal, errHelperUnproved, err)
	}

	if populated {
		return fmt.Errorf("%w: %w: it left a process behind", ErrInternal, errHelperUnproved)
	}

	return helperErr(op, runErr)
}

// helperErr is what a proved helper's run of op answered: nil, a restore's refusal of its pack or
// a pack's refusal of its profile, or could-not-tell.
func helperErr(op string, err error) error {
	if err == nil {
		return nil
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok && (op == HelperRestore || op == HelperPack) {
		switch exit.ExitCode() {
		case helperExitTooLarge:
			return ErrPackTooLarge
		case helperExitInvalid:
			return ErrPackInvalid
		}
	}

	return fmt.Errorf("%w: the helper: %w", ErrInternal, err)
}

// prepareMicroVM is prepare in a MicroVM: the launch's tree made in the browser account's own
// directory by the helper, and pack restored into its profile by it, nothing chowned, since the
// engine can give nothing away there.
func (e *Engine) prepareMicroVM(ctx context.Context, b *browser, pack io.Reader) error {
	if err := e.stateDir(); err != nil {
		e.cfg.Log.Warn("the browser state directory is not one the engine trusts", "error", err)

		return ErrInternal
	}

	if err := e.accountEnded(b.uid); err != nil {
		e.cfg.Log.Warn("a process of the browser account is still running, so none starts", "error", err)

		return ErrInternal
	}

	if e.pending != nil && !e.processesEnded(ctx, e.pending) {
		return ErrInternal
	}

	e.dropPending(ctx)

	if err := e.sweep(ctx); err != nil {
		e.cfg.Log.Warn("an earlier launch could not be removed, so none starts", "error", ioClass(err))

		return ErrInternal
	}

	e.launches++
	name := launchPrefix + strconv.Itoa(e.launches)
	b.dir = filepath.Join(e.cfg.BrowserDir, name)
	b.profile, b.home = filepath.Join(b.dir, "profile"), filepath.Join(b.dir, "home")

	if err := e.runHelper(ctx, b.uid, b.gid, HelperMake, name, nil, nil); err != nil {
		e.cfg.Log.Warn("could not make a launch directory", "error", ioClass(err))
		e.removeDir(ctx, b)

		return ErrInternal
	}

	if pack == nil {
		return nil
	}

	// THE PACK IS THE ENGINE'S FIRST, received whole into a file of its own, so the helper's
	// bound is its own work's and never the transfer's, and handed to the helper read-only.
	spooled, err := e.spool(b, pack)
	if err != nil {
		e.cfg.Log.Info("a profile pack was refused", "error", ioClass(err))
		e.removeDir(ctx, b)

		return packErr(err)
	}

	err = e.runHelper(ctx, b.uid, b.gid, HelperRestore, name, spooled, nil)
	_ = spooled.Close()

	if err != nil {
		e.cfg.Log.Info("a profile pack was refused", "error", ioClass(err))
		e.removeDir(ctx, b)

		return packErr(err)
	}

	return nil
}

// spool receives pack whole into a file of the engine's own, at most MaxPack bytes, and answers
// it opened read-only and already unlinked, its name one the engine's sweep removes should it
// outlive this. A read of the pack that failed is the pack's; a write that failed is local.
func (e *Engine) spool(b *browser, pack io.Reader) (*os.File, error) {
	path := filepath.Join(e.cfg.State, savedPrefix+b.launch+partialSuffix)

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, local(err)
	}

	w, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, savedPackMode)
	if err != nil {
		return nil, local(err)
	}

	defer func() { _ = os.Remove(path) }()

	n, err := io.Copy(&localWriter{w}, io.LimitReader(pack, MaxPack+1))
	if cerr := w.Close(); err == nil && cerr != nil {
		err = local(cerr)
	}

	switch {
	case err != nil:
		return nil, err
	case n > MaxPack:
		return nil, ErrPackTooLarge
	}

	r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, local(err)
	}

	return r, nil
}

// localWriter marks its writer's failures local: the engine's disk, never the pack.
type localWriter struct{ w io.Writer }

func (l *localWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if err != nil {
		err = local(err)
	}

	return n, err
}

// packByHelper packs b's profile by the helper into f, at most MaxPack bytes, durably, and
// closes f, answering the pack's size.
func (e *Engine) packByHelper(ctx context.Context, b *browser, f *os.File) (int64, error) {
	w := &packLimit{w: f, n: MaxPack}
	err := e.runHelper(ctx, b.uid, b.gid, HelperPack, filepath.Base(b.dir), nil, w)

	// TOO LARGE ONLY FROM A RUN THAT WAS PROVED: an unproved one is could-not-tell whatever it
	// wrote.
	if w.over && !errors.Is(err, errHelperUnproved) {
		err = ErrPackTooLarge
	}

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

// packLimit writes to w at most n bytes, and refuses past them.
type packLimit struct {
	w    io.Writer
	n    int64
	over bool
}

func (l *packLimit) Write(p []byte) (int, error) {
	if int64(len(p)) > l.n {
		l.over = true

		return 0, ErrPackTooLarge
	}

	n, err := l.w.Write(p)
	l.n -= int64(n)

	return n, err
}

// writeCookie writes the display's cookie at xauth for cred: in a MicroVM by the helper, in the
// launch's tree the engine cannot enter; elsewhere by the engine, given to the account.
func (e *Engine) writeCookie(ctx context.Context, b *browser, xauth string, cookie []byte, cred *syscall.Credential) error {
	if e.cfg.Launches != "" {
		return e.runHelper(ctx, cred.Uid, cred.Gid, HelperCookie, filepath.Base(b.dir), bytes.NewReader(cookie), nil)
	}

	if err := os.WriteFile(xauth, cookie, xauthorityMode); err != nil {
		return err
	}

	return os.Chown(xauth, int(cred.Uid), int(cred.Gid))
}

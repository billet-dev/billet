package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/hostauthority"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/wirecert"
)

// `billet host-ledger` is how the host role's upgrade copies a stopped control plane's
// SQLite ledger and puts it back (#2467). The Go transaction's snapshot is the same code
// (state.DirectoryLock.SnapshotLedger); what is added here is the ask of who has the file
// open, since the role runs beside whatever release was installed, whose commands may not
// know that a ledger replaced under them is no longer theirs to write.
//
// NONE OF THEM OPENS THE LEDGER AS A COMMAND DOES, which would migrate it: the role runs
// them from its candidate, before the snapshot exists.
const hostLedgerUsage = "usage: billet host-ledger holders|snapshot|restore"

// ledgerHolder is a process with the ledger's file open.
type ledgerHolder struct {
	PID     int
	Command string
}

// ledgerHolderPoll is how often a wait asks again, a variable so a test need not wait.
var ledgerHolderPoll = 500 * time.Millisecond

const defaultLedgerWait = 30 * time.Second

// Ledger is `billet host-ledger`.
func Ledger(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New(hostLedgerUsage)
	}

	switch args[0] {
	case "holders":
		return cmdLedgerHolders(ctx, env, args[1:])
	case "snapshot":
		return cmdLedgerSnapshot(ctx, env, args[1:])
	case "restore":
		return cmdLedgerRestore(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown host-ledger command %q; %s", args[0], hostLedgerUsage)
}

func cmdLedgerHolders(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet host-ledger holders", env.Stdout)
	dir := fs.String("state-dir", "", "the control plane's state directory")
	except := fs.Int("except-pid", 0, "a process expected to have the ledger open, the running control plane's")
	wait := cli.Span(fs, "wait", defaultLedgerWait, "how long to wait for a process to finish with the ledger")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if err := absoluteFlag("state-dir", *dir); err != nil {
		return err
	}

	if err := awaitNoHolders(ctx, state.LedgerPath(*dir), *except, *wait); err != nil {
		return fmt.Errorf("the ledger is not free: %w", err)
	}

	fmt.Fprintln(env.Stdout, "no other process has the ledger open")

	return nil
}

func cmdLedgerSnapshot(ctx context.Context, env cli.Env, args []string) (err error) {
	fs := cli.NewFlagSet("billet host-ledger snapshot", env.Stdout)
	dir := fs.String("state-dir", "", "the stopped control plane's state directory, under a maintenance fence")
	to := fs.String("to", "", "where the copy goes; nothing may be there")
	wait := cli.Span(fs, "wait", defaultLedgerWait, "how long to wait for a process to finish with the ledger")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if err := errors.Join(absoluteFlag("state-dir", *dir), absoluteFlag("to", *to)); err != nil {
		return err
	}

	ledger := state.LedgerPath(*dir)

	// A DIRECTORY WITH NO LEDGER IS STILL COPIED BY THE CALLER, a PostgreSQL deployment's
	// among them, so its other writers are waited for before that is answered too.
	acc, err := quietIdentity(ctx, *dir, *wait)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(env.Stdout, "no ledger")

		return nil
	}

	if err != nil {
		return fmt.Errorf("the ledger was not copied: %w", err)
	}

	defer func() { err = errors.Join(err, acc.Release()) }()

	owner, err := os.Lstat(ledger)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(env.Stdout, "no ledger")

		return nil
	}

	if err != nil {
		return fmt.Errorf("inspect %s: %w", ledger, err)
	}

	lock, err := quietLedger(ctx, *dir, *wait)
	if err != nil {
		return fmt.Errorf("the ledger was not copied: %w", err)
	}

	//nolint:errcheck // the kernel drops the lock with this process, which is about to end.
	defer func() { _ = lock.Release() }()

	if err := lock.SnapshotLedger(ctx, *to); err != nil {
		return fmt.Errorf("the ledger was not copied: %w", err)
	}

	// THE COPY IS ITS LEDGER'S ACCOUNT'S, so putting it back by any means, an older
	// role's `cp -a` among them, gives the control plane a ledger it can open.
	if err := giveCopy(*to, owner); err != nil {
		return errors.Join(err, os.Remove(*to))
	}

	fmt.Fprintln(env.Stdout, "copied the ledger")

	return nil
}

func cmdLedgerRestore(ctx context.Context, env cli.Env, args []string) (err error) {
	fs := cli.NewFlagSet("billet host-ledger restore", env.Stdout)
	dir := fs.String("state-dir", "", "the stopped control plane's state directory, under a maintenance fence")
	from := fs.String("from", "", "the copy to put back")
	none := fs.Bool("no-ledger", false, "there was no ledger before the upgrade: remove the one it made")
	wait := cli.Span(fs, "wait", defaultLedgerWait, "how long to wait for a process to finish with the ledger")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if err := absoluteFlag("state-dir", *dir); err != nil {
		return err
	}

	if *none == (*from != "") {
		return errors.New("name the copy to put back with --from, or say --no-ledger, one of the two")
	}

	if !*none {
		if err := absoluteFlag("from", *from); err != nil {
			return err
		}
	}

	acc, err := quietIdentity(ctx, *dir, *wait)
	if err != nil {
		return fmt.Errorf("the ledger was not replaced: %w", err)
	}

	defer func() { err = errors.Join(err, acc.Release()) }()

	lock, err := quietLedger(ctx, *dir, *wait)
	if err != nil {
		return fmt.Errorf("the ledger was not replaced: %w", err)
	}

	//nolint:errcheck // the kernel drops the lock with this process, which is about to end.
	defer func() { _ = lock.Release() }()

	if err := replaceLedger(*dir, *from); err != nil {
		return err
	}

	fmt.Fprintln(env.Stdout, "put the ledger back")

	return nil
}

// replaceLedger publishes the copy at from over the ledger in dir, or, for an empty from,
// removes the ledger.
func replaceLedger(dir, from string) error {
	owner, err := identityOwner(dir)
	if err != nil {
		return fmt.Errorf("read who owns %s: %w", dir, err)
	}

	log := false

	if from != "" {
		if info, err := os.Lstat(from); err != nil {
			return fmt.Errorf("the ledger was not replaced: inspect its copy: %w", err)
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("the ledger was not replaced: %s is not a regular file", from)
		}

		// A COPY AN OLDER ROLE MADE IS THE WHOLE DIRECTORY'S, and what its log holds is
		// part of the ledger.
		switch info, err := os.Lstat(from + "-wal"); {
		case err == nil:
			log = info.Size() > 0
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("the ledger was not replaced: inspect its copy's log: %w", err)
		}
	}

	if err := publishLedger(dir, from, log, owner); err != nil {
		return fmt.Errorf("the ledger is part of the way through being replaced, and doing it again finishes it: %w", err)
	}

	return nil
}

func publishLedger(dir, from string, log bool, owner os.FileInfo) error {
	ledger := state.LedgerPath(dir)

	if err := removeLedgerSidecars(ledger); err != nil {
		return err
	}

	if from == "" {
		if err := os.Remove(ledger); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove the ledger the upgrade made: %w", err)
		}

		return syncUpgradeDir(dir)
	}

	if err := restoreLedgerCopy(from, ledger, owner); err != nil {
		return err
	}

	if log {
		return restoreLedgerCopy(from+"-wal", ledger+"-wal", owner)
	}

	return nil
}

// quietIdentity is the identity directory's exclusion, taken under a maintenance fence.
//
// HELD ONCE, IT PROVES THE DIRECTORY QUIET FOR AS LONG AS THE FENCE STANDS (#2479): every
// command that changes the directory holds the same locks and reads the fence under them,
// so one begun before has ended and one begun after refuses. An absent directory is
// os.ErrNotExist.
func quietIdentity(ctx context.Context, dir string, wait time.Duration) (*hostauthority.Access, error) {
	owner, err := identityOwner(dir)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", dir, err)
	}

	authority := wirecert.AuthorityLockPath(dir)
	_, lockErr := os.Lstat(authority)

	acc, err := hostauthority.Open(ctx, dir, hostauthority.Intent{Wait: wait, AcrossFence: true})
	if err != nil {
		return nil, fmt.Errorf("a command may still be changing %s: %w", dir, err)
	}

	// A LOCK THIS MADE IS THE DIRECTORY'S ACCOUNT'S: on a host with no recorded service
	// account nothing else gives it away, and the control plane could not take root's.
	if errors.Is(lockErr, os.ErrNotExist) && geteuid() == 0 {
		err = giveCopy(authority, owner)
	}

	if err := errors.Join(err, requireFence(dir)); err != nil {
		return nil, errors.Join(err, acc.Release())
	}

	return acc, nil
}

func requireFence(dir string) error {
	_, fenced, err := state.MaintenanceFenceReason(dir)
	if err == nil && !fenced {
		err = fmt.Errorf("%s has no maintenance fence, so a command could open it meanwhile", dir)
	}

	return err
}

// quietLedger is the ledger's directory locked and nobody left with the ledger open, or
// neither. One wait bounds both, since a command that is finishing may hold either.
func quietLedger(ctx context.Context, dir string, wait time.Duration) (*state.DirectoryLock, error) {
	deadline := time.Now().Add(wait)

	owner, err := identityOwner(dir)
	if err != nil {
		return nil, fmt.Errorf("read who owns %s: %w", dir, err)
	}

	_, lockErr := os.Lstat(state.DirectoryLockPath(dir))

	var lock *state.DirectoryLock

	for {
		lock, err = state.LockStateDir(dir)
		if err == nil {
			break
		}

		if !errors.Is(err, state.ErrLocked) || time.Now().After(deadline) {
			return nil, namingHolders(ctx, dir, err)
		}

		if err := pause(ctx, ledgerHolderPoll); err != nil {
			return nil, err
		}
	}

	if errors.Is(lockErr, os.ErrNotExist) && geteuid() == 0 {
		if st, ok := owner.Sys().(*syscall.Stat_t); ok {
			err = lock.Chown(int(st.Uid), int(st.Gid))
		}
	}

	// THE FENCE BEFORE THE SCAN: a scan with no fence up says nothing of a command that
	// opens the ledger a moment later.
	if err == nil {
		err = requireFence(dir)
	}

	if err == nil {
		err = awaitNoHolders(ctx, state.LedgerPath(dir), 0, time.Until(deadline))
	}

	if err != nil {
		return nil, errors.Join(err, lock.Release())
	}

	return lock, nil
}

// namingHolders adds to a lock that could not be taken who has the ledger open, where
// that can be told.
func namingHolders(ctx context.Context, dir string, err error) error {
	holders, readErr := ledgerHolders(ctx, state.LedgerPath(dir))
	if readErr != nil || len(holders) == 0 {
		return err
	}

	return fmt.Errorf("%w; %s", err, holdersSentence(holders))
}

// awaitNoHolders waits for nobody but except to have the ledger open. An answer it could
// not get is asked for again until the wait ends, and is then the refusal.
func awaitNoHolders(ctx context.Context, ledger string, except int, wait time.Duration) error {
	deadline := time.Now().Add(wait)

	for {
		holders, err := ledgerHolders(ctx, ledger)
		if err == nil {
			others := holders[:0:0]

			for _, h := range holders {
				if h.PID != except {
					others = append(others, h)
				}
			}

			if len(others) == 0 {
				return nil
			}

			err = errors.New(holdersSentence(others))
		} else {
			err = fmt.Errorf("could not tell which processes have the ledger open: %w", err)
		}

		if !time.Now().Before(deadline) {
			return err
		}

		if pauseErr := pause(ctx, ledgerHolderPoll); pauseErr != nil {
			return errors.Join(err, pauseErr)
		}
	}
}

func holdersSentence(holders []ledgerHolder) string {
	named := make([]string, 0, len(holders))
	for _, h := range holders {
		named = append(named, fmt.Sprintf("process %d (%s)", h.PID, h.Command))
	}

	return "it is still open in " + strings.Join(named, ", ")
}

// giveCopy gives the copy at path its ledger's owner, through a descriptor.
func giveCopy(path string, owner os.FileInfo) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open the ledger's copy: %w", err)
	}

	defer func() { _ = f.Close() }()

	if err := fchownLike(f, owner); err != nil {
		return fmt.Errorf("give the ledger's copy its owner: %w", err)
	}

	if err := f.Sync(); err != nil {
		return fmt.Errorf("flush the ledger's copy: %w", err)
	}

	return nil
}

func absoluteFlag(name, value string) error {
	if !filepath.IsAbs(value) {
		return fmt.Errorf("--%s must be an absolute path", name)
	}

	return nil
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

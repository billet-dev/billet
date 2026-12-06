package images

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/imagesource"
)

// A PULL'S OWN STAGING (#1577). A pull stages its download in a directory of its own,
// removed when it returns. A pull killed before it returns (a host halted, an outer
// timeout) leaves it behind, tens of gigabytes for an image that needs completion, and
// on a pool host's disk the next pull then fails to stage. So each pull holds a lock
// beside its directory for as long as it runs, and a pull starting removes every
// directory no running pull holds.
const (
	pullDirPrefix  = "pull-"
	pullDirPattern = pullDirPrefix + "*"
	pullHeldSuffix = ".held"
	pullKeptSuffix = ".kept"

	// unheldStagingAge is how old a pull's directory with no lock beside it must be
	// before a pull removes it: a billet from before the lock made none, and a pull of
	// this one's makes its lock before its directory, so only an older billet's pull
	// running now has a fresh one.
	unheldStagingAge = 12 * time.Hour
)

// holdPullDir makes a pull's staging directory in staging, holding the lock beside it
// first, so a sweep never sees the directory without it held. release gives the lock
// back and removes it; the directory is the caller's to remove.
func holdPullDir(staging string) (string, func(), error) {
	held, err := holdPullLock(staging)
	if err != nil {
		return "", nil, err
	}
	dir := strings.TrimSuffix(held.Name(), pullHeldSuffix)
	if err := os.Mkdir(dir, 0o700); err != nil {
		_ = os.Remove(held.Name())
		_ = held.Close()

		return "", nil, fmt.Errorf("billet images pull: cannot stage in %s: %w", staging, err)
	}

	return dir, func() {
		_ = os.Remove(held.Name())
		_ = held.Close()
	}, nil
}

// pullLockAttempts is how many times a pull makes its lock before it gives up: a sweep
// removing a lock it found with no directory may remove one a pull has made and not yet
// taken.
const pullLockAttempts = 3

// pullLockMade is told each lock a pull makes, before it is held; a test's seam.
var pullLockMade = func(string) {}

// holdPullLock makes a pull's lock in staging and holds it, proving the file it holds is
// still the one named there.
func holdPullLock(staging string) (*os.File, error) {
	for range pullLockAttempts {
		held, err := os.CreateTemp(staging, pullDirPattern+pullHeldSuffix)
		if err != nil {
			return nil, fmt.Errorf("billet images pull: cannot stage in %s: %w", staging, err)
		}
		pullLockMade(held.Name())
		// BLOCKING, since a sweep holds a lock it finds only for as long as it looks.
		if err := unix.Flock(int(held.Fd()), unix.LOCK_EX); err != nil {
			_ = os.Remove(held.Name())
			_ = held.Close()

			return nil, fmt.Errorf("billet images pull: cannot hold %s: %w", held.Name(), err)
		}
		if heldStill(held) {
			return held, nil
		}
		// A SWEEP REMOVED IT before this held it: a lock on a file no longer named holds
		// nothing another pull can see.
		_ = held.Close()
	}

	return nil, fmt.Errorf("billet images pull: cannot hold a lock in %s: each one made was removed "+
		"before it was held", staging)
}

// heldStill reports whether held is still the file its name names.
func heldStill(held *os.File) bool {
	open, err := held.Stat()
	if err != nil {
		return false
	}
	named, err := os.Lstat(held.Name())

	return err == nil && os.SameFile(open, named)
}

// keepPullDir marks dir kept, so no sweep removes it, and returns what takes the mark
// back: a pull keeps its staging for an operator who asked to inspect it, or beside a
// completion microVM or a loop device not proved gone, which may still be writing the
// file it was given. Removing a kept directory is a person's. A mark that could not be
// made is said, never taken as made.
func keepPullDir(dir string) (func(), error) {
	f, err := os.OpenFile(dir+pullKeptSuffix, os.O_CREATE|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}

	return func() { _ = os.Remove(dir + pullKeptSuffix) }, nil
}

// sweepPullDirs removes from staging every pull's directory no running pull holds: one
// whose lock beside it this takes, or one with none beside it older than
// unheldStagingAge, and never one marked kept or whose files back a loop device. It says
// what it removed and what it keeps, and what it could not tell it may remove it leaves.
func sweepPullDirs(env cli.Env, staging string) {
	entries, err := os.ReadDir(staging)
	if err != nil {
		return
	}
	var helds []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, pullDirPrefix) {
			continue
		}
		if strings.HasSuffix(name, pullKeptSuffix) {
			sayKept(env, filepath.Join(staging, name))

			continue
		}
		if strings.HasSuffix(name, pullHeldSuffix) {
			helds = append(helds, filepath.Join(staging, name))

			continue
		}
		dir := filepath.Join(staging, name)
		if _, err := os.Lstat(dir + pullKeptSuffix); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if !unheld(dir, info) {
			continue
		}
		// A FILE A LOOP DEVICE BACKS may be written by a guest still running, and unlinking
		// it frees nothing: an older billet's pull, killed under its completion, marked
		// nothing (#1577).
		if backs, known := backsLoopDevice(dir); backs || !known {
			why := "a loop device is attached to a file in it"
			if !backs {
				why = "could not tell whether a loop device is attached to a file in it"
			}
			fmt.Fprintf(env.Stdout, "warning: leaving %s, which no pull holds: %s\n", dir, why)

			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(env.Stdout, "warning: could not remove %s, which no pull holds: %v\n", dir, err)

			continue
		}
		_ = os.Remove(dir + pullHeldSuffix)
		fmt.Fprintf(env.Stdout, "removed %s, which a pull that ended without cleaning up left behind\n", dir)
	}
	// A LOCK WHOSE DIRECTORY IS GONE is one a pull killed between the two left, or one
	// whose directory was removed above.
	for _, held := range helds {
		removeOrphanLock(held)
	}
}

// sayKept says a kept directory is left, and what releases it, or removes a mark whose
// directory is gone.
func sayKept(env cli.Env, mark string) {
	dir := strings.TrimSuffix(mark, pullKeptSuffix)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(mark)

		return
	}
	fmt.Fprintf(env.Stdout, "leaving %s, marked kept: once no loop device or microVM holds it and nobody "+
		"needs it, remove it and %s\n", dir, mark)
}

// removeOrphanLock removes held, a pull's lock whose directory is gone, while holding it,
// so a pull waiting to take it wakes only once it is gone and makes another.
func removeOrphanLock(held string) {
	f, err := os.OpenFile(held, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return
	}
	if _, err := os.Lstat(strings.TrimSuffix(held, pullHeldSuffix)); errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(held)
	}
}

// sysBlock is where the kernel lists block devices, and devDir where their nodes are;
// loopBacking asks a loop device which file it backs. Each is a test's seam.
var (
	sysBlock    = "/sys/block"
	devDir      = "/dev"
	loopBacking = readLoopBacking
)

// loopAskBound is how long one loop device may take to say what it backs: opening one
// waits on its lock, and asking it stats its file, which a hung network filesystem holds
// for ever. A test's seam.
var loopAskBound = 5 * time.Second

// errLoopAskBound is a loop device that did not say what it backs within loopAskBound.
var errLoopAskBound = errors.New("the loop device did not answer within its bound")

// askLoop is loopBacking, which an unanswered device's ask leaves running past
// loopAskBound and answers as could-not-tell.
func askLoop(name string) (loopFile, bool, error) {
	type answer struct {
		file     loopFile
		attached bool
		err      error
	}
	answered := make(chan answer, 1)
	ask := loopBacking
	go func() {
		file, attached, err := ask(name)
		answered <- answer{file, attached, err}
	}()
	wait := time.NewTimer(loopAskBound)
	defer wait.Stop()
	select {
	case a := <-answered:
		return a.file, a.attached, a.err
	case <-wait.C:
		return loopFile{}, false, fmt.Errorf("%s: %w", name, errLoopAskBound)
	}
}

// loopFile is a file as a loop device holds it: its device and inode.
type loopFile struct {
	dev, ino uint64
}

// backsLoopDevice reports whether a loop device backs a file in dir (its first answer),
// and whether that could be told (its second). It compares the files by device and
// inode, never by path, which the attacher spelled through its own mounts; a file already
// unlinked is no longer in dir, and removing dir frees nothing of it either way. Off Linux,
// with no block devices listed, no loop device backs anything; on Linux a list that
// cannot be read, or a device that cannot be asked, is could-not-tell.
func backsLoopDevice(dir string) (bool, bool) {
	devices, err := os.ReadDir(sysBlock)
	if errors.Is(err, os.ErrNotExist) && runtime.GOOS != "linux" {
		return false, true
	}
	if err != nil {
		return false, false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, false
	}
	files := map[loopFile]bool{}
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(dir, entry.Name()))
		if err != nil {
			return false, false
		}
		if !info.Mode().IsRegular() {
			continue
		}
		id, ok := fileIdentity(info)
		if !ok {
			return false, false
		}
		files[id] = true
	}
	if len(files) == 0 {
		return false, true
	}
	for _, device := range devices {
		if !strings.HasPrefix(device.Name(), "loop") {
			continue
		}
		file, attached, err := askLoop(device.Name())
		if err != nil {
			return false, false
		}
		if attached && files[file] {
			return true, true
		}
	}

	return false, true
}

// unheld reports whether no running pull holds dir.
func unheld(dir string, info os.FileInfo) bool {
	held := dir + pullHeldSuffix
	if _, err := os.Lstat(held); errors.Is(err, os.ErrNotExist) {
		return time.Since(info.ModTime()) > unheldStagingAge
	}

	return free(held)
}

// free reports whether the lock at held is held by nobody, taking it and giving it back
// by closing it. A lock that cannot be opened is held, as far as this can tell.
func free(held string) bool {
	f, err := os.OpenFile(held, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
}

// downloadAttempts is how many times a pull asks for one asset whose transfer failed
// (#1577): a connection reset partway through a 1.9 GiB part ended the whole pull, and
// the next began its downloads again from the first.
const downloadAttempts = 3

// downloadBackoff is the wait before each attempt after the first, times its number.
const downloadBackoff = 15 * time.Second

// downloadAsset runs download, the download of the asset name, asking again a transfer
// that failed (imagesource.ErrTransfer), downloadAttempts times in all, waiting backoff
// times the attempt's number before each; any other failure (a digest or a length that
// does not match, a refusal) is the bytes or the source's answer, and is not asked again.
func downloadAsset(ctx context.Context, env cli.Env, download func(context.Context) error, name string,
	backoff time.Duration,
) error {
	var err error
	for attempt := 1; attempt <= downloadAttempts; attempt++ {
		if err = download(ctx); err == nil || !errors.Is(err, imagesource.ErrTransfer) || attempt == downloadAttempts {
			return err
		}
		// A PULL THAT ENDED (its budget, a signal) asks nothing again.
		if ctx.Err() != nil {
			return err
		}
		fmt.Fprintf(env.Stdout, "the download of %s failed in its transfer; asking again (%d of %d): %v\n",
			name, attempt+1, downloadAttempts, err)
		wait := time.NewTimer(time.Duration(attempt) * backoff)
		select {
		case <-ctx.Done():
			wait.Stop()

			return err
		case <-wait.C:
		}
	}

	return err
}

// A PULL'S BUDGET IS ITS IMAGE'S SIZE (#1577). A pull downloads, decompresses, completes
// and imports what its manifest publishes, and on an m8id.xlarge an image of 13.7 GiB as
// published, completed with google-chrome, took about seventy minutes (2026-12-06): an
// outer timer of an hour killed it in its import, every time. So a pull bounds itself,
// from its manifest, at pullBudgetBase and pullBudgetPerGiB a gibibyte it publishes,
// twice what was measured, and the completion's own bound when its image leaves
// components out. A caller's timer may be shorter, as the refresh unit's two hours are
// for an image that is completed, and then it is the caller's signal that ends the pull,
// through the same cleanup; the pool prelude's six hours are only a backstop.
const (
	pullBudgetBase   = 30 * time.Minute
	pullBudgetPerGiB = 10 * time.Minute
)

// manifestBound is how long a pull may take to read a usable manifest, before its budget
// is sized: the cluster's answers, the channel, the manifest and its signature are small,
// and a fetch that stops after its headers would otherwise hold a pull for the caller's
// whole backstop. A test's seam.
var manifestBound = 15 * time.Minute

// errNoManifest is a pull that read no usable manifest within its bound.
var errNoManifest = errors.New("billet images pull: no usable manifest was read, or the cluster " +
	"did not answer, within its bound")

// errPullBudget is a pull that ran past its budget.
var errPullBudget = errors.New("billet images pull: the pull ran past its budget for its image's size")

// pullBudget is how long a pull of what m publishes may run, completion the bound a
// completion microVM is given: an image that leaves components out may be completed, and
// the budget is never what cuts a completion its own bound allows.
func pullBudget(m *imagesource.Manifest, completion time.Duration) time.Duration {
	var published int64
	for _, a := range m.Downloads() {
		published += a.Size
	}
	budget := pullBudgetBase + time.Duration(float64(pullBudgetPerGiB)*float64(published)/float64(1<<30))
	if len(m.Components) > 0 {
		budget += completion
	}

	return budget
}

package images

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	pullDirPattern = "pull-*"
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
	held, err := os.CreateTemp(staging, pullDirPattern+pullHeldSuffix)
	if err != nil {
		return "", nil, fmt.Errorf("billet images pull: cannot stage in %s: %w", staging, err)
	}
	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = held.Close()
		_ = os.Remove(held.Name())

		return "", nil, fmt.Errorf("billet images pull: cannot hold %s: %w", held.Name(), err)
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

// keepPullDir marks dir kept, so no sweep removes it: a pull keeps its staging for an
// operator who asked to inspect it, or beside a completion microVM not proved gone, which
// may still be writing the file it was given. Removing it is a person's.
func keepPullDir(dir string) {
	if f, err := os.OpenFile(dir+pullKeptSuffix, os.O_CREATE|os.O_WRONLY|unix.O_NOFOLLOW, 0o600); err == nil {
		_ = f.Close()
	}
}

// sweepPullDirs removes from staging every pull's directory no running pull holds: one
// whose lock beside it this takes, or one with none beside it older than
// unheldStagingAge. It says what it removed, and what it could not tell it may remove it
// leaves.
func sweepPullDirs(env cli.Env, staging string) {
	dirs, err := filepath.Glob(filepath.Join(staging, pullDirPattern))
	if err != nil {
		return
	}
	for _, dir := range dirs {
		if strings.HasSuffix(dir, pullHeldSuffix) || strings.HasSuffix(dir, pullKeptSuffix) {
			continue
		}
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
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(env.Stdout, "warning: could not remove %s, which no pull holds: %v\n", dir, err)

			continue
		}
		_ = os.Remove(dir + pullHeldSuffix)
		fmt.Fprintf(env.Stdout, "removed %s, which a pull that ended without cleaning up left behind\n", dir)
	}
	// A LOCK WHOSE DIRECTORY IS GONE is one a pull killed between the two left, or one
	// whose directory was removed above.
	helds, err := filepath.Glob(filepath.Join(staging, pullDirPattern+pullHeldSuffix))
	if err != nil {
		return
	}
	for _, held := range helds {
		if _, err := os.Lstat(strings.TrimSuffix(held, pullHeldSuffix)); errors.Is(err, os.ErrNotExist) && free(held) {
			_ = os.Remove(held)
		}
	}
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
// that failed (imagesource.ErrTransfer) up to downloadAttempts times, waiting backoff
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
// twice what was measured; a caller's own timer is only a backstop above that.
const (
	pullBudgetBase   = 30 * time.Minute
	pullBudgetPerGiB = 10 * time.Minute
)

// errPullBudget is a pull that ran past its budget.
var errPullBudget = errors.New("billet images pull: the pull ran past its budget for its image's size")

// pullBudget is how long a pull of what m publishes may run.
func pullBudget(m *imagesource.Manifest) time.Duration {
	var published int64
	for _, a := range m.Downloads() {
		published += a.Size
	}

	return pullBudgetBase + time.Duration(float64(pullBudgetPerGiB)*float64(published)/float64(1<<30))
}

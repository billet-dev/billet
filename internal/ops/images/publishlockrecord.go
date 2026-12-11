package images

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/store/ceph"
)

// A KILLED PULL'S PUBLISH LOCK (#1536). A pull killed while it imports leaves the cluster's
// publish lock held under its cookie, and every publisher refuses for ceph.StaleLockAfter (six
// hours). So a pull records the cookie it takes the lock under beside its staging directory,
// and a later pull that proves that pull gone (its lock beside the directory free or removed)
// removes the publish lock by that cookie, and only if the cluster still holds it under it.
const pullPublishLockSuffix = ".publish-lock"

// maxPublishLockRecord bounds a record read: a cookie is far shorter.
const maxPublishLockRecord = 512

// publishLockRemover is a store that records a pull's publish locks and removes one whose
// pull is proved gone: the Ceph store.
type publishLockRemover interface {
	RecordPublishLocks(r ceph.PublishLockRecorder)
	RemoveDeadPublishLock(ctx context.Context, cookie string) (bool, error)
}

// recordPublishLocksBeside has store record each publish lock it takes beside the pull's staging
// directory dir, and forget it once the lock is released; a store that takes none is left alone.
func recordPublishLocksBeside(store any, dir string) {
	remover, ok := store.(publishLockRemover)
	if !ok {
		return
	}

	record := dir + pullPublishLockSuffix

	remover.RecordPublishLocks(ceph.PublishLockRecorder{
		Record: func(cookie string) error {
			_, err := durablefile.Installer{}.Install(filepath.Dir(record), filepath.Base(record), 0o600,
				func(w io.Writer) error {
					_, err := io.WriteString(w, cookie)

					return err
				})

			return err
		},
		Forget: func(cookie string) {
			if recorded, err := readPublishLockRecord(record); err == nil && recorded == cookie {
				_ = os.Remove(record)
			}
		},
	})
}

// readPublishLockRecord reads a record, following no link, refusing one that is not a
// publisher's cookie.
func readPublishLockRecord(path string) (string, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxPublishLockRecord+1))
	if err != nil {
		return "", err
	}

	cookie := strings.TrimSpace(string(raw))
	if len(raw) > maxPublishLockRecord || !ceph.IsPublishCookie(cookie) {
		return "", errors.New("not a publish lock's cookie")
	}

	return cookie, nil
}

// sweepDeadPublishLocks removes, through store, the publish lock each record in staging names
// whose pull is proved gone, and the record once the cluster holds no lock under it. A record
// whose pull may still run, or whose lock could not be read or removed, is kept, said, and asked
// again by the next pull.
func sweepDeadPublishLocks(ctx context.Context, env cli.Env, staging string, store any) {
	remover, ok := store.(publishLockRemover)
	if !ok {
		return
	}

	records, err := filepath.Glob(filepath.Join(staging, pullDirPattern+pullPublishLockSuffix))
	if err != nil {
		return
	}

	for _, record := range records {
		if !pullGone(strings.TrimSuffix(record, pullPublishLockSuffix) + pullHeldSuffix) {
			continue
		}

		cookie, err := readPublishLockRecord(record)
		if err != nil {
			fmt.Fprintf(env.Stdout, "warning: leaving %s, which could not be read as a publish lock's "+
				"record: %v\n", record, err)

			continue
		}

		removed, err := remover.RemoveDeadPublishLock(ctx, cookie)
		if err != nil {
			fmt.Fprintf(env.Stdout, "warning: the publish lock a pull that ended without releasing it took "+
				"is kept for now, and asked again by the next pull: %v\n", err)

			continue
		}

		if removed {
			fmt.Fprintf(env.Stdout, "removed the publish lock %s, which a pull that ended without "+
				"releasing it held\n", cookie)
		}

		_ = os.Remove(record)
	}
}

// pullGone reports whether the pull whose lock is held is proved gone: its lock removed, or
// free to take. A lock that cannot be opened for another reason may still be held.
func pullGone(held string) bool {
	f, err := os.OpenFile(held, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}

	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	// TAKEN AND GIVEN BACK AT ONCE: a free lock is a pull that ended, since a running one holds
	// its lock for as long as it runs.
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return false
	}

	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)

	return true
}

//go:build linux

package guestcgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// controllers are the ones a launch is limited by.
const controllers = "+pids +memory"

// Delegate is the agent's, as root: it makes the subtree name under the cgroup v2 mount, with
// pids and memory enabled down to every launch, the launches' limits set and root's, and gives
// the engine (uid, gid) the launches directory and the subtree's cgroup.procs alone.
// It answers the subtree's directory. Anything it cannot do is ErrNotDelegable, an existing
// subtree among them, so a session never starts without its limits.
func Delegate(mount, name string, uid, gid int, lim Limits) (string, error) {
	if err := validName(name); err != nil {
		return "", errors.Join(ErrNotDelegable, err)
	}

	if lim.Pids <= 0 || lim.MemoryBytes <= 0 {
		return "", fmt.Errorf("%w: limits %+v", ErrNotDelegable, lim)
	}

	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return "", fmt.Errorf("%w: %s is not a cgroup v2 mount", ErrNotDelegable, mount)
	}

	// THE CONTROLLERS AT THE MOUNT, which every level below can enable only if this one has.
	if err := enable(mount); err != nil {
		return "", err
	}

	dir := filepath.Join(mount, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
	}

	engine, launches := filepath.Join(dir, EngineLeaf), filepath.Join(dir, Launches)

	steps := []func() error{
		func() error { return os.Mkdir(engine, 0o755) },
		func() error { return os.Mkdir(launches, 0o755) },
		func() error { return enable(dir) },
		func() error { return enable(launches) },
		func() error { return write(filepath.Join(launches, "pids.max"), strconv.Itoa(lim.Pids)) },
		func() error {
			return write(filepath.Join(launches, "memory.max"), strconv.FormatInt(lim.MemoryBytes, 10))
		},
		// THE ENGINE'S, AND NOTHING MORE: the subtree's cgroup.procs, which cloning a child
		// from its leaf into a launch's needs (the common ancestor's), and the launches
		// directory it makes leaves in, with its cgroup.procs. Never a limit, a
		// subtree_control, the subtree's directory or its own leaf, which the agent starts it
		// into.
		func() error { return os.Chown(filepath.Join(dir, "cgroup.procs"), uid, gid) },
		func() error { return os.Chown(launches, uid, gid) },
		func() error { return os.Chown(filepath.Join(launches, "cgroup.procs"), uid, gid) },
	}

	for _, step := range steps {
		if err := step(); err != nil {
			_ = os.Remove(engine)
			_ = os.Remove(launches)
			_ = os.Remove(dir)

			return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
		}
	}

	return dir, nil
}

// enable enables the launches' controllers in dir's subtree_control: the kernel refuses the
// write whole if any of them cannot be, so its error alone is the refusal.
func enable(dir string) error {
	control := filepath.Join(dir, "cgroup.subtree_control")

	if err := write(control, controllers); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNotDelegable, control, err)
	}

	return nil
}

func write(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}

	_, werr := f.WriteString(value)
	cerr := f.Close()

	return errors.Join(werr, cerr)
}

// Launch is one launch's leaf, the engine's: every process of the launch starts into it
// (CLONE_INTO_CGROUP through FD), and it is ended and removed whole.
type Launch struct {
	dir string
	fd  *os.File
}

// NewLaunch makes the leaf name under the subtree's launches and opens it for a clone into it.
func NewLaunch(subtree, name string) (*Launch, error) {
	if err := validName(name); err != nil {
		return nil, err
	}

	dir := filepath.Join(subtree, Launches, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}

	fd, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.Remove(dir)

		return nil, err
	}

	return &Launch{dir: dir, fd: fd}, nil
}

// FD is the leaf's descriptor, for SysProcAttr.CgroupFD with UseCgroupFD.
func (l *Launch) FD() int { return int(l.fd.Fd()) }

// Populated says whether any process of the launch runs, as the kernel's cgroup.events says:
// an error is could-not-tell, never empty.
func (l *Launch) Populated() (bool, error) {
	raw, err := os.ReadFile(filepath.Join(l.dir, "cgroup.events"))
	if err != nil {
		return false, err
	}

	return parsePopulated(string(raw))
}

// endPoll is how often End reads the leaf again while it is populated.
const endPoll = 20 * time.Millisecond

// End kills every process of the launch and answers once none remains, or ctx's error: the
// kill is asked again while the leaf is populated, since a process forked while one pass ran is
// past it.
func (l *Launch) End(ctx context.Context) error {
	for {
		populated, err := l.Populated()
		if err != nil {
			return err
		}

		if !populated {
			return nil
		}

		if err := write(filepath.Join(l.dir, "cgroup.kill"), "1"); err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(endPoll):
		}
	}
}

// Remove closes the leaf and removes it, the proof that it is empty and nothing more can start
// in it: the kernel refuses to remove a populated cgroup (EBUSY).
func (l *Launch) Remove() error {
	_ = l.fd.Close()

	return os.Remove(l.dir)
}

//go:build linux

package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/state"
)

// The computes the live CephFS test's keys are named for, one an owner.
const (
	liveCephComputeOwner = "c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0"
	liveCephComputeHeld  = "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"
)

// liveCephReady is a removal's ready: a minute, asked now.
func liveCephReady(ctx context.Context) (context.Context, context.CancelFunc, error) {
	c, cancel := context.WithTimeout(ctx, time.Minute)

	return c, cancel, nil
}

// cephCleanupReserve is what the CephFS test's run leaves of its binary's deadline for its endings, the worst they
// take when the daemon and the cluster both stall: a mount's container settled twice (three minutes), its ceph-fuse
// waited for and killed, twice where a session is abandoned (two minutes), the abandoned session's detach (twenty
// seconds) and the teardown's detaches (a minute together), the session joined twice (forty seconds), the image
// check's container settled twice (three minutes), the cluster's cleanup (two minutes), and a minute to spare.
const cephCleanupReserve = 13 * time.Minute

// liveContainerLabel is the label key every container the CephFS test makes carries, its value one container's alone;
// the test removes only containers that carry its own value, found by that label, by their ids.
const liveContainerLabel = "dev.billet.live-test"

// dockerWithin runs docker with args within d and ctx, answering its standard output and its standard error apart.
func dockerWithin(ctx context.Context, d time.Duration, args ...string) (string, string, error) {
	c, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(c, "docker", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second

	err := cmd.Run()

	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

// settleContainers is settleContainersOnce asked a second time where the first did not prove every container
// carrying label gone, so a daemon that recovers just past one budget is still asked: every container the test makes
// is settled this way, created, started or not, and nowhere a third time.
func settleContainers(ctx context.Context, label string, watch bool) error {
	first := settleContainersOnce(ctx, label, watch)
	if first == nil {
		return nil
	}

	if second := settleContainersOnce(ctx, label, watch); second != nil {
		return errors.Join(first, second)
	}

	return nil
}

// settleContainersOnce removes every container carrying label and proves none left, within a minute and a half of
// its own whatever ctx's deadline (a teardown's must not be cut short), every docker command and pause inside that
// budget:
// listed by the label alone (`docker ps -aq`, which answers ids or nothing, never prose to be matched), each found
// removed by its id with its anonymous volumes, and done only on two consecutive listings that answer nothing and
// complete within the budget. Where watch says a create's outcome is unknown (the daemon may still register its
// container), the last of those listings must also begin after a minute's watch. Anything else is LEFT?.
func settleContainersOnce(ctx context.Context, label string, watch bool) error {
	began := time.Now()
	watchUntil := began

	if watch {
		watchUntil = began.Add(time.Minute)
	}

	giveUp := began.Add(time.Minute + 30*time.Second)

	budget, cancel := context.WithDeadline(context.WithoutCancel(ctx), giveUp)
	defer cancel()

	absent := 0

	var last error

	for {
		asked := time.Now()
		ids, stderr, err := dockerWithin(budget, 15*time.Second, "ps", "--all", "--quiet", "--no-trunc", "--filter",
			"label="+liveContainerLabel+"="+label)

		switch {
		case err != nil:
			absent, last = 0, fmt.Errorf("docker ps for %s: %w: %s", label, err, stderr)
		case ids == "":
			absent++
		default:
			absent, last = 0, fmt.Errorf("containers %s are still there", strings.Join(strings.Fields(ids), ", "))

			if _, stderr, err := dockerWithin(budget, 15*time.Second,
				append([]string{"rm", "--force", "--volumes"}, strings.Fields(ids)...)...); err != nil {
				last = errors.Join(last, fmt.Errorf("docker rm: %w: %s", err, stderr))
			}
		}

		// PROVED ONLY WITHIN ITS BUDGET, by the clock: a listing that answered after it is no proof.
		if absent >= 2 && !asked.Before(watchUntil) && time.Now().Before(giveUp) {
			return nil
		}

		select {
		case <-budget.Done():
			if last == nil {
				last = errors.New("no container's absence was proved within its budget")
			}

			return fmt.Errorf("LEFT?: containers labelled %s=%s: %w", liveContainerLabel, label, last)
		case <-time.After(3 * time.Second):
		}
	}
}

// createContainer creates a container from args within ctx, never started, labelled label, and answers its id. A
// create that failed for any reason is taken as one whose outcome is unknown (a daemon's words are not parsed for
// whether it registered anything), and whatever carries label is removed and proved gone, watched a whole minute.
func createContainer(ctx context.Context, label string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	id, stderr, err := dockerWithin(ctx, time.Minute, append([]string{"create", "--label",
		liveContainerLabel + "=" + label}, args...)...)
	if err == nil && id != "" && !strings.ContainsAny(id, " \n") {
		return id, nil
	}

	return "", errors.Join(fmt.Errorf("docker create: %w: %s", err, stderr), settleContainers(ctx, label, true))
}

// liveImageWithoutVolumes is image's immutable id, held to being on this host already and to declaring no volume: a
// container of an image that declares one is given an anonymous volume, which Docker drops from its listings before
// it removes it and does not say when that removal fails, so a container proved gone would not prove the volume gone.
func liveImageWithoutVolumes(ctx context.Context, image string) (string, error) {
	// THE CONFIG AS JSON, decoded here: a daemon that omits Volumes where an image declares none (Docker 29, measured
	// 2026-12-19) fails a template that names it.
	out, stderr, err := dockerWithin(ctx, 30*time.Second, "image", "inspect", "--format",
		"{{.Id}} {{json .Config}}", image)
	if err != nil {
		return "", fmt.Errorf("docker image inspect %s (it must be on this host already): %w: %s", image, err, stderr)
	}

	id, raw, ok := strings.Cut(out, " ")
	if !ok || !strings.HasPrefix(id, "sha256:") {
		return "", fmt.Errorf("docker image inspect %s answered %q, not an id and its config", image, out)
	}

	// A CONFIG THAT IS THERE: JSON's null would leave a struct untouched and pass, so a pointer is read and held.
	var cfg *struct {
		Volumes map[string]json.RawMessage `json:"Volumes"`
	}

	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return "", fmt.Errorf("read image %s's config: %w", image, err)
	}

	if cfg == nil {
		return "", fmt.Errorf("image %s has no config to read its volumes from (%q)", image, raw)
	}

	if len(cfg.Volumes) != 0 {
		return "", fmt.Errorf("the image %s declares volumes %v, which a container's removal would not be proved to "+
			"remove", image, slices.Sorted(maps.Keys(cfg.Volumes)))
	}

	return id, nil
}

// newLiveLabel is a label value of the run's own for one container.
func newLiveLabel() (string, error) {
	var unique [8]byte
	if _, err := rand.Read(unique[:]); err != nil {
		return "", err
	}

	return hex.EncodeToString(unique[:]), nil
}

// fuseRegistered is nil once the kernel's FUSE device is registered and /dev/fuse is that device: the misc class
// lists it (only a registered driver is listed), and its major and minor are /dev/fuse's.
func fuseRegistered() error {
	raw, err := os.ReadFile("/sys/class/misc/fuse/dev")
	if err != nil {
		return err
	}

	var major, minor uint32
	if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d:%d", &major, &minor); err != nil {
		return fmt.Errorf("read the misc class's fuse device: %w", err)
	}

	var st unix.Stat_t
	if err := unix.Stat("/dev/fuse", &st); err != nil {
		return err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(st.Rdev) != major || unix.Minor(st.Rdev) != minor {
		return fmt.Errorf("/dev/fuse is not the registered fuse device %d:%d", major, minor)
	}

	return nil
}

// mountedAt reports whether path is a mount point in this process's mount table, read without touching any mounted
// filesystem: its mount point fields decoded from the table's octal escapes. A table it cannot read is an error.
func mountedAt(path string) (bool, error) {
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}

	for line := range strings.SplitSeq(string(table), "\n") {
		if point, ok := mountPointOf(line); ok && point == path {
			return true, nil
		}
	}

	return false, nil
}

// soleMountAt is the one mount at path in this process's mount table: its mount id and its filesystem type, and how
// many mounts the table lists there. Which of two stacked mounts is on top is not read from the table's order, which
// is the mount ids' and not the stack's (a mount propagated in can be placed beneath one already there), so two or
// more is a stack its caller never takes for its own. A table it cannot read is an error, never no mount.
func soleMountAt(path string) (string, string, int, error) {
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", "", 0, err
	}

	return soleMountIn(string(table), path)
}

// soleMountIn is soleMountAt over a mount table's text.
func soleMountIn(table, path string) (string, string, int, error) {
	var id, fstype string

	n := 0

	for line := range strings.SplitSeq(table, "\n") {
		point, ok := mountPointOf(line)
		if !ok || point != path {
			continue
		}

		// THE TYPE FOLLOWS THE " - " SEPARATOR, after the optional fields.
		_, after, ok := strings.Cut(line, " - ")
		if !ok {
			return "", "", 0, fmt.Errorf("a mount table line at %s has no separator", path)
		}

		id, fstype = strings.Split(line, " ")[0], strings.Split(after, " ")[0]
		n++
	}

	if n != 1 {
		id, fstype = "", ""
	}

	return id, fstype, n, nil
}

// mountPointOf is the mount point a line of /proc/self/mountinfo names, decoded: its fifth field, the fields split on
// the table's own separator, an ASCII space, never on other whitespace a path may hold unescaped.
func mountPointOf(line string) (string, bool) {
	fields := strings.Split(line, " ")
	if len(fields) <= 4 {
		return "", false
	}

	return unescapeMountField(fields[4]), true
}

// unescapeMountField decodes the kernel's octal escapes (\040 for a space, and so on) in a mount table field.
func unescapeMountField(f string) string {
	var b strings.Builder

	for i := 0; i < len(f); i++ {
		if f[i] == '\\' && i+3 < len(f) {
			if n, err := strconv.ParseUint(f[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3

				continue
			}
		}

		b.WriteByte(f[i])
	}

	return b.String()
}

// throughCephHome mounts home with its own key at a directory of its own under the host's temporary directory,
// with ceph-fuse in the foreground under this call's watch, and runs do on the mounted root's descriptor, proved
// the mount's by its device, never the directory under it.
//
// EVERYTHING THAT TOUCHES THE MOUNTED FILESYSTEM runs in one session goroutine (opening and proving its root, the
// work, and closing the root), under a bound; whether the directory is mounted is read from the mount table alone,
// which touches no mounted filesystem. The teardown is one sequence, each step bounded on its own: an unmount asked
// gently, ceph-fuse ended (killed where it does not end) and reaped, a lazy detach wherever the table still shows the
// mount (or cannot be read), and the directory, which no test removes recursively, removed only once the table shows
// it is no mount. A session that outlasts its bound, or a ceph-fuse that ends under it, has ceph-fuse killed and the
// mount detached first, which fails what the session is blocked on, and is joined before the teardown ends.
//
// IN A CONTAINER WHERE image NAMES ONE (a Ceph image holding ceph-fuse, run by docker), so a host that must have
// nothing installed is changed by nothing: the container is given /dev/fuse, the conf and keyring read-only, the
// host's network, and the mount directory bound with rshared propagation, so the mount it makes is the host's at
// that same directory, where the session finds it. Its end is the container's: found by a label of its own, and
// killed and removed by its id.
func throughCephHome(ctx context.Context, conf, image string, home agentauth.Home, keyringDir string,
	do func(ctx context.Context, root int) error,
) error {
	keyring := filepath.Join(keyringDir, "home.keyring")
	if err := os.WriteFile(keyring, []byte("[client."+home.Entity+"]\n\tkey = "+home.Key.Reveal()+"\n"),
		0o600); err != nil {
		return err
	}

	// NOT t.TempDir, whose removal is recursive and would walk a mount left attached; and named as the mount table
	// names it, every link resolved.
	made, err := os.MkdirTemp("", "billet-cephfs-home-")
	if err != nil {
		return err
	}

	abs, err := filepath.Abs(made)
	if err != nil {
		return errors.Join(err, os.Remove(made))
	}

	dir, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return errors.Join(err, os.Remove(made))
	}

	var under unix.Stat_t
	if err := unix.Lstat(dir, &under); err != nil {
		return errors.Join(err, os.Remove(dir))
	}

	// NOTHING BUT ROOT CAN PUT ANOTHER DIRECTORY AT ITS PATH: the directory is root's and 0700, and its parent root's,
	// either writable by root alone or sticky, so no one else may rename an entry of it (the ancestors are the host's
	// temporary directory's). The unmount and the removal below name it by its path, and this is what holds that path
	// to it.
	var parent unix.Stat_t
	if err := unix.Stat(filepath.Dir(dir), &parent); err != nil {
		return errors.Join(err, os.Remove(dir))
	}

	if under.Uid != 0 || under.Mode&0o077 != 0 || parent.Uid != 0 ||
		(parent.Mode&0o022 != 0 && parent.Mode&unix.S_ISVTX == 0) {
		return errors.Join(fmt.Errorf("%s and its parent are not root's alone, so its path does not hold it", dir),
			os.Remove(dir))
	}

	var out bytes.Buffer

	fuse := []string{"ceph-fuse", "-f", "--conf", conf, "--id", home.Entity, "--keyring", keyring,
		"--client_fs", home.FS, "-r", home.Path, dir}

	// THE CONTAINER'S LABEL, this mount's alone, by which every container it made is found, killed and removed.
	var label string

	if image != "" {
		var err error
		if label, err = newLiveLabel(); err != nil {
			return errors.Join(err, os.Remove(dir))
		}

		// CREATED, THEN STARTED BY ITS ID: a create whose answer is lost is settled by its label, so nothing the
		// daemon registers late outlives the run. NEVER A PULL, which the daemon would keep; and every bind by
		// --mount, which refuses a missing source rather than making one on the host as -v does.
		id, err := createContainer(ctx, label, append([]string{"--rm", "--pull=never", "--network", "host",
			"--device", "/dev/fuse", "--cap-add", "SYS_ADMIN", "--security-opt", "apparmor=unconfined",
			"--mount", "type=bind,src=" + conf + ",dst=" + conf + ",readonly",
			"--mount", "type=bind,src=" + keyring + ",dst=" + keyring + ",readonly",
			"--mount", "type=bind,src=" + dir + ",dst=" + dir + ",bind-propagation=rshared",
			image}, fuse...)...)
		if err != nil {
			return errors.Join(err, os.Remove(dir))
		}

		fuse = []string{"docker", "start", "--attach", id}
	}

	cmd := exec.Command(fuse[0], fuse[1:]...) //nolint:noctx // its end is this call's to judge: killed, then detached
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second

	// NOTHING STARTED PAST THE RUN'S DEADLINE: a container created as it ended is removed instead.
	startErr := ctx.Err()
	if startErr == nil {
		startErr = cmd.Start()
	}

	if startErr != nil {
		var settledErr error
		if label != "" {
			settledErr = settleContainers(ctx, label, false)
		}

		return errors.Join(startErr, settledErr, os.Remove(dir))
	}

	exited := make(chan error, 1)

	go func() { exited <- cmd.Wait() }()

	var (
		waited bool
		// asked is set once this call asked ceph-fuse to end (an unmount or a kill); an end before it is its own,
		// and unexpected is what it said.
		asked      bool
		unexpected error
	)

	// took records ceph-fuse's end, its error and output read only once Wait has returned.
	took := func(err error) {
		waited = true

		if !asked {
			status := "exit 0"
			if err != nil {
				status = err.Error()
			}

			unexpected = fmt.Errorf("ceph-fuse ended before it was asked to (%s): %s", status,
				strings.TrimSpace(out.String()))
		}
	}

	// awaitExit takes ceph-fuse's end within d, false where it has not ended; d of zero takes one already there,
	// never losing it to a timer ready at the same moment.
	awaitExit := func(d time.Duration) bool {
		if waited {
			return true
		}

		if d <= 0 {
			select {
			case err := <-exited:
				took(err)
			default:
			}

			return waited
		}

		select {
		case err := <-exited:
			took(err)
		case <-time.After(d):
		}

		return waited
	}

	// fusermount runs fusermount with args within a bound of its own.
	fusermount := func(args ...string) error {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()

		var o bytes.Buffer

		um := exec.CommandContext(c, "fusermount", args...)
		um.Stdout, um.Stderr = &o, &o
		// A DESCENDANT HOLDING ITS OUTPUT never keeps it past its bound.
		um.WaitDelay = 5 * time.Second

		if err := um.Run(); err != nil {
			return fmt.Errorf("fusermount %v: %w: %s", args, err, strings.TrimSpace(o.String()))
		}

		return nil
	}

	// ourMount is the mount id the session saw ceph-fuse's mount come up under, at the directory.
	var ourMount atomic.Pointer[string]

	// ownMount is true on proof the directory holds this run's mount and nothing else: the table read, one mount at
	// the directory, ceph-fuse's, and the one the session saw come up there where it saw one. False is no mount there;
	// anything else (an unreadable table, a stack, another filesystem or mount) is an error, and unmounts nothing.
	ownMount := func() (bool, error) {
		id, fstype, n, err := soleMountAt(dir)

		switch {
		case err != nil:
			return false, fmt.Errorf("the mount table could not be read: %w", err)
		case n == 0:
			return false, nil
		case n > 1:
			return false, fmt.Errorf("%d mounts are stacked at %s, which this run never makes", n, dir)
		case fstype != "fuse.ceph-fuse":
			return false, fmt.Errorf("the mount at %s is %s, not this run's ceph-fuse", dir, fstype)
		}

		if own := ourMount.Load(); own != nil && *own != id {
			return false, fmt.Errorf("the mount at %s is mount %s, not this run's %s", dir, id, *own)
		}

		return true, nil
	}

	// detach unmounts dir lazily as root (umount2 with MNT_DETACH), within a bound of its own. A ceph-fuse in a
	// container leaves the host a propagated copy of its mount, and once the container goes the kernel does not
	// propagate the unmount of the namespace that went to its peers: `fusermount -uz` left that copy in the table,
	// and a root lazy unmount removed it (measured on ubuntu-01, 2026-12-19). A directory that is no mount answers
	// EINVAL, which is nothing to undo.
	//
	// ONLY THE RUN'S OWN MOUNT, by ownMount: the one mount at the directory, ceph-fuse's, and once the session saw it
	// come up that very mount by its id; and the unmount follows no link. One detach at a time: one that has not
	// answered is never asked over, and its answer is kept for the teardown, which waits for it.
	var detaching chan error

	// awaitDetach takes an earlier detach's answer, waiting for it at most wait: whether it answered (true where none
	// is outstanding), and what it answered.
	awaitDetach := func(wait time.Duration) (bool, error) {
		if detaching == nil {
			return true, nil
		}

		var err error

		select {
		case err = <-detaching:
		default:
			if wait <= 0 {
				return false, fmt.Errorf("an earlier detach of %s has not answered", dir)
			}

			select {
			case err = <-detaching:
			case <-time.After(wait):
				return false, fmt.Errorf("an earlier detach of %s has not answered", dir)
			}
		}

		detaching = nil
		if err != nil && !errors.Is(err, unix.EINVAL) {
			return true, fmt.Errorf("an earlier detach of %s: %w", dir, err)
		}

		return true, nil
	}

	detach := func() error {
		if detaching != nil {
			return fmt.Errorf("an earlier detach of %s has not answered, so none is asked again", dir)
		}

		owned, err := ownMount()

		switch {
		case err != nil:
			return fmt.Errorf("%s is not detached: %w", dir, err)
		case !owned:
			return nil
		}

		done := make(chan error, 1)

		go func() { done <- unix.Unmount(dir, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW) }()

		select {
		case err := <-done:
			if err != nil && !errors.Is(err, unix.EINVAL) {
				return fmt.Errorf("detach %s: %w", dir, err)
			}

			return nil
		case <-time.After(20 * time.Second):
			detaching = done

			return fmt.Errorf("detach %s did not answer within 20s", dir)
		}
	}

	// stillMounted is the table's word, a table that cannot be read taken for a mount still there.
	stillMounted := func() bool {
		m, err := mountedAt(dir)

		return err != nil || m
	}

	// removeContainer kills and removes the container by its label, whatever its docker client did: a client that
	// ended can leave its container running, and a ceph-fuse in it mounting late. Settled once (settleContainers'
	// two settlings), its answer kept, so a second ask never spends a second budget.
	var (
		settled   bool
		settleErr error
	)

	removeContainer := func() error {
		if label == "" {
			return nil
		}

		if !settled {
			settled, settleErr = true, settleContainers(ctx, label, false)
		}

		return settleErr
	}

	// kill ends ceph-fuse and reaps it: its container found by its label and removed by its id (killing its client
	// would leave it running), and its client ended.
	kill := func() error {
		if label == "" && awaitExit(0) {
			return nil
		}

		wasAsked := asked
		asked = true

		var rmErr error

		if label != "" {
			rmErr = removeContainer()
			if rmErr == nil && awaitExit(15*time.Second) {
				return nil
			}

			if awaitExit(0) {
				return rmErr
			}
		}

		// ONE ALREADY DONE was not ended by this kill: its end, taken once Wait returns, is still its own. A failed
		// removal's error is kept whatever the kill does.
		if err := cmd.Process.Kill(); errors.Is(err, os.ErrProcessDone) {
			asked = wasAsked
		} else if err != nil {
			return errors.Join(rmErr, fmt.Errorf("kill ceph-fuse: %w", err))
		}

		if !awaitExit(15 * time.Second) {
			return errors.Join(rmErr, errors.New("ceph-fuse did not exit once killed"))
		}

		return rmErr
	}

	// teardown is the one sequence that undoes the mount, touching no mounted filesystem.
	teardown := func(gently bool) error {
		var errs []error

		// AN END ALREADY THERE is ceph-fuse's own, taken before anything here asks it to end; asked is set only
		// as an unmount or a kill is actually asked.
		awaitExit(0)

		// AN END THAT CAME AS THE TABLE WAS READ is still its own: taken once more just before the unmount is asked.
		if gently {
			owned, err := ownMount()

			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("%s is not unmounted gently: %w", dir, err))
			case owned && !awaitExit(0):
				asked = true

				if err := fusermount("-u", dir); err != nil {
					errs = append(errs, err)
				}
			}
		}

		// ENDED AND REAPED, gently where the unmount ended it, killed otherwise; the container found by its label and
		// removed by its id whatever its client did; and only then is the table read for the last time, so a mount ceph-fuse made late
		// is still seen.
		if !awaitExit(15 * time.Second) {
			if err := kill(); err != nil {
				errs = append(errs, err)
			}
		}

		if err := removeContainer(); err != nil {
			errs = append(errs, err)
		}

		// TWO DETACHES ASKED AT MOST, within one minute together, each only once the one before it answered: one
		// outstanding is waited for inside that minute and never asked over, so a retry is spent only on an answer,
		// however late it came, and never on a detach still running.
		detachesEnd := time.Now().Add(time.Minute)

		for attempts := 0; ; {
			answered, err := awaitDetach(time.Until(detachesEnd))
			if err != nil {
				errs = append(errs, err)
			}

			if !answered || attempts == 2 || !time.Now().Before(detachesEnd) || !stillMounted() {
				break
			}

			attempts++

			if err := detach(); err != nil {
				errs = append(errs, err)
			}
		}

		// WHAT IS LEFT, SAID AS IT IS: this run's mount still there, to be unmounted by hand; or a table that could
		// not be read, a stack or another mount, which this run never unmounts and no one should on its word.
		owned, err := ownMount()

		switch {
		case err != nil:
			return errors.Join(append(errs, fmt.Errorf("LEFT?: %s was not unmounted, and is not removed: %w", dir,
				err))...)
		case owned:
			return errors.Join(append(errs, fmt.Errorf("LEFT: %s is still mounted by this run's ceph-fuse; unmount "+
				"it by hand", dir))...)
		}

		// THE DIRECTORY MADE, AND NOTHING PUT AT ITS PATH SINCE, which only root could do.
		var now unix.Stat_t
		if err := unix.Lstat(dir, &now); err != nil || now.Dev != under.Dev || now.Ino != under.Ino {
			return errors.Join(append(errs, err, fmt.Errorf("LEFT: %s is not the directory this run made, so it is "+
				"not removed", dir))...)
		}

		return errors.Join(append(errs, os.Remove(dir))...)
	}

	sessionCtx, cancelSession := context.WithTimeout(ctx, 3*time.Minute)
	defer cancelSession()

	session := make(chan error, 1)

	go func() {
		session <- func() error {
			// THE MOUNT, by the table, within a minute.
			for deadline := time.Now().Add(time.Minute); ; {
				if id, fstype, n, err := soleMountAt(dir); err == nil && n == 1 && fstype == "fuse.ceph-fuse" {
					ourMount.Store(&id)

					break
				}

				if time.Now().After(deadline) {
					return errors.New("ceph-fuse did not mount within a minute")
				}

				select {
				case <-sessionCtx.Done():
					return sessionCtx.Err()
				case <-time.After(200 * time.Millisecond):
				}
			}

			root, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}

			var st unix.Stat_t
			if err := unix.Fstat(root, &st); err != nil || st.Dev == under.Dev {
				return errors.Join(errors.New("the root opened is not the mount's"), err, unix.Close(root))
			}

			// THE DESCRIPTOR IS THE SESSION'S, closed before it answers.
			return errors.Join(do(sessionCtx, root), unix.Close(root))
		}()
	}()

	// abandoned ends a session that will not end of itself: ceph-fuse killed and the mount detached, so what the
	// session is blocked on fails, then the session joined and the mount undone.
	abandoned := func(why error) error {
		cancelSession()

		killErr := kill()
		detachErr := detach()

		// AN END OF CEPH-FUSE'S OWN, found by the kill or the teardown, is read once both have run.
		select {
		case sErr := <-session:
			tErr := teardown(false)

			return errors.Join(why, unexpected, sErr, killErr, detachErr, tErr)
		case <-time.After(30 * time.Second):
			tErr := teardown(false)

			// THE TEARDOWN'S DETACHES may be what ends a session the first could not, so it is joined once more,
			// bounded.
			select {
			case sErr := <-session:
				return errors.Join(why, unexpected, sErr, killErr, detachErr, tErr)
			case <-time.After(10 * time.Second):
			}

			return errors.Join(why, unexpected, errors.New("LEFT?: the work on the home was not seen to end once "+
				"its ceph-fuse was ended and its mount detached"), killErr, detachErr, tErr)
		}
	}

	select {
	case err := <-session:
		// AN END OF CEPH-FUSE'S OWN, as the session answered or before the teardown asked, is kept: it may be why
		// the work failed.
		tErr := teardown(true)

		return errors.Join(err, unexpected, tErr)
	case err := <-exited:
		took(err)

		return abandoned(nil)
	case <-sessionCtx.Done():
		return abandoned(errors.New("the work on the home outlasted its bound"))
	}
}

// liveCephSetup is what a live CephFS test needs before it makes anything, or the test skipped or failed: the
// throwaway cluster's ceph.conf, the image ceph-fuse runs from ("" for the host's own), the homes' configuration, and
// a context that ends in time for the test's endings.
func liveCephSetup(t *testing.T) (context.Context, string, string, config.CephFSHomesConfig) {
	t.Helper()

	// NEVER PRODUCTION'S CLUSTER (#1701), refused before anything is made.
	conf := realsandbox.Homes(t)
	if conf == "" {
		t.Skip("BILLET_TEST_CEPHFS_CONF is unset")
	}

	if os.Geteuid() != 0 {
		t.Skip("ceph-fuse mounts the homes, which only root may do")
	}

	// THE MOUNT AND ITS UNDOING, both there before anything is made: ceph-fuse on the host, or docker and the image
	// it runs ceph-fuse from where BILLET_TEST_CEPHFS_FUSE_IMAGE names one.
	fuseImage := os.Getenv("BILLET_TEST_CEPHFS_FUSE_IMAGE")

	tools := []string{"ceph-fuse", "fusermount"}
	if fuseImage != "" {
		tools = []string{"docker", "fusermount"}
	}

	for _, bin := range tools {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s is needed to fill and list the homes: %v", bin, err)
		}
	}

	// FUSE REGISTERED ALREADY: opening /dev/fuse would otherwise have the kernel load its module, a change to the
	// host. Its misc device must be the one /dev/fuse names.
	if err := fuseRegistered(); err != nil {
		t.Fatalf("FUSE is not registered on this host, and opening /dev/fuse could load its module: %v", err)
	}

	// THE RUN ENDS BEFORE THE TEST BINARY'S DEADLINE, whose panic would skip every cleanup, with room for its endings;
	// and within eight minutes however long the binary allows.
	runEnd := time.Now().Add(8 * time.Minute)
	if dl, ok := t.Deadline(); ok && dl.Add(-cephCleanupReserve).Before(runEnd) {
		runEnd = dl.Add(-cephCleanupReserve)
	}

	if time.Until(runEnd) < 3*time.Minute {
		t.Fatalf("this test needs -test.timeout of 20m (at least 17m), leaving its endings %s; its run has %s",
			cephCleanupReserve, time.Until(runEnd).Round(time.Second))
	}

	ctx, cancelRun := context.WithDeadline(t.Context(), runEnd)
	t.Cleanup(cancelRun)

	// THE IMAGE, BY ITS IMMUTABLE ID, here already and declaring no volume; every container is made of that id.
	if fuseImage != "" {
		id, err := liveImageWithoutVolumes(ctx, fuseImage)
		if err != nil {
			t.Fatal(err)
		}

		t.Logf("ceph-fuse runs from %s, image %s", fuseImage, id)
		fuseImage = id
	}

	// THE IMAGE RUNS CEPH-FUSE, within the run's deadline: created, then started by its id, NEVER A PULL (an image
	// absent here is a refusal, not a download the host keeps).
	if fuseImage != "" {
		check, err := newLiveLabel()
		if err != nil {
			t.Fatal(err)
		}

		// A CREATE THAT FAILED IS createContainer's to settle, and did; one made is settled by a cleanup registered
		// before it is started, so a container never started (which --rm does not remove) is removed too.
		id, err := createContainer(ctx, check, "--rm", "--pull=never", "--network", "none", fuseImage, "ceph-fuse",
			"--version")
		if err != nil {
			t.Fatalf("the image %s, which must be here already, could not be made a container: %v", fuseImage, err)
		}

		t.Cleanup(func() {
			if err := settleContainers(t.Context(), check, false); err != nil {
				t.Error(err)
			}
		})

		if _, stderr, err := dockerWithin(ctx, time.Minute, "start", "--attach", id); err != nil {
			t.Fatalf("the image %s does not run ceph-fuse: %v: %s", fuseImage, err, stderr)
		}
	}

	user := os.Getenv("BILLET_TEST_CEPHFS_USER")
	if user == "" {
		user = config.DefaultHomesUser(os.Getenv("BILLET_TEST_CEPHFS_FS"), os.Getenv("BILLET_TEST_CEPHFS_GROUP"))
	}

	cephCfg := config.CephFSHomesConfig{ConfPath: conf, FS: os.Getenv("BILLET_TEST_CEPHFS_FS"),
		Group: os.Getenv("BILLET_TEST_CEPHFS_GROUP"), User: user, KeyringPath: os.Getenv("BILLET_TEST_CEPHFS_KEYRING"),
		Size: 100 * config.MiB}

	return ctx, conf, fuseImage, cephCfg
}

// A FILLED CEPHFS HOME IS REMOVED FROM ITS OPERATOR'S COMMAND, AND ONE A WORKSPACE HOLDS IS NOT (#1465), against a
// real CephFS volume: the operator's RemoveHomeRemoval, as `billet workspaces homes remove` runs it, against a ledger
// bound to its deployment by that deployment's controller claim, over the control plane's own CephFS homes.
//
// #1465's done-when, on CephFS: two owners of the run's own, each home listed empty, then filled with liveTree through
// its owner's own key, mounted with ceph-fuse at the home's own path, and listed under that same key (no Ensure
// between, which would apply the home's settings again), every listing through the mounted root's descriptor. The
// one a workspace holds is refused before anything is removed: its subvolume is the incarnation it was filled as, its
// root's mode is the one listed before, and it holds liveTree exactly, every type, mode, content and target. The
// other's, listed holding liveTree and still the incarnation it was filled as just before, is removed: the ledger
// records it done, the cluster says the subvolume is absent, and the home given again under the owner's name is
// another incarnation, a fresh subvolume, which listed through its own key holds nothing.
//
// It runs as root with ceph-fuse (on the host, or in a container from the Ceph image BILLET_TEST_CEPHFS_FUSE_IMAGE
// names, run by docker, so a host that must stay unchanged needs nothing installed) and fusermount, against the
// throwaway cluster the real homes tests write to
// (realsandbox.Homes, never production's), with the same variables (BILLET_TEST_CEPHFS_CONF, _FS, _GROUP, _USER,
// _KEYRING), its identity holding the caps a removal needs (ceph.ProvisioningCaps). Every subvolume it makes is of a
// deployment minted for this run, and its cleanup, within a deadline of its own, revokes every key it gave and removes
// every subvolume, failing the test naming any it cannot prove absent:
//
//	BILLET_LIVE_CEPHFS_REMOVAL=1 BILLET_TEST_CEPHFS_CONF=... \
//	go test -count=1 -timeout=20m -run '^TestLiveACephFSHomeIsRemovedFromItsOperatorsCommand$' -v ./internal/app
func TestLiveACephFSHomeIsRemovedFromItsOperatorsCommand(t *testing.T) {
	if os.Getenv("BILLET_LIVE_CEPHFS_REMOVAL") != "1" {
		t.Skip("BILLET_LIVE_CEPHFS_REMOVAL is not 1; this test removes homes from a real CephFS volume and is opt-in")
	}

	ctx, conf, fuseImage, cephCfg := liveCephSetup(t)

	// THE DEPLOYMENT'S IDENTITY, minted for this run, so its homes are named apart from any other run's; and its
	// ledger bound to it by the controller's claim, as a running control plane's is.
	cfg := socketConfig(t)

	deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Server.Workspaces = &config.WorkspacesConfig{Homes: &config.HomesConfig{Backend: config.HomesCephFS,
		CephFS: &cephCfg}}

	ctl, a, _, db, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil, nil)

	// TWO OWNERS OF THIS RUN'S OWN: one whose home is removed, and one a workspace holds, whose removal is refused.
	owner, held := liveOwner(t), liveOwner(t)
	holdLiveHome(t, ctl, a, held)

	claim, err := db.ClaimController(t.Context(), "live-cephfs-removal", deployment)
	if err != nil {
		t.Fatalf("claim the controller: %v", err)
	}

	// THE CONTROLLER'S OPERATOR SOCKET, which the command asks to confirm its removal (#2295).
	discard := slog.New(slog.DiscardHandler)
	serveSocketOf(t, cfg, &operatorServer{jobs: unanswering{}, log: discard,
		book:     newAttachSessions(unanswering{}, discard),
		removals: &operatorRemovals{ledger: a, epoch: claim.Epoch, deployment: deployment}})

	t.Logf("this run is deployment %s, owner %d/%d, held owner %d/%d", deployment, owner.Org, owner.User, held.Org,
		held.User)

	t.Cleanup(func() {
		if err := realsandbox.DropHomesMarkers(t, deployment); err != nil {
			t.Errorf("%v", err)
		}
	})

	homes, err := NewCephFSHomes(cephCfg, deployment)
	if err != nil {
		t.Fatalf("NewCephFSHomes: %v", err)
	}
	// CLOSED LAST, after the cleanup registered below: Close removes the pinned ceph.conf every command names.
	t.Cleanup(homes.Close)

	// THE ONLY TWO HOMES THIS RUN REMOVES, named before either is made.
	t.Logf("HOMES OF THIS RUN in %s/%s: %s %s", cephCfg.FS, cephCfg.Group, homes.homes.Name(owner),
		homes.homes.Name(held))

	remover, ok := homes.homes.(homeRemoverClient)

	// incarnationOf is the owner's home's incarnation as its state's read answers it.
	incarnationOf := func(ctx context.Context, o agentauth.Owner) (string, error) {
		home, err := remover.State(ctx, o)

		return home.Incarnation, err
	}
	if !ok {
		t.Fatal("the control plane's CephFS homes client removes nothing")
	}

	// THE IDENTITY MAY REMOVE A HOME, proved before anything is made: one with the caps from before removal could make
	// both homes and remove neither, the test's or its cleanup's.
	if err := remover.RemovalAvailable(ctx); err != nil {
		t.Fatalf("the provisioning identity cannot remove a home (it needs ceph.ProvisioningCaps): %v", err)
	}

	computes := map[agentauth.Owner]string{owner: liveCephComputeOwner, held: liveCephComputeHeld}

	// ARMED FOR AN OWNER only once their home is proved absent before this run gave them anything: every incarnation
	// under their name after that, under a deployment minted for this run, is this run's.
	armed := map[agentauth.Owner]bool{}

	// CLEANUP FIRST, before anything is made, within a deadline of its own: for each owner armed, their key revoked
	// and whatever home is under their name removed and proved absent.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
		defer cancel()

		// IN ROUNDS, every owner asked in each and a pause between them, so a command that failed once is asked
		// again within the budget: the key revoked first, then the incarnation read fresh before each removal, and
		// the owner done only once the cluster says the home is absent.
		pending := map[agentauth.Owner]error{}

		for o := range computes {
			if armed[o] {
				pending[o] = errors.New("not asked")
			}
		}

		for len(pending) > 0 && cleanupCtx.Err() == nil {
			for o := range pending {
				if err := homes.homes.Revoke(cleanupCtx, o, computes[o]); err != nil {
					pending[o] = fmt.Errorf("revoke its key for %s: %w", computes[o], err)

					continue
				}

				home, err := remover.State(cleanupCtx, o)
				incarnation := home.Incarnation

				if err == nil && incarnation != "" {
					// A REMOVAL OF THE CLEANUP'S OWN, which marks the home as any run does.
					err = remover.Remove(cleanupCtx, o, home, liveCleanupRemoval, liveCephReady)
				}

				if err == nil {
					incarnation, err = incarnationOf(cleanupCtx, o)
				}

				switch {
				case err != nil:
					pending[o] = err
				case incarnation != "":
					pending[o] = fmt.Errorf("incarnation %s still there", incarnation)
				default:
					delete(pending, o)
				}
			}

			if len(pending) > 0 {
				select {
				case <-cleanupCtx.Done():
				case <-time.After(5 * time.Second):
				}
			}
		}

		for o, err := range pending {
			t.Errorf("LEFT: %s's subvolume %s in %s/%s (and its key for %s) could not be proved gone: %v", o,
				homes.homes.Name(o), cephCfg.FS, cephCfg.Group, computes[o], err)
		}
	})

	listed := func(home agentauth.Home) liveListing {
		t.Helper()

		var got liveListing

		if err := throughCephHome(ctx, conf, fuseImage, home, t.TempDir(), func(_ context.Context, root int) error {
			var err error
			got, err = listLiveHome(root)

			return err
		}); err != nil {
			t.Fatalf("list home %s: %v", home.Path, err)
		}

		return got
	}

	// grant gives o a key to their home, which every mount of it until its revocation uses.
	grant := func(o agentauth.Owner) agentauth.Home {
		t.Helper()

		// NO CLAIM TO LOSE: this test gives the key itself, not through a controller, so its fence holds.
		home, err := homes.homes.EnsureFenced(ctx, o, computes[o], func(context.Context) error { return nil })
		if err != nil {
			t.Fatalf("give %s a key to their home: %v", o, err)
		}

		return home
	}

	// EACH HOME LISTED EMPTY, its root's mode kept, filled through its owner's own key, the incarnation it was filled
	// as kept, and listed under the same key holding the tree whole.
	filledAs := map[agentauth.Owner]string{}
	rootOf := map[agentauth.Owner]string{}
	grants := map[agentauth.Owner]agentauth.Home{}

	for _, o := range []agentauth.Owner{owner, held} {
		if before, err := incarnationOf(ctx, o); err != nil || before != "" {
			t.Fatalf("%s's home before this run gave them anything: incarnation %q, %v; want it absent", o, before, err)
		}

		armed[o] = true
		grants[o] = grant(o)

		before := listed(grants[o])
		if len(before.entries) != 0 {
			t.Fatalf("%s's home holds %v before this run wrote anything; nothing is written to it", o, before.entries)
		}

		rootOf[o] = before.root

		if err := throughCephHome(ctx, conf, fuseImage, grants[o], t.TempDir(), fillLiveHome); err != nil {
			t.Fatalf("fill %s's home: %v", o, err)
		}

		incarnation, err := incarnationOf(ctx, o)
		if err != nil || incarnation == "" {
			t.Fatalf("%s's home once filled: incarnation %q, %v; want it there", o, incarnation, err)
		}

		filledAs[o] = incarnation

		if got := listed(grants[o]); got.root != rootOf[o] || !slices.Equal(got.entries, liveTree) {
			t.Fatalf("%s's home holds %+v once filled; want its root %s and %v", o, got, rootOf[o], liveTree)
		}
	}

	// THE OWNER'S OWN KEY CANNOT TOUCH ITS HOME'S GUARD (#2244): mounted with it, the home's `.snap` lists the guard
	// its start took, a snapshot the owner makes there is refused, and so is the guard's removal; the cluster still
	// says the home holds it afterwards.
	if err := throughCephHome(ctx, conf, fuseImage, grants[owner], t.TempDir(),
		ownerCannotTouchGuard(filledAs[owner])); err != nil {
		t.Fatalf("%s's own key and its home's guard: %v", owner, err)
	}

	if home, err := remover.State(ctx, owner); err != nil || !home.Guarded || home.Incarnation != filledAs[owner] {
		t.Fatalf("%s's home once its owner tried its guard: %+v, %v; want it guarded, as filled", owner, home, err)
	}

	// REFUSED WHILE A WORKSPACE HOLDS THE HOME, before anything is removed: no removal is recorded, the subvolume is
	// the incarnation it was filled as, and it holds what it held, listed under the key it was filled with.
	if _, err := RemoveHomeRemoval(ctx, cfg, a, db, held.Org, held.User, "operator live", ""); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "not destroyed") {
		t.Fatalf("the held owner's removal answered %v; want it refused for their workspace", err)
	}

	if records, err := a.HomeRemovals(ctx, held.Org, held.User, 1); err != nil || len(records) != 0 {
		t.Fatalf("a refused removal recorded %+v, %v; want no removal recorded at all", records, err)
	}

	if got, err := incarnationOf(ctx, held); err != nil || got != filledAs[held] {
		t.Fatalf("the held owner's home after the refused removal: incarnation %q, %v; want %s", got, err,
			filledAs[held])
	}

	if got := listed(grants[held]); got.root != rootOf[held] || !slices.Equal(got.entries, liveTree) {
		t.Fatalf("the held owner's home holds %+v after the refused removal; want it intact, its root %s and %v",
			got, rootOf[held], liveTree)
	}

	t.Logf("MEASURED: a removal of a home a workspace holds was refused, the home intact (%d entries)", len(liveTree))

	// THE OWNER'S KEY REVOKED, as a workspace's is once its compute is gone, and the home still the incarnation it was
	// filled and listed as, just before its removal is asked.
	if err := homes.homes.Revoke(ctx, owner, computes[owner]); err != nil {
		t.Fatalf("revoke the owner's key: %v", err)
	}

	if got, err := incarnationOf(ctx, owner); err != nil || got != filledAs[owner] {
		t.Fatalf("the owner's home before its removal: incarnation %q, %v; want the one filled, %s", got, err,
			filledAs[owner])
	}

	began := time.Now()

	got, err := RemoveHomeRemoval(ctx, cfg, a, db, owner.Org, owner.User, "operator live", "")
	if err != nil || got.ID == "" || !got.Removed || got.Open || got.Abandoned || got.Org != owner.Org ||
		got.User != owner.User || got.Target != filledAs[owner] {
		t.Fatalf("RemoveHomeRemoval = %+v, %v; want the removal done, for owner %+v and incarnation %s", got, err,
			owner, filledAs[owner])
	}

	t.Logf("MEASURED: a filled home removed from its operator's command in %s", time.Since(began).Round(time.Millisecond))

	recorded, found, err := a.HomeRemoval(ctx, got.ID)
	if err != nil || !found || !recorded.Removed || recorded.Open || recorded.Target != filledAs[owner] {
		t.Fatalf("the ledger's removal %s: %+v, found %v, %v; want it recorded removed for incarnation %s", got.ID,
			recorded, found, err, filledAs[owner])
	}

	if gone, err := incarnationOf(ctx, owner); err != nil || gone != "" {
		t.Fatalf("the owner's home after its removal: incarnation %q, %v; want it absent", gone, err)
	}

	// LISTED THROUGH A FRESH SUBVOLUME: the home given again under the owner's name is another incarnation, which
	// holds nothing.
	if got := listed(grant(owner)); len(got.entries) != 0 {
		t.Fatalf("the owner's home given again holds %v after its removal; want nothing", got.entries)
	}

	fresh, err := incarnationOf(ctx, owner)
	if err != nil || fresh == "" || fresh == filledAs[owner] {
		t.Fatalf("the owner's home given again: incarnation %q, %v; want a fresh one, not %s", fresh, err,
			filledAs[owner])
	}

	t.Logf("MEASURED: a filled home (%d entries) removed, its name given again as incarnation %s holding nothing, "+
		"after %s", len(liveTree), fresh, filledAs[owner])
}

// THE MOUNT TABLE'S ESCAPES ARE DECODED, so a mount point with a space, a tab, a newline or a backslash in its path
// is still found; anything else, a backslash not followed by three octal digits among it, is kept as written.
func TestAMountTableFieldIsDecodedAsTheKernelEscapesIt(t *testing.T) {
	t.Parallel()

	for field, want := range map[string]string{
		`/tmp/billet-cephfs-home-1`: "/tmp/billet-cephfs-home-1",
		`/tmp/a\040b`:               "/tmp/a b",
		`/tmp/a\011b\012c`:          "/tmp/a\tb\nc",
		`/tmp/a\134b`:               `/tmp/a\b`,
		`/tmp/a\09`:                 `/tmp/a\09`,
		"/tmp/a\u00a0b":             "/tmp/a\u00a0b",
		`/tmp/a\`:                   `/tmp/a\`,
	} {
		if got := unescapeMountField(field); got != want {
			t.Errorf("unescapeMountField(%q) = %q, want %q", field, got, want)
		}
	}
}

// A MOUNTINFO LINE'S MOUNT POINT is its fifth field split on ASCII spaces alone, so a path holding a non-breaking
// space, which the kernel does not escape, is read whole, and one holding an escaped space is decoded.
func TestAMountPointIsReadFromItsMountinfoLineWhole(t *testing.T) {
	t.Parallel()

	for line, want := range map[string]string{
		"36 35 98:0 / /tmp/billet-cephfs-home-1 rw,relatime shared:1 - fuse ceph-fuse rw": "/tmp/billet-cephfs-home-1",
		"36 35 98:0 / /tmp/a\u00a0b rw,relatime - fuse ceph-fuse rw":                      "/tmp/a\u00a0b",
		"36 35 98:0 / /tmp/a\\040b rw,relatime - fuse ceph-fuse rw":                       "/tmp/a b",
	} {
		if got, ok := mountPointOf(line); !ok || got != want {
			t.Errorf("mountPointOf(%q) = %q, %v; want %q", line, got, ok, want)
		}
	}

	if _, ok := mountPointOf("36 35 98:0 /"); ok {
		t.Error("a line of four fields named a mount point")
	}
}

// THE MOUNTS AT A PATH ARE COUNTED, NEVER ORDERED: one is read with its id and its type after the " - " separator,
// whatever optional fields come before it; two stacked are a stack in either order, read as neither; a path no line
// names has none; and a line naming it without the separator is an error, never a mount taken as the run's.
func TestTheMountsAtAPathAreCountedAndOnlyOneIsRead(t *testing.T) {
	t.Parallel()

	stacked := []string{
		"512 21 0:90 / /tmp/billet-cephfs-home-1 rw,nosuid shared:300 - tmpfs tmpfs rw",
		"513 512 0:91 / /tmp/billet-cephfs-home-1 rw,nosuid shared:301 master:7 - fuse.ceph-fuse ceph-fuse rw",
	}

	for what, c := range map[string]struct {
		table, path, id, fstype string
		n                       int
	}{
		"one, with optional fields": {table: "21 1 0:20 / / rw shared:1 - ext4 /dev/md0 rw\n" +
			"514 21 0:92 / /tmp/other rw shared:2 master:7 - fuse.ceph-fuse ceph-fuse rw", path: "/tmp/other",
			id: "514", fstype: "fuse.ceph-fuse", n: 1},
		"a stack":          {table: strings.Join(stacked, "\n"), path: "/tmp/billet-cephfs-home-1", n: 2},
		"a stack reversed": {table: stacked[1] + "\n" + stacked[0], path: "/tmp/billet-cephfs-home-1", n: 2},
		"none":             {table: strings.Join(stacked, "\n"), path: "/tmp/none"},
	} {
		id, fstype, n, err := soleMountIn(c.table, c.path)
		if err != nil || id != c.id || fstype != c.fstype || n != c.n {
			t.Errorf("%s: soleMountIn = %q, %q, %d, %v; want %q, %q, %d", what, id, fstype, n, err, c.id, c.fstype, c.n)
		}
	}

	if _, _, _, err := soleMountIn("515 21 0:93 / /tmp/x rw shared:1 fuse.ceph-fuse ceph-fuse rw", "/tmp/x"); err == nil {
		t.Error("a line with no separator was read as a mount")
	}
}

// liveCleanupRemoval is the removal the CephFS live test's cleanup removes a home it left by.
const liveCleanupRemoval = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"

// ownerCannotTouchGuard is run on a home of incarnation's root mounted with its owner's own key (#2244): the home's
// `.snap` must list exactly its one guard, as its owner sees it (`_billet-guard-<incarnation>_<inode>`, measured on
// 20.2.3, 2026-12-19); the owner's `mkdir` there must be refused for permission (EACCES or EPERM), and its `rmdir` of
// the guard refused as invalid (EINVAL), as measured, never another failure a broken mount would give; and the
// listing must be whole afterwards, nothing added and nothing gone. A home's key carries no `s` on its MDS cap, which
// is what refuses both.
func ownerCannotTouchGuard(incarnation string) func(context.Context, int) error {
	return func(_ context.Context, root int) error {
		snap, err := unix.Openat(root, ".snap", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open the home's .snap: %w", err)
		}
		defer unix.Close(snap)

		// listing reads the whole of .snap through a descriptor of its own, closed when it is read, so the one held
		// here is never closed under it.
		listing := func() ([]string, error) {
			dup, err := unix.FcntlInt(uintptr(snap), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return nil, err
			}

			f := os.NewFile(uintptr(dup), ".snap")
			defer f.Close()

			if _, err := f.Seek(0, 0); err != nil {
				return nil, err
			}

			names, err := f.Readdirnames(-1)
			slices.Sort(names)

			return names, err
		}

		alias := regexp.MustCompile(`^_billet-guard-` + regexp.QuoteMeta(incarnation) + `_[1-9][0-9]*$`)

		before, err := listing()
		if err != nil || len(before) != 1 || !alias.MatchString(before[0]) {
			return errors.Join(fmt.Errorf("the home's .snap lists %v; want its one guard, of %s", before,
				incarnation), err)
		}

		switch err := unix.Mkdirat(snap, "owner-made", 0o700); {
		case err == nil:
			// THE SNAPSHOT IT MADE, taken back so the home's removal is not refused for it.
			return errors.Join(errors.New("the owner's own key made a snapshot of its home"),
				unix.Unlinkat(snap, "owner-made", unix.AT_REMOVEDIR))
		case !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM):
			return fmt.Errorf("the owner's mkdir in .snap failed otherwise than refused: %w", err)
		}

		switch err := unix.Unlinkat(snap, before[0], unix.AT_REMOVEDIR); {
		case err == nil:
			return errors.New("the owner's own key removed its home's guard")
		case !errors.Is(err, unix.EINVAL):
			return fmt.Errorf("the owner's rmdir of the guard failed otherwise than refused: %w", err)
		}

		after, err := listing()
		if err != nil || !slices.Equal(after, before) {
			return errors.Join(fmt.Errorf("the home's .snap lists %v once its owner tried; want %v", after, before), err)
		}

		return nil
	}
}

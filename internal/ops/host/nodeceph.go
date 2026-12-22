package host

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/cli"
)

// nodeDirs are where a node host keeps what its archive holds. A test points them into
// a temporary tree; a host's are the ones cephadm, the package and the role use.
type nodeDirs struct {
	etcCeph    string
	etcBillet  string
	varLibCeph string
	systemd    string
	// kernels is the guest kernels' directory; empty is the configuration's, a
	// Firecracker node's alone.
	kernels string
}

var defaultNodeDirs = nodeDirs{
	etcCeph:    "/etc/ceph",
	etcBillet:  "/etc/billet",
	varLibCeph: "/var/lib/ceph",
	systemd:    "/etc/systemd/system",
}

// hostCommands runs the host's systemctl and ceph. A test answers for them.
type hostCommands interface {
	run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// The programs, by their absolute paths, so PATH decides nothing for a root command.
const (
	systemctlProgram = "/usr/bin/systemctl"
	cephProgram      = "/usr/bin/ceph"
)

type execCommands struct{}

func (execCommands) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("%s %s: %w (%s)", filepath.Base(name), strings.Join(args, " "), err,
			strings.TrimSpace(truncate(stderr.String(), 400)))
	}

	return stdout.Bytes(), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "…"
}

// cephHost is what a node host's Ceph is, as its files say.
type cephHost struct {
	fsid string
	// mons are the monitors this host's cephadm target starts.
	mons []string
}

var fsidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// findCeph reads the cluster this host belongs to from /etc/ceph/ceph.conf and the
// monitors its cephadm target starts. No ceph.conf is a host with no Ceph, which is an
// answer; one that names no fsid, or names one badly, is a refusal.
func findCeph(paths nodeDirs) (*cephHost, error) {
	conf := filepath.Join(paths.etcCeph, "ceph.conf")

	body, err := os.ReadFile(conf)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // no Ceph here is a state, not an error
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", conf, err)
	}

	fsid := ""

	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.ReplaceAll(strings.TrimSpace(key), "_", " ") != "fsid" {
			continue
		}

		fsid = strings.TrimSpace(value)
	}

	if !fsidPattern.MatchString(fsid) {
		return nil, fmt.Errorf("%s names no cluster fsid billet can read (%q)", conf, fsid)
	}

	h := &cephHost{fsid: fsid}

	wants := filepath.Join(paths.systemd, "ceph-"+fsid+".target.wants")

	entries, err := os.ReadDir(wants)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return h, nil
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", wants, err)
	}

	prefix := "ceph-" + fsid + "@mon."

	for _, e := range entries {
		if id, ok := strings.CutPrefix(e.Name(), prefix); ok && strings.HasSuffix(id, ".service") {
			h.mons = append(h.mons, strings.TrimSuffix(id, ".service"))
		}
	}

	return h, nil
}

// monUnit is a cephadm monitor's unit.
func monUnit(fsid, mon string) string { return "ceph-" + fsid + "@mon." + mon + ".service" }

// monStore is where a cephadm monitor keeps its store.
func monStore(paths nodeDirs, fsid, mon string) string {
	return filepath.Join(paths.varLibCeph, fsid, "mon."+mon, "store.db")
}

// monCheckpointPrefix names the staging copies, beside the cluster's directory and never
// inside it: cephadm reads every name in /var/lib/ceph/<fsid> as a daemon's, and only an
// fsid's in /var/lib/ceph.
const monCheckpointPrefix = ".billet-mon-checkpoint-"

// monQuorumWait bounds how long a backup waits for the monitor it restarted to be back
// in quorum, monStopWait each systemctl call, and monLockWait how long a stopped
// monitor's store may stay locked by its process's last moments.
const (
	monQuorumWait = 2 * time.Minute
	monStopWait   = 2 * time.Minute
	monLockWait   = 10 * time.Second
)

// lockMonStore takes RocksDB's own POSIX lock on a store's LOCK file, trying until wait
// passes, and returns its release. A test answers for it.
var lockMonStore = func(lockFile string, wait time.Duration, now func() time.Time) (func(), error) {
	f, err := os.OpenFile(lockFile, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", lockFile, err)
	}

	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	deadline := now().Add(wait)

	for {
		err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}

		if !now().Before(deadline) {
			_ = f.Close()

			return nil, fmt.Errorf("%s is still locked by the store's own process: %w", lockFile, err)
		}

		time.Sleep(200 * time.Millisecond)
	}
}

// startMonLeftStopped starts a monitor an earlier backup stopped and did not start
// again: its copy of the store is still beside the cluster's directory and the monitor's
// unit is not active. Run under the backup's lock, which rules out a run in progress.
// Asking systemd and getting no answer refuses: could-not-tell is not "running".
func startMonLeftStopped(ctx context.Context, env cli.Env, cmd hostCommands, paths nodeDirs, fsid, mon string,
	now func() time.Time,
) error {
	left, err := filepath.Glob(filepath.Join(paths.varLibCeph, monCheckpointPrefix+"*"))
	if err != nil || len(left) == 0 {
		return nil //nolint:nilerr // a pattern of constants: no match is the only answer
	}

	unit := monUnit(fsid, mon)

	out, err := cmd.run(ctx, systemctlProgram, "is-active", unit)
	state := strings.TrimSpace(string(out))

	switch state {
	case "active":
		return nil
	case "":
		return fmt.Errorf("an earlier backup's copy of the store is at %s and systemd could not say whether %s "+
			"runs: %w", left[0], unit, err)
	}

	fmt.Fprintf(env.Stdout, "monitor  %s is %s and an earlier backup's copy is at %s: starting it\n", unit, state,
		left[0])

	if err := startMon(ctx, cmd, unit); err != nil {
		return err
	}

	return waitQuorum(ctx, cmd, fsid, mon, now)
}

// monFacts are what the cluster says about its monitors before one is stopped.
type monFacts struct {
	monitors int
	release  string
}

// readMonFacts asks the cluster how many monitors its map holds, whether this one is
// in quorum, and what it runs. Anything it cannot tell refuses: a monitor not proved
// in quorum is never stopped.
func readMonFacts(ctx context.Context, cmd hostCommands, fsid, mon string) (monFacts, error) {
	monitors, err := quorumHolds(ctx, cmd, fsid, mon)
	if err != nil {
		return monFacts{}, err
	}

	f := monFacts{monitors: monitors}

	// THE MONITOR'S OWN RELEASE, which a restore's daemons must run; a cluster that
	// cannot say is recorded as not saying.
	if out, err := cmd.run(ctx, cephProgram, "versions", "--connect-timeout", "15", "--format", "json"); err == nil {
		var versions struct {
			Mon map[string]int `json:"mon"`
		}

		if json.Unmarshal(out, &versions) == nil {
			for v := range versions.Mon {
				f.release = v
			}
		}
	}

	return f, nil
}

// quorumHolds proves the cluster answering is fsid's, since the monitor about to be stopped is named by fsid and
// the answer comes from whichever ceph.conf's addresses reach, and proves mon in the cluster's quorum and answers how many monitors the
// cluster's map names.
func quorumHolds(ctx context.Context, cmd hostCommands, fsid, mon string) (int, error) {
	out, err := cmd.run(ctx, cephProgram, "quorum_status", "--connect-timeout", "15", "--format", "json")
	if err != nil {
		return 0, fmt.Errorf("ask the cluster for its quorum: %w", err)
	}

	var quorum struct {
		QuorumNames []string `json:"quorum_names"`
		MonMap      struct {
			FSID string `json:"fsid"`
			Mons []struct {
				Name string `json:"name"`
			} `json:"mons"`
		} `json:"monmap"`
	}

	if err := json.Unmarshal(out, &quorum); err != nil {
		return 0, fmt.Errorf("read the cluster's quorum: %w", err)
	}

	if quorum.MonMap.FSID != fsid {
		return 0, fmt.Errorf("the cluster that answered for its quorum is %q, not %s, so monitor %s is not stopped",
			quorum.MonMap.FSID, fsid, mon)
	}

	in := false

	for _, name := range quorum.QuorumNames {
		in = in || name == mon
	}

	if !in || len(quorum.MonMap.Mons) == 0 {
		return 0, fmt.Errorf("monitor %s is not in the cluster's quorum (%v), so its store is not taken "+
			"and it is not stopped", mon, quorum.QuorumNames)
	}

	return len(quorum.MonMap.Mons), nil
}

// checkpointMon copies a stopped monitor's store into a staging directory beside the
// cluster's and starts the monitor again, and returns the copy and how long the
// monitor was down. Every SST is hard-linked, since RocksDB writes one once and never
// changes it, and every other file (CURRENT, the MANIFEST, OPTIONS, the WAL) is copied,
// so the monitor is down only as long as its stop, a link of each SST, a copy of a few
// small files and its start. The monitor is started again whatever the copy did, and a
// monitor that does not come back into quorum within monQuorumWait fails the backup,
// keeping the copy and saying where.
func checkpointMon(ctx context.Context, cmd hostCommands, paths nodeDirs, fsid, mon string,
	now func() time.Time,
) (string, time.Duration, error) {
	store := monStore(paths, fsid, mon)

	storeInfo, err := os.Lstat(store)
	if err != nil {
		return "", 0, fmt.Errorf("monitor %s's store at %s could not be read: %w", mon, store, err)
	}

	if !storeInfo.IsDir() {
		return "", 0, fmt.Errorf("monitor %s's store at %s is not a directory", mon, store)
	}

	if err := removeStaleCheckpoints(paths); err != nil {
		return "", 0, err
	}

	staging := filepath.Join(paths.varLibCeph, monCheckpointPrefix+now().UTC().Format("20060102T150405.000000000Z"))

	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", 0, fmt.Errorf("make %s: %w", staging, err)
	}

	unit := monUnit(fsid, mon)

	stopCtx, cancel := context.WithTimeout(ctx, monStopWait)
	defer cancel()

	stopped := now()

	if _, err := cmd.run(stopCtx, systemctlProgram, "stop", unit); err != nil {
		// A STOP THAT FAILED MAY HAVE STOPPED IT ANYWAY, so it is started again.
		startErr := startMon(ctx, cmd, unit)

		return staging, 0, errors.Join(fmt.Errorf("stop %s: %w", unit, err), startErr)
	}

	// A STOP THAT SUCCEEDED IS NOT PROOF THE STORE IS QUIET: cephadm's unit stops its
	// container with a command whose failure the stop ignores. The store's own lock is:
	// RocksDB holds a POSIX lock on store.db/LOCK while it has the store open, so taking it
	// proves no monitor has the store, and holding it across the copy makes a monitor
	// started meanwhile (a converge, a person) fail to open the store rather than write to
	// what is being copied.
	release, err := lockMonStore(filepath.Join(store, "LOCK"), monLockWait, now)
	if err != nil {
		startErr := startMon(ctx, cmd, unit)

		return staging, now().Sub(stopped), errors.Join(fmt.Errorf("monitor %s's store is still held after its "+
			"stop, so it was not copied: %w", mon, err), startErr)
	}

	copyErr := copyStore(store, staging, storeInfo)

	release()

	startErr := startMon(ctx, cmd, unit)
	outage := now().Sub(stopped)

	if err := errors.Join(copyErr, startErr); err != nil {
		return staging, outage, err
	}

	if err := waitQuorum(ctx, cmd, fsid, mon, now); err != nil {
		return staging, outage, err
	}

	return staging, outage, nil
}

func startMon(ctx context.Context, cmd hostCommands, unit string) error {
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), monStopWait)
	defer cancel()

	if _, err := cmd.run(startCtx, systemctlProgram, "start", unit); err != nil {
		return fmt.Errorf("START %s AGAIN BY HAND (systemctl start %s): %w", unit, unit, err)
	}

	return nil
}

// waitQuorum asks until the monitor is in quorum again, or monQuorumWait passes.
func waitQuorum(ctx context.Context, cmd hostCommands, fsid, mon string, now func() time.Time) error {
	deadline := now().Add(monQuorumWait)

	for {
		_, err := quorumHolds(ctx, cmd, fsid, mon)
		if err == nil {
			return nil
		}

		if !now().Before(deadline) {
			return fmt.Errorf("monitor %s did not come back into quorum within %s of its start: %w", mon,
				monQuorumWait, err)
		}

		timer := time.NewTimer(2 * time.Second)

		select {
		case <-ctx.Done():
			timer.Stop()

			return ctx.Err()
		case <-timer.C:
		}
	}
}

// copyStore puts the stopped store into staging: the directory's own owner and mode,
// every SST hard-linked (copied where the two are not one filesystem), every other
// regular file copied with its owner and mode, and anything else refused.
func copyStore(store, staging string, storeInfo fs.FileInfo) error {
	if err := sameOwnerMode(staging, storeInfo); err != nil {
		return err
	}

	entries, err := os.ReadDir(store)
	if err != nil {
		return fmt.Errorf("read %s: %w", store, err)
	}

	for _, e := range entries {
		src, dst := filepath.Join(store, e.Name()), filepath.Join(staging, e.Name())

		info, err := e.Info()
		if err != nil {
			return fmt.Errorf("read %s: %w", src, err)
		}

		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file, which nothing in a monitor's store is", src)
		}

		if strings.HasSuffix(e.Name(), ".sst") {
			err := os.Link(src, dst)
			if err == nil {
				continue
			}

			if !errors.Is(err, syscall.EXDEV) {
				return fmt.Errorf("link %s: %w", src, err)
			}
		}

		if err := copyRegular(src, dst, info); err != nil {
			return err
		}
	}

	return nil
}

func copyRegular(src, dst string, info fs.FileInfo) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}

	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}

	_, copyErr := io.Copy(out, in)

	if err := errors.Join(copyErr, out.Close()); err != nil {
		return fmt.Errorf("copy %s: %w", src, err)
	}

	return sameOwnerMode(dst, info)
}

// sameOwnerMode gives p the owner and mode of info, the owner first: chown clears
// setuid and setgid.
func sameOwnerMode(p string, info fs.FileInfo) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if err := os.Lchown(p, int(st.Uid), int(st.Gid)); err != nil {
			return fmt.Errorf("give %s its owner: %w", p, err)
		}
	}

	if err := os.Chmod(p, info.Mode().Perm()); err != nil {
		return fmt.Errorf("give %s its mode: %w", p, err)
	}

	return nil
}

// removeStaleCheckpoints removes staging copies an earlier backup left, by the name
// only a backup gives them, once the monitor is known to be up: the caller proved it in
// quorum first.
func removeStaleCheckpoints(paths nodeDirs) error {
	entries, err := os.ReadDir(paths.varLibCeph)
	if err != nil {
		return fmt.Errorf("read %s: %w", paths.varLibCeph, err)
	}

	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), monCheckpointPrefix) {
			if err := os.RemoveAll(filepath.Join(paths.varLibCeph, e.Name())); err != nil {
				return fmt.Errorf("remove an earlier backup's copy of the monitor's store: %w", err)
			}
		}
	}

	return nil
}

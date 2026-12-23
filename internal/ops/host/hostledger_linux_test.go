package host

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/hostauthority"
	"github.com/billet-dev/billet/internal/retirement"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

func hostLedger(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := Ledger(t.Context(), cli.Env{Stdout: &out, Stderr: io.Discard}, args)

	return out.String(), err
}

// holdLedger runs a second process that has the ledger in dir open, as an operator's
// command begun beside a control plane does, and returns its pid and what ends it.
func holdLedger(t *testing.T, dir string) (int, func()) {
	t.Helper()

	server, err := state.LockStateDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := server.Release(); err != nil {
			t.Errorf("release the control plane's lock: %v", err)
		}
	}()

	helper := exec.CommandContext(context.WithoutCancel(t.Context()), os.Args[0],
		"-test.run=^TestLedgerHolderProcess$", "-test.v", "-test.timeout=2m")
	helper.Env = append(os.Environ(), ledgerHolderEnv+"="+dir)
	helper.Stderr = os.Stderr

	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}

	ended := false
	end := func() {
		if ended {
			return
		}

		ended = true

		// Its stdin closed, the command returns without its second write.
		if err := stdin.Close(); err != nil {
			t.Errorf("close the holder's input: %v", err)
		}

		if _, err := io.Copy(io.Discard, stdout); err != nil {
			t.Errorf("read the holder to its end: %v", err)
		}

		if err := helper.Wait(); err != nil {
			t.Errorf("the holder: %v", err)
		}
	}
	t.Cleanup(end)

	said := bufio.NewScanner(stdout)
	for said.Scan() {
		if strings.Contains(said.Text(), "HOLDS") {
			return helper.Process.Pid, end
		}
	}

	t.Fatal("the holder never opened the ledger")

	return 0, nil
}

// seeing narrows the scan to this process and those named: an account that is not root
// may not list another's files, which is could-not-tell for the whole host.
func seeing(t *testing.T, pids ...int) {
	t.Helper()

	// The commands take the directory's exclusion, and never this machine's own.
	useRetirementRoot(t)

	proc := t.TempDir()

	for _, pid := range append(pids, os.Getpid()) {
		name := strconv.Itoa(pid)
		if err := os.Symlink("/proc/"+name, filepath.Join(proc, name)); err != nil {
			t.Fatal(err)
		}
	}

	root := procRoot
	procRoot = proc
	t.Cleanup(func() { procRoot = root })
}

func fence(t *testing.T, dir string) {
	t.Helper()

	if _, err := state.WriteMaintenanceFence(dir, "test"); err != nil {
		t.Fatal(err)
	}
}

func readLedgerFile(t *testing.T, path string) []byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func absent(t *testing.T, path string) {
	t.Helper()

	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s is there, or could not be asked about: %v", path, err)
	}
}

// A PROCESS WITH THE LEDGER OPEN IS NAMED, AND NOTHING IS COPIED OR REPLACED UNDER IT
// (#2467), by a real second process.
func TestALedgerAProcessHasOpenIsNeitherCopiedNorReplaced(t *testing.T) {
	dir := ledgertest.Dir(t)
	copied := filepath.Join(t.TempDir(), "billet.db")

	seeing(t)

	if out, err := hostLedger(t, "holders", "--state-dir", dir, "--wait", "1ms"); err != nil {
		t.Fatalf("a ledger nobody has open: %v (%s)", err, out)
	}

	pid, end := holdLedger(t, dir)
	seeing(t, pid)

	named := "process " + strconv.Itoa(pid) + " ("

	if _, err := hostLedger(t, "holders", "--state-dir", dir, "--wait", "1ms"); err == nil ||
		!strings.Contains(err.Error(), named) {
		t.Errorf("holders did not name process %d: %v", pid, err)
	}

	if _, err := hostLedger(t, "holders", "--state-dir", dir, "--wait", "1ms",
		"--except-pid", strconv.Itoa(pid)); err != nil {
		t.Errorf("the process expected to have it open was refused: %v", err)
	}

	fence(t, dir)

	if _, err := hostLedger(t, "snapshot", "--state-dir", dir, "--to", copied, "--wait", "1ms"); err == nil ||
		!strings.Contains(err.Error(), "was not copied") || !strings.Contains(err.Error(), named) {
		t.Errorf("a snapshot under process %d: %v", pid, err)
	}

	absent(t, copied)

	other := filepath.Join(ledgertest.Dir(t), "billet.db")
	before := readLedgerFile(t, state.LedgerPath(dir))
	log := readLedgerFile(t, state.LedgerPath(dir)+"-wal")

	if len(log) == 0 {
		t.Fatal("the holder has no log, so the test cannot see one lost")
	}

	for _, args := range [][]string{{"--from", other}, {"--no-ledger"}} {
		_, err := hostLedger(t, append([]string{"restore", "--state-dir", dir, "--wait", "1ms"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "was not replaced") || !strings.Contains(err.Error(), named) {
			t.Errorf("restore %v under process %d: %v", args, pid, err)
		}
	}

	if !bytes.Equal(before, readLedgerFile(t, state.LedgerPath(dir))) ||
		!bytes.Equal(log, readLedgerFile(t, state.LedgerPath(dir)+"-wal")) {
		t.Error("the ledger changed under the process that has it open")
	}

	end()

	if _, err := hostLedger(t, "snapshot", "--state-dir", dir, "--to", copied, "--wait", "1ms"); err != nil {
		t.Errorf("a snapshot once the process ended: %v", err)
	}
}

// A COMMAND ABOUT TO FINISH IS WAITED FOR.
func TestALedgersHolderIsWaitedFor(t *testing.T) {
	poll := ledgerHolderPoll
	ledgerHolderPoll = 5 * time.Millisecond
	t.Cleanup(func() { ledgerHolderPoll = poll })

	dir := ledgertest.Dir(t)
	copied := filepath.Join(t.TempDir(), "billet.db")
	fence(t, dir)
	seeing(t)

	held, err := os.Open(state.LedgerPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	// CLOSED ONLY ONCE THE WAIT HAS FOUND IT, seen by the scan's own read of the file.
	closed := make(chan error, 1)
	inspect := statxProc
	found := false
	statxProc = func(fd int, path string, flags, mask int, st *unix.Statx_t) error {
		err := inspect(fd, path, flags, mask, st)

		// A descriptor on a store that stopped answering must not hang an upgrade.
		if flags&unix.AT_STATX_DONT_SYNC == 0 {
			t.Errorf("%s is asked of its server", path)
		}

		var ledger unix.Stat_t
		if err == nil && !found && unix.Stat(state.LedgerPath(dir), &ledger) == nil && st.Ino == ledger.Ino {
			found = true
			closed <- held.Close()
		}

		return err
	}

	t.Cleanup(func() { statxProc = inspect })

	if _, err := hostLedger(t, "snapshot", "--state-dir", dir, "--to", copied, "--wait", "1m"); err != nil {
		t.Fatalf("a snapshot whose holder finished: %v", err)
	}

	if !found {
		t.Fatal("the scan never found the open file, so nothing was waited for")
	}

	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

// SO IS THE DIRECTORY'S LOCK, which a command that found it free holds until it ends.
func TestALedgersLockIsWaitedFor(t *testing.T) {
	poll := ledgerHolderPoll
	ledgerHolderPoll = 5 * time.Millisecond
	t.Cleanup(func() { ledgerHolderPoll = poll })

	dir := ledgertest.Dir(t)
	fence(t, dir)
	seeing(t)

	lock, err := state.LockStateDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	released := make(chan error, 1)

	time.AfterFunc(200*time.Millisecond, func() { released <- lock.Release() })

	if _, err := hostLedger(t, "snapshot", "--state-dir", dir, "--to", filepath.Join(t.TempDir(), "billet.db"),
		"--wait", "1m"); err != nil {
		t.Errorf("a snapshot whose lock came free: %v", err)
	}

	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

// THE COPY IS ITS LEDGER'S ACCOUNT'S: an older role puts it back with `cp -a`, and a
// control plane does not open root's.
func TestALedgersCopyIsItsOwners(t *testing.T) {
	calls := recordChowns(t)
	seeing(t)

	dir := ledgertest.Dir(t)
	copied := filepath.Join(t.TempDir(), "billet.db")
	fence(t, dir)

	if _, err := hostLedger(t, "snapshot", "--state-dir", dir, "--to", copied, "--wait", "1ms"); err != nil {
		t.Fatal(err)
	}

	uid, gid := ownerOf(t, state.LedgerPath(dir))
	want := []chownCall{{path: copied, uid: uid, gid: gid}}
	if !slices.Equal(*calls, want) {
		t.Errorf("the snapshot gave away %+v, want %+v", *calls, want)
	}
}

// THE COPY IS THE LEDGER AS THE RELEASE BEFORE LEFT IT, never migrated by the binary that
// makes it, and nothing is copied outside the fence or beside a control plane.
func TestALedgersCopyIsNotMigrated(t *testing.T) {
	seeing(t)

	dir := ledgertest.DirOneBehind(t)
	copied := filepath.Join(t.TempDir(), "billet.db")

	want, err := state.PeekMigrations(t.Context(), state.LedgerPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	snapshot := []string{"snapshot", "--state-dir", dir, "--to", copied, "--wait", "1ms"}

	if _, err := hostLedger(t, snapshot...); err == nil || !strings.Contains(err.Error(), "no maintenance fence") {
		t.Errorf("a snapshot without a fence: %v", err)
	}

	fence(t, dir)

	server, err := state.LockStateDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	open, err := os.Open(state.LedgerPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	restore := []string{"restore", "--state-dir", dir, "--no-ledger", "--wait", "1ms"}
	before := readLedgerFile(t, state.LedgerPath(dir))

	for _, args := range [][]string{snapshot, restore} {
		if _, err := hostLedger(t, args...); !errors.Is(err, state.ErrLocked) ||
			!strings.Contains(err.Error(), "process "+strconv.Itoa(os.Getpid())+" (") {
			t.Errorf("%s beside a control plane, which has the ledger open: %v", args[0], err)
		}
	}

	if err := open.Close(); err != nil {
		t.Fatal(err)
	}

	// Nobody has the file open now, and the lock alone still refuses.
	if _, err := hostLedger(t, restore...); !errors.Is(err, state.ErrLocked) {
		t.Errorf("a restore beside a control plane: %v", err)
	}

	if !bytes.Equal(before, readLedgerFile(t, state.LedgerPath(dir))) {
		t.Error("a refused restore changed the ledger")
	}

	if err := server.Release(); err != nil {
		t.Fatal(err)
	}

	absent(t, copied)

	if out, err := hostLedger(t, snapshot...); err != nil || out != "copied the ledger\n" {
		t.Fatalf("snapshot: %v (%q)", err, out)
	}

	for _, path := range []string{copied, state.LedgerPath(dir)} {
		got, err := state.PeekMigrations(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(got, want) {
			t.Errorf("%s holds %d migrations, and the ledger held %d", path, len(got), len(want))
		}
	}

	if info, err := os.Stat(copied); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the copy: %v, %v; want it readable by its owner alone", info, err)
	}

	if _, err := hostLedger(t, snapshot...); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a snapshot over another: %v", err)
	}

	if err := os.Remove(state.LedgerPath(dir)); err != nil {
		t.Fatal(err)
	}

	if out, err := hostLedger(t, "snapshot", "--state-dir", dir, "--to", copied+".none"); err != nil ||
		out != "no ledger\n" {
		t.Errorf("a snapshot of no ledger: %v (%q)", err, out)
	}
}

// PUTTING A LEDGER BACK LEAVES NOTHING OF THE ONE IT REPLACES, and keeps what an older
// role's copy of the whole directory had only in its log.
func TestALedgerPutBackIsWhole(t *testing.T) {
	ctx := t.Context()

	seeing(t)

	// The older role's copy: a ledger whose last write is in its log alone.
	kept := t.TempDir()
	source := ledgertest.Dir(t)

	db, err := state.Open(ctx, source)
	if err != nil {
		t.Fatal(err)
	}

	if err := ledgertest.ClaimAs(ctx, db, "the server before"); err != nil {
		t.Fatal(err)
	}

	for _, suffix := range []string{"", "-wal"} {
		if err := os.WriteFile(filepath.Join(kept, "billet.db"+suffix),
			readLedgerFile(t, state.LedgerPath(source)+suffix), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	log := readLedgerFile(t, filepath.Join(kept, "billet.db-wal"))
	if len(log) == 0 {
		t.Fatal("the copy has no log, so the test stages nothing")
	}

	dir := ledgertest.Dir(t)
	ledger := state.LedgerPath(dir)
	restore := []string{"restore", "--state-dir", dir, "--from", filepath.Join(kept, "billet.db"), "--wait", "1ms"}

	if _, err := hostLedger(t, restore...); err == nil || !strings.Contains(err.Error(), "no maintenance fence") {
		t.Errorf("a restore without a fence: %v", err)
	}

	fence(t, dir)

	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(ledger+suffix, []byte("the candidate's"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// THE CANDIDATE'S LOG IS GONE BEFORE THE COPY HAS THE LEDGER'S NAME (#1557).
	publish := restoreLedgerCopy
	published := 0
	restoreLedgerCopy = func(from, to string, owner os.FileInfo) error {
		if to == ledger {
			published++

			absent(t, ledger+"-wal")
			absent(t, ledger+"-shm")
		}

		return publish(from, to, owner)
	}

	t.Cleanup(func() { restoreLedgerCopy = publish })

	if _, err := hostLedger(t, restore...); err != nil {
		t.Fatalf("restore: %v", err)
	}

	if published != 1 {
		t.Errorf("the ledger was published %d times", published)
	}

	if !bytes.Equal(readLedgerFile(t, ledger), readLedgerFile(t, filepath.Join(kept, "billet.db"))) {
		t.Error("the ledger is not the copy")
	}

	if !bytes.Equal(readLedgerFile(t, ledger+"-wal"), log) {
		t.Error("the ledger's log is not the copy's")
	}

	absent(t, ledger+"-shm")

	if _, err := hostLedger(t, "restore", "--state-dir", dir, "--from", filepath.Join(kept, "gone.db")); err == nil ||
		!strings.Contains(err.Error(), "was not replaced") {
		t.Errorf("a restore of a missing copy: %v", err)
	}

	if !bytes.Equal(readLedgerFile(t, ledger), readLedgerFile(t, filepath.Join(kept, "billet.db"))) ||
		!bytes.Equal(readLedgerFile(t, ledger+"-wal"), log) {
		t.Error("a missing copy changed the ledger or its log")
	}

	// WHAT IS ONLY IN THE LOG IS IN A SNAPSHOT.
	again := t.TempDir()
	if _, err := hostLedger(t, "snapshot", "--state-dir", dir, "--to", state.LedgerPath(again), "--wait", "1ms"); err != nil {
		t.Fatalf("snapshot of a ledger with a log: %v", err)
	}

	copied, err := state.OpenAdmin(ctx, again)
	if err != nil {
		t.Fatal(err)
	}

	claim, err := copied.ControllerHolder(ctx)
	if err := errors.Join(err, copied.Close()); err != nil {
		t.Fatal(err)
	}

	if claim.Holder != "the server before" {
		t.Errorf("the snapshot holds %q's claim, and the log held the server before's", claim.Holder)
	}

	if _, err := hostLedger(t, "restore", "--state-dir", dir, "--no-ledger"); err != nil {
		t.Fatalf("restore --no-ledger: %v", err)
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		absent(t, ledger+suffix)
	}

	for _, args := range [][]string{nil, {"--no-ledger", "--from", ledger}} {
		if _, err := hostLedger(t, append([]string{"restore", "--state-dir", dir}, args...)...); err == nil ||
			!strings.Contains(err.Error(), "one of the two") {
			t.Errorf("restore %v: %v", args, err)
		}
	}
}

// COULD NOT TELL REFUSES. A filesystem that refuses this process is told apart: it is not
// the ledger's.
func TestALedgersUnreadHolderRefuses(t *testing.T) {
	dir := ledgertest.Dir(t)
	holders := []string{"holders", "--state-dir", dir, "--wait", "1ms"}

	proc := t.TempDir()
	fds := filepath.Join(proc, "7", "task", "7", "fd")

	if err := os.MkdirAll(filepath.Dir(fds), 0o755); err != nil {
		t.Fatal(err)
	}

	root := procRoot
	procRoot = proc
	t.Cleanup(func() { procRoot = root })

	// No descriptor table: a thread that has exited.
	if _, err := hostLedger(t, holders...); err != nil {
		t.Errorf("an exited thread: %v", err)
	}

	if err := os.WriteFile(fds, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := hostLedger(t, holders...); err == nil || !strings.Contains(err.Error(), "could not tell") ||
		!strings.Contains(err.Error(), "process 7") {
		t.Errorf("a process whose files could not be listed: %v", err)
	}

	if err := os.Remove(fds); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(fds, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(state.LedgerPath(dir), filepath.Join(fds, "3")); err != nil {
		t.Fatal(err)
	}

	if _, err := hostLedger(t, holders...); err == nil || !strings.Contains(err.Error(), "still open in process 7") {
		t.Errorf("a descriptor on the ledger: %v", err)
	}

	// THE FIRST THREAD HAS EXITED and another has the ledger open.
	second := filepath.Join(proc, "7", "task", "8", "fd")
	if err := os.MkdirAll(filepath.Dir(second), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(fds, second); err != nil {
		t.Fatal(err)
	}

	if _, err := hostLedger(t, holders...); err == nil || !strings.Contains(err.Error(), "still open in process 7") {
		t.Errorf("a second thread's descriptor on the ledger: %v", err)
	}

	if err := os.Rename(second, fds); err != nil {
		t.Fatal(err)
	}

	inspect := statxProc
	t.Cleanup(func() { statxProc = inspect })

	// ANOTHER FILESYSTEM'S FILE may have the ledger's inode number.
	statxProc = func(fd int, path string, flags, mask int, st *unix.Statx_t) error {
		err := inspect(fd, path, flags, mask, st)
		st.Dev_minor++

		return err
	}

	if _, err := hostLedger(t, holders...); err != nil {
		t.Errorf("the ledger's inode number on another filesystem: %v", err)
	}

	// AN ANSWER IT COULD NOT GET IS ASKED FOR AGAIN.
	asked := 0
	statxProc = func(int, string, int, int, *unix.Statx_t) error {
		asked++
		if asked == 1 {
			return unix.EIO
		}

		return unix.ENOENT
	}

	if _, err := hostLedger(t, "holders", "--state-dir", dir, "--wait", "1m"); err != nil || asked != 2 {
		t.Errorf("an answer that came on the second ask, of %d: %v", asked, err)
	}

	for refusal, tells := range map[unix.Errno]bool{
		unix.EACCES: true, unix.ENOTCONN: true, unix.ESTALE: true, unix.ENOENT: true, unix.EIO: false, unix.EPERM: false,
	} {
		statxProc = func(int, string, int, int, *unix.Statx_t) error { return refusal }

		_, err := hostLedger(t, holders...)
		if tells && err != nil {
			t.Errorf("%v on another filesystem: %v", refusal, err)
		}

		if !tells && (err == nil || !strings.Contains(err.Error(), "could not tell")) {
			t.Errorf("%v said nobody has the ledger open: %v", refusal, err)
		}
	}

	// THE KERNEL GUARDING THE PROCESS refuses the link too: here, one that is no link.
	if err := os.Remove(filepath.Join(fds, "3")); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(fds, "3"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	statxProc = func(int, string, int, int, *unix.Statx_t) error { return unix.EACCES }

	if _, err := hostLedger(t, holders...); err == nil || !strings.Contains(err.Error(), "could not tell") {
		t.Errorf("a process that may not be read: %v", err)
	}
}

// A HOLDER IS NAMED BY ITS COMMAND AND NEVER BY AN ARGUMENT, which may be a secret.
func TestALedgersHolderIsNamedWithoutItsArguments(t *testing.T) {
	proc := t.TempDir()
	root := procRoot
	procRoot = proc
	t.Cleanup(func() { procRoot = root })

	for pid, tc := range []struct{ comm, cmdline, want string }{
		{"billet", "/usr/bin/billet\x00local\x00backup\x00--to\x00s3cret\x00", "billet local backup"},
		{"billet", "billet\x00leases\x00release\x001f0a\x00now\x00", "billet leases release"},
		{"billet", "billet\x00a\x00b\x00c\x00secretword\x00", "billet a b c"},
		{"billet", "", "billet"},
		{"sqlite3", "sqlite3\x00secret\x00", `"sqlite3"`},
	} {
		dir := filepath.Join(proc, strconv.Itoa(pid))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		for name, body := range map[string]string{"comm": tc.comm + "\n", "cmdline": tc.cmdline} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if got := holderCommand(pid); got != tc.want {
			t.Errorf("%q is named %q, want %q", tc.cmdline, got, tc.want)
		}
	}
}

// A COMMAND CHANGING THE DIRECTORY HAS ENDED BEFORE IT IS COPIED OR PUT BACK (#2479),
// though it opens no ledger, and where there is no ledger at all. The first ask, made
// while billet serves, waits for it too.
func TestADirectoryACommandIsChangingIsNeitherCopiedNorReplaced(t *testing.T) {
	seeing(t)

	for name, ledger := range map[string]bool{"a ledger": true, "no ledger": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if ledger {
				dir = ledgertest.Dir(t)
			}

			copied := filepath.Join(t.TempDir(), "billet.db")
			holders := []string{"holders", "--state-dir", dir}
			snapshot := []string{"snapshot", "--state-dir", dir, "--to", copied}
			restore := []string{"restore", "--state-dir", dir, "--no-ledger"}

			// Nothing is said of a directory that could be opened a moment later.
			if out, err := hostLedger(t, append(snapshot, "--wait", "1ms")...); err == nil ||
				!strings.Contains(err.Error(), "no maintenance fence") {
				t.Fatalf("with no fence: %q, %v", out, err)
			}

			fence(t, dir)

			change, err := hostauthority.Open(t.Context(), dir, hostauthority.Intent{AcrossFence: true})
			if err != nil {
				t.Fatal(err)
			}

			// THE LEDGER'S LOCK IS HELD AS WELL, so a command that took it first would say so.
			plane, err := state.LockStateDir(dir)
			if err != nil {
				t.Fatal(err)
			}

			for _, args := range [][]string{holders, snapshot, restore} {
				out, err := hostLedger(t, append(args, "--wait", "50ms")...)
				if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, state.ErrLocked) ||
					!strings.Contains(err.Error(), "a command may still be changing "+dir) {
					t.Errorf("%s beside a change: %q, %v", args[0], out, err)
				}
			}

			absent(t, copied)

			if _, err := os.Lstat(state.LedgerPath(dir)); (err == nil) != ledger {
				t.Errorf("the refused restore left the ledger as %v", err)
			}

			if err := errors.Join(plane.Release(), change.Release()); err != nil {
				t.Fatal(err)
			}

			for _, args := range [][]string{holders, snapshot, restore} {
				change, err := hostauthority.Open(t.Context(), dir, hostauthority.Intent{AcrossFence: true})
				if err != nil {
					t.Fatal(err)
				}

				// RELEASED ONLY ONCE THE COMMAND WAITS on its context, which it does for the lock.
				ctx := waitedOn{Context: t.Context(), once: &sync.Once{}, waiting: make(chan struct{})}
				answered := make(chan error, 1)

				go func() {
					answered <- Ledger(ctx, cli.Env{Stdout: io.Discard, Stderr: io.Discard}, append(args, "--wait", "1m"))
				}()

				select {
				case <-ctx.waiting:
				case err := <-answered:
					t.Fatalf("%s answered beside a change: %v", args[0], err)
				}

				if err := change.Release(); err != nil {
					t.Fatal(err)
				}

				if err := <-answered; err != nil {
					t.Errorf("%s once the change ended: %v", args[0], err)
				}
			}
		})
	}
}

// waitedOn is a context that says when somebody first waits on it.
type waitedOn struct {
	context.Context
	once    *sync.Once
	waiting chan struct{}
}

func (w waitedOn) Done() <-chan struct{} {
	w.once.Do(func() { close(w.waiting) })

	return w.Context.Done()
}

// ONLY A HELD LOCK IS A COMMAND TO WAIT FOR: a host whose authority record is damaged is
// said to be that, since nothing there will finish.
func TestADamagedAuthorityIsNotACommandToWaitFor(t *testing.T) {
	seeing(t)

	dir := ledgertest.Dir(t)
	fence(t, dir)

	// A global lock beside no service-account record.
	if err := os.WriteFile(retirement.GlobalLockPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := hostLedger(t, "restore", "--state-dir", dir, "--no-ledger", "--wait", "1ms")

	var damaged retirement.DamagedError
	if !errors.As(err, &damaged) || strings.Contains(err.Error(), "may still be changing") {
		t.Errorf("a damaged authority is refused as %v", err)
	}
}

// A HOST GAINING ITS CONTROL PLANE HAS NO DIRECTORY YET, and nothing to copy.
func TestAnAbsentDirectoryHasNoLedger(t *testing.T) {
	useRetirementRoot(t)

	out, err := hostLedger(t, "snapshot", "--state-dir", filepath.Join(t.TempDir(), "none"),
		"--to", filepath.Join(t.TempDir(), "billet.db"), "--wait", "1ms")
	if err != nil || !strings.Contains(out, "no ledger") {
		t.Errorf("an absent directory: %q, %v", out, err)
	}
}

// A RUNNING BACKUP IS WAITED OUT, as `billet check` waits one out (#1776), and said on
// standard error, which the role quotes only the end of.
func TestTheLedgersCommandsWaitOutABackup(t *testing.T) {
	var out, errOut bytes.Buffer

	intent := ledgerIntent(cli.Env{Stdout: &out, Stderr: &errOut}, time.Second)
	if intent.Create || intent.Wait != time.Second || intent.BackupWait != retirement.BackupWait || intent.Waiting == nil {
		t.Fatalf("the exclusion is asked for as %+v", intent)
	}

	intent.Waiting("pid 7 (billet local backup)")

	if out.Len() != 0 || !strings.Contains(errOut.String(), "held by pid 7 (billet local backup), a backup") {
		t.Errorf("the wait is said as stdout %q, stderr %q", out.String(), errOut.String())
	}
}

package images

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/imagesource"
)

// A PULL'S STAGING IS SWEPT ONLY ONCE NO PULL HOLDS IT (#1577): a pull running holds its
// own; one killed before it cleaned up leaves its lock free, and the next pull removes
// its directory; one a pull kept, for an operator or beside a microVM, is left alone; and
// one an older billet made, with no lock beside it, only once it is old.
func TestAPullsStagingIsSweptOnlyOnceNoPullHoldsIt(t *testing.T) {
	noLoopDevices(t)

	staging := t.TempDir()
	var out strings.Builder
	env := cli.Env{Stdout: &out, Stderr: &out}

	running, releaseRunning, err := holdPullDir(staging)
	if err != nil {
		t.Fatalf("holdPullDir: %v", err)
	}
	defer releaseRunning()

	// KILLED: its lock's file stays, and nobody holds it.
	killed, releaseKilled, err := holdPullDir(staging)
	if err != nil {
		t.Fatalf("holdPullDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(killed, "rootfs.img"), []byte("eighty gigabytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(killed+pullHeldSuffix, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	releaseKilled() // gives back the hold and removes its file ...
	// ... which a kill would not have: put the file back, held by nobody.
	if err := os.WriteFile(killed+pullHeldSuffix, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = held.Close()

	kept, releaseKept, err := holdPullDir(staging)
	if err != nil {
		t.Fatalf("holdPullDir: %v", err)
	}
	releaseKept()
	if _, err := keepPullDir(kept); err != nil {
		t.Fatal(err)
	}
	// OLD, so only its mark keeps it: it has no lock beside it, as a kept pull's has not.
	keptOld := time.Now().Add(-unheldStagingAge - time.Hour)
	if err := os.Chtimes(kept, keptOld, keptOld); err != nil {
		t.Fatal(err)
	}

	olderFresh := filepath.Join(staging, "pull-older-fresh")
	olderStale := filepath.Join(staging, "pull-older-stale")
	for _, dir := range []string{olderFresh, olderStale} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-unheldStagingAge - time.Hour)
	if err := os.Chtimes(olderStale, old, old); err != nil {
		t.Fatal(err)
	}

	sweepPullDirs(env, staging)

	for dir, want := range map[string]bool{
		running: true, killed: false, kept: true, olderFresh: true, olderStale: false,
	} {
		_, err := os.Lstat(dir)
		if got := err == nil; got != want {
			t.Errorf("%s present %v after the sweep, want %v (%v)", filepath.Base(dir), got, want, err)
		}
	}
	if _, err := os.Lstat(killed + pullHeldSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the killed pull's lock file outlived its directory: %v", err)
	}
	if !strings.Contains(out.String(), filepath.Base(killed)) {
		t.Errorf("the sweep did not say what it removed: %q", out.String())
	}
}

// noLoopDevices makes this host one with no loop device for the rest of the test, which
// so may not run in parallel with another that asks.
func noLoopDevices(t *testing.T) {
	t.Helper()

	savedBlock, savedBacking := sysBlock, loopBacking
	t.Cleanup(func() { sysBlock, loopBacking = savedBlock, savedBacking })
	sysBlock = t.TempDir()
	loopBacking = func(name string) (loopFile, bool, error) {
		t.Errorf("asked %s, on a host with no loop device", name)

		return loopFile{}, false, nil
	}
}

// A PULL HOLDS ITS STAGING BEFORE IT MAKES IT (#1577), so no sweep can see a pull's
// directory unheld, and the hold is one flock refuses to a second taker.
func TestAPullHoldsItsStagingBeforeItIsMade(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()
	dir, release, err := holdPullDir(staging)
	if err != nil {
		t.Fatalf("holdPullDir: %v", err)
	}
	if free(dir + pullHeldSuffix) {
		t.Fatal("a running pull's staging reads free")
	}
	f, err := os.OpenFile(dir+pullHeldSuffix, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
		t.Fatal("a second taker took a running pull's hold")
	}
	release()
	if _, err := os.Lstat(dir + pullHeldSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a released hold left its file: %v", err)
	}
}

// A TRANSFER THAT FAILED IS ASKED AGAIN, AND NOTHING ELSE IS (#1577).
func TestADownloadIsAskedAgainOnlyForATransferThatFailed(t *testing.T) {
	t.Parallel()

	transfer := fmt.Errorf("%w: connection reset by peer", imagesource.ErrTransfer)
	digest := errors.New("imagesource: part006 hashes to something else")

	for name, tc := range map[string]struct {
		answers []error
		calls   int
		fails   bool
	}{
		"a reset, then the bytes": {[]error{transfer, nil}, 2, false},
		"three resets":            {[]error{transfer, transfer, transfer, nil}, 3, true},
		"a digest that differs":   {[]error{digest, nil}, 1, true},
		"the bytes at once":       {[]error{nil}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			var out strings.Builder
			err := downloadAsset(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, func(context.Context) error {
				calls++

				return tc.answers[calls-1]
			}, "rootfs.img.zst.part006", 0)
			if calls != tc.calls || (err != nil) != tc.fails {
				t.Fatalf("asked %d times, answered %v; want %d times, failing %v", calls, err, tc.calls, tc.fails)
			}
		})
	}

	// A PULL THAT ENDED, its budget or a signal, asks nothing again and waits for nothing.
	t.Run("a pull that ended", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		var out strings.Builder
		err := downloadAsset(ctx, cli.Env{Stdout: &out, Stderr: &out}, func(context.Context) error {
			calls++
			cancel()

			return transfer
		}, "rootfs.img.zst.part006", time.Hour)
		if calls != 1 || err == nil {
			t.Fatalf("asked %d times, answered %v; want once, failing", calls, err)
		}
		if strings.Contains(out.String(), "asking again") {
			t.Fatalf("a pull that ended said it would ask again: %q", out.String())
		}
	})
}

// A PULL'S BUDGET IS ITS IMAGE'S SIZE (#1577): the image measured on 2026-12-06, 13.7 GiB
// as published, gets thirty minutes and ten a gibibyte, past twice its seventy.
func TestAPullsBudgetIsItsImagesSize(t *testing.T) {
	t.Parallel()

	m := &imagesource.Manifest{Schema: imagesource.SchemaV2, Rootfs: imagesource.Asset{
		Name: "rootfs.img.zst", Size: 137 << 30 / 10, SHA256: strings.Repeat("a", 64),
	}}
	got := pullBudget(m, 2*time.Hour)
	if want := pullBudgetBase + 137*pullBudgetPerGiB/10; got < want-time.Minute || got > want+time.Minute {
		t.Fatalf("the budget for 13.7 GiB is %v, want about %v", got, want)
	}
	if got < 140*time.Minute {
		t.Fatalf("the budget for 13.7 GiB is %v, under twice the seventy minutes measured", got)
	}

	// AN IMAGE THAT LEAVES COMPONENTS OUT may be completed, and the budget holds the
	// completion's own bound beside it.
	m.Components = []imagesource.Component{{Name: "google-chrome", Space: 600 << 20}}
	if withCompletion := pullBudget(m, 2*time.Hour); withCompletion != got+2*time.Hour {
		t.Fatalf("the budget with a completion is %v, want %v and the completion's two hours", withCompletion, got)
	}
}

// A LOCK A PULL KILLED BETWEEN ITS LOCK AND ITS DIRECTORY LEFT is removed, and one a
// pull holds is not (#1577).
func TestASweepRemovesALockWhoseDirectoryIsGone(t *testing.T) {
	noLoopDevices(t)

	staging := t.TempDir()
	orphan := filepath.Join(staging, "pull-killed"+pullHeldSuffix)
	if err := os.WriteFile(orphan, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := holdPullLock(staging)
	if err != nil {
		t.Fatalf("holdPullLock: %v", err)
	}
	defer func() { _ = held.Close() }()

	var out strings.Builder
	sweepPullDirs(cli.Env{Stdout: &out, Stderr: &out}, staging)

	if _, err := os.Lstat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a lock nobody holds, with no directory, outlived the sweep: %v", err)
	}
	if _, err := os.Lstat(held.Name()); err != nil {
		t.Errorf("a lock a pull holds was removed: %v", err)
	}
}

// A LOCK REMOVED BEFORE IT WAS HELD holds nothing (#1577): a pull holds only a file still
// named where a sweep looks.
func TestAPullsLockIsTheFileStillNamed(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()
	held, err := holdPullLock(staging)
	if err != nil {
		t.Fatalf("holdPullLock: %v", err)
	}
	defer func() { _ = held.Close() }()
	if !heldStill(held) {
		t.Fatal("a lock just held reads as removed")
	}
	if err := os.Remove(held.Name()); err != nil {
		t.Fatal(err)
	}
	if heldStill(held) {
		t.Fatal("a lock whose file was removed reads as still named")
	}
}

// A LOCK A SWEEP REMOVED BEFORE IT WAS HELD IS MADE AGAIN (#1577), so a pull never holds
// a file no sweep can see.
func TestAPullMakesItsLockAgainWhenASweepRemovedIt(t *testing.T) {
	made := pullLockMade
	t.Cleanup(func() { pullLockMade = made })
	removed := 0
	pullLockMade = func(path string) {
		if removed == 0 {
			removed++
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		}
	}

	held, err := holdPullLock(t.TempDir())
	if err != nil {
		t.Fatalf("holdPullLock: %v", err)
	}
	defer func() { _ = held.Close() }()
	if removed != 1 || !heldStill(held) {
		t.Fatalf("removed %d, held still %v: the pull holds a lock no sweep can see", removed, heldStill(held))
	}
}

// A DIRECTORY WHOSE FILE BACKS A LOOP DEVICE IS LEFT (#1577), however old and unheld, by
// the file's device and inode whatever path the attacher knew it by, and one a device
// could not be asked about is left too.
func TestASweepLeavesADirectoryALoopDeviceBacks(t *testing.T) {
	savedBlock, savedBacking := sysBlock, loopBacking
	t.Cleanup(func() { sysBlock, loopBacking = savedBlock, savedBacking })

	staging := t.TempDir()
	old := time.Now().Add(-unheldStagingAge - time.Hour)
	dirs := map[string]string{}
	makeOld := func(name string) {
		dir := filepath.Join(staging, "pull-"+name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "rootfs.img"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		dirs[name] = dir
	}
	makeOld("attached")
	makeOld("free")
	identity := func(path string) loopFile {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		id, ok := fileIdentity(info)
		if !ok {
			t.Fatal("no identity")
		}

		return id
	}
	attached := identity(filepath.Join(dirs["attached"], "rootfs.img"))
	sysBlock = t.TempDir()
	for _, name := range []string{"loop0", "loop1", "loop2", "nvme0n1"} {
		if err := os.Mkdir(filepath.Join(sysBlock, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	asked := map[string]bool{}
	loopBacking = func(name string) (loopFile, bool, error) {
		asked[name] = true
		switch name {
		case "loop0":
			return attached, true, nil
		case "loop1":
			// THE SAME INODE ON ANOTHER DEVICE is another file.
			return loopFile{dev: attached.dev + 1, ino: attached.ino}, true, nil
		default:
			return loopFile{}, false, nil
		}
	}

	var out strings.Builder
	sweepPullDirs(cli.Env{Stdout: &out, Stderr: &out}, staging)
	if _, err := os.Lstat(dirs["attached"]); err != nil {
		t.Fatalf("a directory a loop device backs was removed: %v", err)
	}
	if _, err := os.Lstat(dirs["free"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an old unheld directory no loop device backs was left: %v", err)
	}
	if !strings.Contains(out.String(), "a loop device is attached") {
		t.Fatalf("the sweep did not say why it left it: %q", out.String())
	}
	if asked["nvme0n1"] {
		t.Fatal("a device that is no loop device was asked what it backs")
	}

	// COULD NOT TELL: a device that cannot be asked leaves the directory.
	makeOld("unasked")
	loopBacking = func(string) (loopFile, bool, error) { return loopFile{}, false, errors.New("permission denied") }
	out.Reset()
	sweepPullDirs(cli.Env{Stdout: &out, Stderr: &out}, staging)
	if _, err := os.Lstat(dirs["unasked"]); err != nil {
		t.Fatalf("a directory no device could be asked about was removed: %v", err)
	}
	if !strings.Contains(out.String(), "could not tell") {
		t.Fatalf("the sweep did not say it could not tell: %q", out.String())
	}

	// ON LINUX, NO LIST OF BLOCK DEVICES is sysfs not mounted, never no loop device.
	if runtime.GOOS == "linux" {
		sysBlock = filepath.Join(t.TempDir(), "absent")
		if backs, known := backsLoopDevice(dirs["unasked"]); backs || known {
			t.Fatalf("an absent device list read as backs %v, known %v", backs, known)
		}
	}
}

// A LOOP DEVICE THAT DOES NOT ANSWER is could-not-tell, never one that backs nothing
// (#1577): asking one stats its file, which a hung network filesystem holds for ever.
func TestALoopDeviceThatDoesNotAnswerIsCouldNotTell(t *testing.T) {
	savedBacking, savedBound := loopBacking, loopAskBound
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		loopBacking, loopAskBound = savedBacking, savedBound
	})
	loopAskBound = 50 * time.Millisecond
	loopBacking = func(string) (loopFile, bool, error) {
		<-release

		return loopFile{}, false, nil
	}

	if _, _, err := askLoop("loop3"); !errors.Is(err, errLoopAskBound) {
		t.Fatalf("got %v, want the device's silence named", err)
	}

	// AND THE SWEEP ASKS SO, leaving what it could not tell about.
	savedBlock := sysBlock
	t.Cleanup(func() { sysBlock = savedBlock })
	sysBlock = t.TempDir()
	if err := os.Mkdir(filepath.Join(sysBlock, "loop3"), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rootfs.img"), []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if backs, known := backsLoopDevice(dir); backs || known {
		t.Fatalf("a silent device read as backs %v, known %v", backs, known)
	}
}

// A KEPT DIRECTORY IS SAID, and a mark whose directory is gone is removed (#1577).
func TestASweepSaysWhatItKeeps(t *testing.T) {
	noLoopDevices(t)

	staging := t.TempDir()
	kept := filepath.Join(staging, "pull-kept")
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := keepPullDir(kept); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(staging, "pull-gone"+pullKeptSuffix)
	if err := os.WriteFile(stray, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	sweepPullDirs(cli.Env{Stdout: &out, Stderr: &out}, staging)
	if !strings.Contains(out.String(), "leaving "+kept+", marked kept") {
		t.Fatalf("the sweep did not say what it keeps: %q", out.String())
	}
	if _, err := os.Lstat(kept); err != nil {
		t.Fatalf("a kept directory was removed: %v", err)
	}
	if _, err := os.Lstat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a mark whose directory is gone was left: %v", err)
	}
}

// A DOCKER NODE'S PULL REFUSES --budget rather than ignore it (#1577).
func TestADockerPullRefusesABudget(t *testing.T) {
	t.Parallel()

	if err := refuseFirecrackerFlags([]string{"budget"}); err == nil || !strings.Contains(err.Error(), "--budget") {
		t.Fatalf("got %v, want --budget refused", err)
	}
}

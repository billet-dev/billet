//go:build linux

package guestbrowser

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestcgroup"
)

// A MICROVM'S ENGINE DOES THE BROWSER ACCOUNT'S FILE WORK BY ITS HELPER, ALONE AND PROVED: as
// root, with a subtree delegated and the browser account's own directory made its alone, the
// engine makes a launch and restores a profile into it, saves it into its own state, removes it,
// and sweeps all but the launch it keeps, each by the helper as the browser account in a leaf of
// its own; a pack that is none is refused as such and its launch removed; a helper is refused
// while another process of the account runs, and its answer is void if it left one; and no
// helper's leaf is left after.
func TestAMicroVMEnginesFileWorkIsTheHelpersAloneAndProved(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree and starts the helper as the browser account")
	}

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	subtree, err := guestcgroup.Delegate("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]), 0, 0,
		guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		leaves, _ := os.ReadDir(filepath.Join(subtree, guestcgroup.Launches)) //nolint:errcheck // none, if it went
		for _, l := range leaves {
			_ = os.WriteFile(filepath.Join(subtree, guestcgroup.Launches, l.Name(), "cgroup.kill"), []byte("1"), 0) //nolint:errcheck // gone already
			_ = os.Remove(filepath.Join(subtree, guestcgroup.Launches, l.Name()))
		}

		for _, d := range []string{guestcgroup.Launches, guestcgroup.EngineLeaf, ""} {
			_ = os.Remove(filepath.Join(subtree, d))
		}
	})

	asSubreaper(t)

	browserDir, helper := helperAndBrowserDir(t)

	e := NewEngine(Config{State: t.TempDir(), Launches: subtree, MicroVM: true, BrowserDir: browserDir, Helper: helper})
	e.browser = ids{testAccount, testAccount}

	// A PROFILE'S PACK.
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "Default"), 0o700); err != nil ||
		os.WriteFile(filepath.Join(src, "Default", "Preferences"), []byte("state"), 0o600) != nil {
		t.Fatal(err)
	}

	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}

	var pack bytes.Buffer
	if err := Pack(srcRoot, &pack); err != nil {
		t.Fatal(err)
	}

	_ = srcRoot.Close()

	launch, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	b := &browser{uid: testAccount, gid: testAccount, launch: launch}

	// MADE AND RESTORED, as the browser account.
	if err := e.prepareMicroVM(t.Context(), b, bytes.NewReader(pack.Bytes())); err != nil {
		t.Fatal(err)
	}

	restored := filepath.Join(b.profile, "Default", "Preferences")

	info, err := os.Lstat(restored)
	if err != nil {
		t.Fatal(err)
	}

	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != testAccount || st.Gid != testAccount {
		t.Errorf("the restored profile is not the browser account's: %v", info.Sys())
	}

	// SAVED INTO THE ENGINE'S OWN STATE, the same profile, packed by the helper: as root this
	// test's engine could read the profile itself, which a MicroVM's engine cannot.
	before := e.helpers

	if err := e.save(t.Context(), b); err != nil {
		t.Fatal(err)
	}

	if e.helpers != before+1 {
		t.Errorf("the save ran %d helpers, want the one that packs", e.helpers-before)
	}

	saved, err := e.openKept()
	if err != nil {
		t.Fatal(err)
	}

	back := t.TempDir()

	backRoot, err := os.OpenRoot(back)
	if err != nil {
		t.Fatal(err)
	}

	err = Unpack(saved.Body, backRoot, os.Getuid(), os.Getgid())
	_ = saved.Body.Close()
	_ = backRoot.Close()

	if err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(back, "Default", "Preferences")); err != nil || string(got) != "state" {
		t.Errorf("the saved profile: %q, %v", got, err)
	}

	// A PROFILE THE PACK REFUSES (a file linked twice) IS REFUSED AS INVALID, not could-not-tell,
	// so its node keeps nothing and its stop ends.
	linked := filepath.Join(b.profile, "Default", "Cookies")
	if err := os.Link(restored, linked); err != nil {
		t.Fatal(err)
	}

	if err := e.save(t.Context(), b); !errors.Is(err, ErrPackInvalid) {
		t.Errorf("a profile with a file linked twice: %v, want ErrPackInvalid", err)
	}

	// AND LEAVES NOTHING: no pack kept, under its name or its partial's.
	if e.kept != nil {
		t.Errorf("a refused save kept %+v", e.kept)
	}

	for _, name := range []string{savedPrefix + b.launch, savedPrefix + b.launch + partialSuffix} {
		if _, err := os.Lstat(filepath.Join(e.cfg.State, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused save left %s: %v", name, err)
		}
	}

	if err := os.Remove(linked); err != nil {
		t.Fatal(err)
	}

	// THE DISPLAY'S COOKIE, written as the browser account in the launch's tree.
	xauth := filepath.Join(b.dir, "Xauthority")
	if err := e.writeCookie(t.Context(), b, xauth, []byte("cookie"),
		&syscall.Credential{Uid: testAccount, Gid: testAccount}); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Lstat(xauth); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the cookie: %v, %v", info, err)
	} else if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != testAccount {
		t.Errorf("the cookie is not the browser account's: %v", info.Sys())
	}

	if got, err := os.ReadFile(xauth); err != nil || string(got) != "cookie" {
		t.Errorf("the cookie holds %q, %v", got, err)
	}

	// REMOVED.
	e.removeDir(t.Context(), b)

	if _, err := os.Lstat(b.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed launch: %v", err)
	}

	// A PACK THAT IS NONE IS REFUSED AS INVALID, its launch removed.
	bad := &browser{uid: testAccount, gid: testAccount, launch: launch}
	if err := e.prepareMicroVM(t.Context(), bad, strings.NewReader("not a pack")); !errors.Is(err, ErrPackInvalid) {
		t.Errorf("a pack that is none: %v, want ErrPackInvalid", err)
	}

	if _, err := os.Lstat(bad.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused pack's launch: %v", err)
	}

	// THE SWEEP KEEPS ONLY THE LAUNCH KEPT.
	for _, n := range []string{"launch-7", "launch-8"} {
		if err := e.runHelper(t.Context(), testAccount, testAccount, HelperMake, n, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
	}

	e.pending = &browser{dir: filepath.Join(browserDir, "launch-8")}

	if err := e.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}

	e.pending = nil

	for name, want := range map[string]bool{"launch-7": false, "launch-8": true} {
		if _, err := os.Lstat(filepath.Join(browserDir, name)); (err == nil) != want {
			t.Errorf("after the sweep, %s there: %v, want %v", name, err == nil, want)
		}
	}

	// REFUSED WHILE ANOTHER PROCESS OF THE ACCOUNT RUNS.
	other := exec.CommandContext(t.Context(), "/bin/sleep", "60")
	other.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: testAccount, Gid: testAccount, Groups: []uint32{}}}

	if err := other.Start(); err != nil {
		t.Fatal(err)
	}

	e.accountEnded = func(uid uint32) error {
		if uid == testAccount && other.ProcessState == nil {
			return errors.New("a process of the account runs")
		}

		return nil
	}

	if err := e.runHelper(t.Context(), testAccount, testAccount, HelperMake, "launch-9", nil, io.Discard); !errors.Is(err, errHelperUnproved) ||
		!errors.Is(packErr(err), ErrInternal) {
		t.Errorf("beside another process of the account: %v, want errHelperUnproved, could-not-tell", err)
	}

	_ = other.Process.Kill() //nolint:errcheck // one already gone has nothing to kill
	_ = other.Wait()         //nolint:errcheck // killed

	if _, err := os.Lstat(filepath.Join(browserDir, "launch-9")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused helper made its launch: %v", err)
	}

	e.accountEnded = endAccount

	// VOID IF IT LEFT A PROCESS, and never held by one that keeps its output's pipe open.
	var out bytes.Buffer

	start := time.Now()
	if err := e.runHelper(t.Context(), testAccount, testAccount, "leave", "launch-1", nil, &out); !errors.Is(err, errHelperUnproved) ||
		!errors.Is(packErr(err), ErrInternal) {
		t.Errorf("a helper that left a process: %v, want errHelperUnproved, could-not-tell", err)
	}

	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("a helper that left a process holding its pipe kept the engine %s", took)
	}

	// AND NO HELPER'S LEAF IS LEFT.
	leaves, err := os.ReadDir(filepath.Join(subtree, guestcgroup.Launches))
	if err != nil {
		t.Fatal(err)
	}

	for _, l := range leaves {
		if l.IsDir() {
			t.Errorf("a leaf is left: %s", l.Name())
		}
	}
}

// helperAndBrowserDir is a MicroVM's engine's helper, this test binary copied where the browser
// account (testAccount) can run it, and that account's own directory, its alone, as the agent
// makes it.
func helperAndBrowserDir(t *testing.T) (string, []string) {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(t.TempDir(), "helper")
	for _, d := range []string{filepath.Dir(bin), filepath.Dir(filepath.Dir(bin))} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(bin, data, 0o755); err != nil {
		t.Fatal(err)
	}

	browserDir := filepath.Join(t.TempDir(), "browser")
	if err := os.Chmod(filepath.Dir(browserDir), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(browserDir, 0o700); err != nil || os.Chown(browserDir, testAccount, testAccount) != nil {
		t.Fatal(err)
	}

	return browserDir, []string{bin, asHelper}
}

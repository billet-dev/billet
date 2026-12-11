package guest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/guestmicrovm"
)

// A FORK'S MACHINE ID IS 32 HEX DIGITS, installed whole, every account's to read: anything else
// is refused and nothing is written.
func TestAForksMachineIDIsInstalledWholeOrNotAtAll(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	m := &microvmSession{layout: microvmLayout{MachineID: filepath.Join(dir, "machine-id")}}

	for _, bad := range []string{"", "0123", strings.Repeat("A", 32), strings.Repeat("0", 31) + "g", strings.Repeat("0", 33),
		strings.Repeat("0", 32) + "\n"} {
		if err := m.writeMachineID(bad); err == nil {
			t.Errorf("%q was installed", bad)
		}
	}

	if _, err := os.Stat(m.layout.MachineID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused machine id left %v", err)
	}

	if err := m.writeMachineID(testMachineID); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(m.layout.MachineID)
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Errorf("the machine id: %v, %v; want it every account's to read", info, err)
	}

	if got, err := os.ReadFile(m.layout.MachineID); err != nil || string(got) != testMachineID+"\n" {
		t.Errorf("the machine id reads %q, %v", got, err)
	}

	if _, err := os.Stat(m.layout.MachineID + ".billet"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its staged copy was left: %v", err)
	}
}

// THE KERNEL'S LOG IS RESTRICTED, AND READ BACK SO: a setting that does not read 1 after it is
// written refuses.
func TestTheKernelsLogIsRestrictedAndReadBack(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "dmesg_restrict")
	if err := os.WriteFile(path, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := &microvmSession{layout: microvmLayout{DmesgRestrict: path}}
	if err := m.restrictKernelLog(); err != nil {
		t.Fatalf("restrict: %v", err)
	}

	if got, err := os.ReadFile(path); err != nil || string(got) != "1\n" {
		t.Errorf("the setting reads %q, %v", got, err)
	}

	// A SETTING THAT READS BACK OTHERWISE, as a directory named for it does not read at all.
	m.layout.DmesgRestrict = t.TempDir()
	if err := m.restrictKernelLog(); err == nil {
		t.Error("a setting that could not be written was taken as restricted")
	}
}

// A SESSION'S DIRECTORY IS MADE AFRESH: what was there is gone, it is the owner's with its mode,
// and a path that is not absolute and clean is refused.
func TestASessionsDirectoryIsMadeAfresh(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "made")
	if err := os.MkdirAll(filepath.Join(dir, "left"), 0o777); err != nil || os.WriteFile(filepath.Join(dir, "left", "x"), []byte("x"), 0o600) != nil {
		t.Fatal(err)
	}

	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())

	if err := makeDirAfresh(dir, uid, gid, 0o710); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("what was there before: %v, %v", entries, err)
	}

	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode().Perm() != 0o710 || st.Uid != uid || st.Gid != gid {
		t.Errorf("the directory is %v, owned %v", info.Mode(), info.Sys())
	}

	for _, bad := range []string{"relative/dir", dir + "/../made", ""} {
		if err := makeDirAfresh(bad, uid, gid, 0o700); err == nil {
			t.Errorf("%q was made", bad)
		}
	}
}

// A SESSION STARTS ONCE, and its stop is safe whatever its start reached: before it, twice, and
// after a start refused before it did anything.
func TestASessionStartsOnceAndStopsWhateverItReached(t *testing.T) {
	t.Parallel()

	m := &microvmSession{layout: microvmLayout{MachineID: filepath.Join(t.TempDir(), "machine-id")}}

	if err := m.Start(context.Background(), guestmicrovm.Started{Digest: "not hex"}); err == nil {
		t.Fatal("a start with no digest was taken")
	}

	if err := m.Start(context.Background(), guestmicrovm.Started{}); !errors.Is(err, errSessionUsed) {
		t.Errorf("a second start: %v, want errSessionUsed", err)
	}

	for range 2 {
		if err := m.Stop(context.Background()); err != nil {
			t.Errorf("a stop of a start that reached nothing: %v", err)
		}
	}

	stopped := &microvmSession{}
	if err := stopped.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := stopped.Start(context.Background(), guestmicrovm.Started{}); !errors.Is(err, errSessionUsed) {
		t.Errorf("a start after a stop: %v, want errSessionUsed", err)
	}
}

package guest

import (
	"crypto/sha256"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmegress"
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

	// A SETTING THAT COULD NOT BE WRITTEN, a directory named for it, and one written that reads
	// back otherwise, as /dev/null takes a write and reads nothing.
	for _, bad := range []string{t.TempDir(), "/dev/null"} {
		m.layout.DmesgRestrict = bad
		if err := m.restrictKernelLog(); err == nil {
			t.Errorf("%s was taken as restricted", bad)
		}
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

	// A LINK PLANTED AT THE PATH is removed, never followed: what it named is left whole, and
	// the path is the directory made.
	named := t.TempDir()
	if err := os.WriteFile(filepath.Join(named, "kept"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(named, linked); err != nil {
		t.Fatal(err)
	}

	if err := makeDirAfresh(linked, uid, gid, 0o700); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Lstat(linked); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("the planted link's path: %v, %v; want the directory made", info, err)
	}

	if _, err := os.Stat(filepath.Join(named, "kept")); err != nil {
		t.Errorf("what the planted link named was touched: %v", err)
	}
}

// A SESSION STARTS ONCE, and its stop is safe whatever its start reached: before it, twice, and
// after a start refused before it did anything.
func TestASessionStartsOnceAndStopsWhateverItReached(t *testing.T) {
	t.Parallel()

	m := &microvmSession{layout: microvmLayout{MachineID: filepath.Join(t.TempDir(), "machine-id")}, procs: &procSet{}}

	if err := m.Start(t.Context(), guestmicrovm.Started{Digest: "not hex"}); err == nil {
		t.Fatal("a start with no digest was taken")
	}

	if err := m.Start(t.Context(), guestmicrovm.Started{}); !errors.Is(err, errSessionUsed) {
		t.Errorf("a second start: %v, want errSessionUsed", err)
	}

	for range 2 {
		if err := m.Stop(t.Context()); err != nil {
			t.Errorf("a stop of a start that reached nothing: %v", err)
		}
	}

	stopped := &microvmSession{}
	if err := stopped.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := stopped.Start(t.Context(), guestmicrovm.Started{}); !errors.Is(err, errSessionUsed) {
		t.Errorf("a start after a stop: %v, want errSessionUsed", err)
	}
}

// A SESSION'S STOP LETS GO OF THE BRIDGE'S LISTENER whatever its start reached: one refused before
// the bridge was opened leaves no port held. A session missing what it needs is never made.
func TestASessionsStopLetsGoOfTheBridgesListener(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	m, err := newMicroVMSession(microvmLayout{}, "/bin/true", guestcgroup.Limits{}, l, os.Stderr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := m.Start(t.Context(), guestmicrovm.Started{Digest: "not hex"}); err == nil {
		t.Fatal("a start with no digest was taken")
	}

	if err := m.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("the bridge's listener after the stop: %v, want it closed", err)
	}

	quiet := slog.New(slog.DiscardHandler)

	for why, missing := range map[string]func() (*microvmSession, error){
		"no binary": func() (*microvmSession, error) {
			return newMicroVMSession(microvmLayout{}, "", guestcgroup.Limits{}, l, os.Stderr, quiet)
		},
		"no listener": func() (*microvmSession, error) {
			return newMicroVMSession(microvmLayout{}, "/b", guestcgroup.Limits{}, nil, os.Stderr, quiet)
		},
		"no engine log": func() (*microvmSession, error) {
			return newMicroVMSession(microvmLayout{}, "/b", guestcgroup.Limits{}, l, nil, quiet)
		},
		"no log": func() (*microvmSession, error) {
			return newMicroVMSession(microvmLayout{}, "/b", guestcgroup.Limits{}, l, os.Stderr, nil)
		},
	} {
		if _, err := missing(); err == nil {
			t.Errorf("a session with %s was made", why)
		}
	}
}

// A GRANT ASKED AGAIN IS ANSWERED AS IT WAS, AND ANOTHER IS REFUSED: a node whose ok was lost asks
// the same grant again, and its forwarder, once it serves, is never handed a second.
func TestAGrantAskedAgainIsAnsweredAsItWas(t *testing.T) {
	t.Parallel()

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	grant := microvmegress.Grant{
		Credential: cred, Gateway: netip.MustParseAddrPort("203.0.113.10:3128"), Identity: sha256.Sum256([]byte("gateway")),
	}

	encoded, err := microvmegress.AppendGrant(nil, grant)
	if err != nil {
		t.Fatal(err)
	}

	m := &microvmSession{}
	m.fwd.asked, m.fwd.served, m.fwd.started, m.fwd.done = true, encoded, true, make(chan struct{})

	if err := m.startForwarder(t.Context(), grant); err != nil {
		t.Errorf("the same grant asked again: %v, want answered as it was", err)
	}

	other := grant
	other.Gateway = netip.MustParseAddrPort("203.0.113.11:3128")

	if err := m.startForwarder(t.Context(), other); !errors.Is(err, errGrantAgain) {
		t.Errorf("another grant once one serves: %v, want errGrantAgain", err)
	}

	// ITS FORWARDER ENDED: the same grant is refused, since nothing serves it.
	close(m.fwd.done)

	if err := m.startForwarder(t.Context(), grant); !errors.Is(err, errGrantAgain) {
		t.Errorf("the same grant once its forwarder ended: %v, want errGrantAgain", err)
	}

	// ASKED, NEVER SERVED: no grant is answered, the same one neither.
	unserved := &microvmSession{}
	unserved.fwd.asked = true

	if err := unserved.startForwarder(t.Context(), grant); !errors.Is(err, errGrantAgain) {
		t.Errorf("a grant again where none serves: %v, want errGrantAgain", err)
	}
}

// THE ENGINE'S WAY TO ITS FORWARDER IS PROVED SEARCHABLE AS THE KERNEL READS A MODE: the owner's
// bits for its owner, the group's for its group, the others' for anyone else; one directory on the
// way closed to the account is refused by name.
func TestTheEnginesWayToItsForwarderIsProvedSearchable(t *testing.T) {
	t.Parallel()

	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	top := t.TempDir()
	dir := filepath.Join(top, "billet", "egress")

	// THE TEST'S OWN DIRECTORIES OPEN TO ANY ACCOUNT, the testing package making them its owner's
	// alone, so the parent below is all that is judged.
	for _, d := range []string{filepath.Dir(top), top} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := proveSearchable(dir, uid, gid); err != nil {
		t.Fatalf("a way open to its owner: %v", err)
	}

	// THE EGRESS DIRECTORY ITSELF IS THE ONE JUDGED: its parents stay open, so it is read whatever
	// its own mode, and the refusal is the proof's.
	for _, tc := range []struct {
		mode     os.FileMode
		uid, gid uint32
		want     bool
	}{
		{0o700, uid, gid, true},
		{0o600, uid, gid, false},
		// THE OWNER'S BITS ALONE FOR ITS OWNER, whatever the others' say.
		{0o011, uid, gid, false},
		{0o710, uid + 1, gid, true},
		{0o700, uid + 1, gid, false},
		// THE GROUP'S BITS ALONE FOR ITS GROUP, whatever the others' say.
		{0o701, uid + 1, gid, false},
		{0o701, uid + 1, gid + 1, true},
		{0o770, uid + 1, gid + 1, false},
	} {
		if err := os.Chmod(dir, tc.mode); err != nil {
			t.Fatal(err)
		}

		err := proveSearchable(dir, tc.uid, tc.gid)
		if got := err == nil; got != tc.want {
			t.Errorf("a directory %v, the account %d:%d: %v, want searchable %v", tc.mode, tc.uid, tc.gid, err, tc.want)
		}

		if err != nil && !strings.Contains(err.Error(), "may not search "+dir+",") {
			t.Errorf("the refusal is not the proof's of %s: %v", dir, err)
		}
	}

	// A LINK ON THE WAY IS REFUSED, whatever it leads to.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(top, "link")
	if err := os.Symlink(filepath.Join(top, "billet"), link); err != nil {
		t.Fatal(err)
	}

	if err := proveSearchable(filepath.Join(link, "egress"), uid, gid); err == nil || !strings.Contains(err.Error(), "is no directory") {
		t.Errorf("a way through a link: %v, want it refused", err)
	}
}

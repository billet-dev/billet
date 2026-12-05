package guest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/guestsecrets"
)

// THE HOME'S DOCUMENTS ARE KEPT WHOLE IN A DIRECTORY ITS OWNER ALONE ENTERS, reached through
// its descriptor (#514): a pending one is never read as confirmed, the confirmed one changes
// only when a pending one is confirmed, and a directory another may enter or own, a link in
// the directory's or the document's place, or a document of no size is refused.
func TestTheHomesDocumentsAreKeptOnlyWhereItsOwnerAloneReaches(t *testing.T) {
	t.Parallel()

	uid := uint32(os.Getuid())
	held := heldHome{dir: filepath.Join(t.TempDir(), "home"), uid: uid}

	if _, kept, err := held.confirmed(); err != nil || kept {
		t.Fatalf("nothing kept read back as kept=%v, %v", kept, err)
	}

	if err := held.keep([]byte(`{"kind":"cephfs"}`)); err != nil {
		t.Fatalf("keep: %v", err)
	}

	if _, kept, err := held.confirmed(); err != nil || kept {
		t.Fatalf("a pending document read as confirmed (%v, %v)", kept, err)
	}

	if err := held.confirm(); err != nil {
		t.Fatalf("confirm: %v", err)
	}

	// A REPLACEMENT PENDING LEAVES THE LAST CONFIRMED ONE AS IT IS.
	if err := held.keep([]byte(`{"kind":"nfs"}`)); err != nil {
		t.Fatal(err)
	}

	got, kept, err := held.confirmed()
	if err != nil || !kept || !bytes.Equal(got, []byte(`{"kind":"cephfs"}`)) {
		t.Fatalf("read back %q kept=%v, %v; want the last confirmed document", got, kept, err)
	}

	info, err := os.Stat(held.dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the directory is %v, %v; want 0700", info, err)
	}

	if err := os.Chmod(held.dir, 0o750); err != nil {
		t.Fatal(err)
	}

	if _, _, err := held.confirmed(); err == nil {
		t.Error("a directory its group may enter was read from")
	}

	if err := held.keep([]byte("x")); err == nil {
		t.Error("a document was kept in a directory its group may enter")
	}

	if err := os.Chmod(held.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, _, err := (heldHome{dir: held.dir, uid: uid + 1}).confirmed(); err == nil {
		t.Error("a directory another account owns was read from")
	}

	link := heldHome{dir: filepath.Join(t.TempDir(), "link"), uid: uid}
	if err := os.Symlink(held.dir, link.dir); err != nil {
		t.Fatal(err)
	}

	if _, _, err := link.confirmed(); err == nil {
		t.Error("a link in the directory's place was followed")
	}

	document := filepath.Join(held.dir, heldConfirmed)

	for name, body := range map[string][]byte{"no size": nil, "past its bound": make([]byte, maxHeldHome+1)} {
		if err := os.WriteFile(document, body, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, err := held.confirmed(); err == nil {
			t.Errorf("a document of %s was read as one", name)
		}
	}

	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(elsewhere, []byte(`{"kind":"cephfs"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(document); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, document); err != nil {
		t.Fatal(err)
	}

	if _, _, err := held.confirmed(); err == nil {
		t.Error("a link in the document's place was followed")
	}
}

// kernelLog is a guest's kernel a test scripts, noting what it is asked of the home in
// order, beside the documents its held directory holds when it is asked: nothing is mounted
// on the host running the test.
type kernelLog struct {
	mu    sync.Mutex
	asked []string

	held                                    heldHome
	mountErr, mountedErr, atErr, unmountErr error
	pendingAtMount                          []byte
	mountedHome                             *agentauth.GuestHome
}

func (k *kernelLog) note(act string) {
	k.mu.Lock()
	defer k.mu.Unlock()

	k.asked = append(k.asked, act)
}

func (k *kernelLog) acts() string {
	k.mu.Lock()
	defer k.mu.Unlock()

	return strings.Join(k.asked, ",")
}

func (k *kernelLog) kernel() homeKernel {
	return homeKernel{
		mount: func(home agentauth.GuestHome, _ string, _ agentguest.HomeOwner) error {
			k.note("mount")

			if raw, err := os.ReadFile(filepath.Join(k.held.dir, heldPending)); err == nil {
				k.pendingAtMount = raw
			}

			if k.mountErr == nil {
				k.mountedHome = &home
			}

			return k.mountErr
		},
		mounted: func(home agentauth.GuestHome, _ string) error {
			k.note("mounted")

			if k.mountedErr != nil {
				return k.mountedErr
			}

			if k.mountedHome == nil {
				return agentguest.ErrNoHome
			}

			if k.mountedHome.NFS.FileSystem != home.NFS.FileSystem {
				return errors.New("another home")
			}

			return nil
		},
		at: func(string) error {
			k.note("at")

			if k.atErr != nil {
				return k.atErr
			}

			if k.mountedHome == nil {
				return agentguest.ErrNoHome
			}

			return nil
		},
		unmount: func(string) error {
			k.note("unmount")

			if k.unmountErr == nil {
				k.mountedHome = nil
			}

			return k.unmountErr
		},
	}
}

// nfsHome is an NFS home of file system fs, as a node pushes one.
func nfsHome(t *testing.T, fs string) (agentauth.GuestHome, []byte) {
	t.Helper()

	home := agentauth.GuestHome{Kind: agentauth.HomeKindNFS, NFS: &agentauth.NFSHome{
		Server: netip.MustParseAddr("172.16.0.1"), Port: agentauth.NFSPort, FileSystem: fs,
		AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001,
	}}

	document, err := home.Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}

	return home, document
}

// receiverFixture is a receiver's home handler over a test's own directories and kernel.
type receiverFixture struct {
	held    heldHome
	journal guestcheckout.FileJournal
	lock    homeLock
	k       *kernelLog
	handle  func([]byte) guestsecrets.HomeAnswer
}

func newReceiverFixture(t *testing.T) *receiverFixture {
	t.Helper()

	uid := uint32(os.Getuid())
	barrier := filepath.Join(t.TempDir(), "barrier")
	f := &receiverFixture{
		held:    heldHome{dir: filepath.Join(t.TempDir(), "held"), uid: uid},
		journal: guestcheckout.FileJournal{Dir: barrier, UID: uid},
		lock:    homeLock{dir: barrier, uid: uid},
	}
	f.k = &kernelLog{held: f.held}
	f.handle = mountHome(agentguest.HomeOwner{UID: 1001, GID: 1001}, f.held, f.journal, f.lock, f.k.kernel(),
		slog.New(slog.DiscardHandler))

	return f
}

// THE RECEIVER KEEPS A HOME'S DOCUMENT BEFORE IT MOUNTS IT, AND CONFIRMS IT ONLY ONCE ITS
// MOUNT IS PROVED THAT HOME (#514): a mount that fails, or that is not the home pushed,
// leaves the last confirmed document as it was, for an aborted suspend to mount again from.
func TestTheReceiverConfirmsAHomesDocumentOnlyOnceItsMountIsProved(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	_, first := nfsHome(t, "fs-0123456789abcdef0")

	if got := f.handle(first); got.Outcome != guestsecrets.Mounted {
		t.Fatalf("a home pushed = %+v", got)
	}

	if acts := f.k.acts(); acts != "mount,mounted" {
		t.Errorf("a home pushed asked the kernel %s", acts)
	}

	if !bytes.Equal(f.k.pendingAtMount, first) {
		t.Error("the home was mounted before its document was kept")
	}

	if got, kept, err := f.held.confirmed(); err != nil || !kept || !bytes.Equal(got, first) {
		t.Fatalf("the confirmed document is %d bytes, %v, %v; want the one mounted", len(got), kept, err)
	}

	for name, fail := range map[string]func(){
		"a mount that failed":    func() { f.k.mountErr = errors.New("unreachable") },
		"another home's mount":   func() { f.k.mountedErr = errors.New("another home") },
		"a mount that is not it": func() { f.k.mountedErr = agentguest.ErrNoHome },
	} {
		f.k.mountErr, f.k.mountedErr = nil, nil
		fail()

		_, second := nfsHome(t, "fs-fedcba9876543210f")

		if got := f.handle(second); got.Outcome != guestsecrets.HomeRefused || got.Reason != guestsecrets.HomeReasonMount {
			t.Errorf("%s answered %+v, want refused", name, got)
		}

		if got, _, err := f.held.confirmed(); err != nil || !bytes.Equal(got, first) {
			t.Errorf("%s replaced the confirmed document (%v)", name, err)
		}
	}
}

// THE RECEIVER MOUNTS NOTHING WHILE A SUSPENSION'S BARRIER HOLDS THE GUEST in any phase but
// suspended, where the push before a wake is taken, nor while its journal cannot be read;
// and none beside another operation on the home, whose lock it waits for within its bound.
func TestTheReceiverMountsNothingBesideTheBarrier(t *testing.T) {
	t.Parallel()

	const attempt = "0123456789abcdef0123456789abcdef"

	for phase, mounts := range map[guestcheckout.Phase]bool{
		guestcheckout.PhaseFreezing: false, guestcheckout.PhaseFrozen: false, guestcheckout.PhaseUnmounting: false,
		guestcheckout.PhaseWaking: false, guestcheckout.PhaseSuspended: true,
	} {
		f := newReceiverFixture(t)
		if err := f.journal.Store(guestcheckout.Journal{Phase: phase, Attempt: attempt}); err != nil {
			t.Fatal(err)
		}

		_, document := nfsHome(t, "fs-0123456789abcdef0")

		got := f.handle(document)
		if (got.Outcome == guestsecrets.Mounted) != mounts {
			t.Errorf("a push while the barrier is %s answered %+v", phase, got)
		}

		if !mounts && f.k.acts() != "" {
			t.Errorf("a push while the barrier is %s asked the kernel %s", phase, f.k.acts())
		}
	}

	f := newReceiverFixture(t)
	if err := os.MkdirAll(f.journal.Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(f.journal.Dir, "journal"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, document := nfsHome(t, "fs-0123456789abcdef0")
	if got := f.handle(document); got.Outcome != guestsecrets.HomeRefused || f.k.acts() != "" {
		t.Errorf("a push with an unreadable journal answered %+v, asked %s", got, f.k.acts())
	}

	// HELD BY ANOTHER OPERATION, the lock is waited for, never taken beside it.
	g := newReceiverFixture(t)

	unlock, err := g.lock.take(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	answered := make(chan guestsecrets.HomeAnswer, 1)
	go func() { answered <- g.handle(document) }()

	select {
	case got := <-answered:
		t.Fatalf("a push answered %+v while another operation held the home", got)
	case <-time.After(300 * time.Millisecond):
	}

	if acts := g.k.acts(); acts != "" {
		t.Fatalf("a push asked the kernel %s while another operation held the home", acts)
	}

	unlock()

	if got := <-answered; got.Outcome != guestsecrets.Mounted {
		t.Errorf("a push once the lock was let go answered %+v", got)
	}
}

// THE BARRIER'S HOME IS ONLY EVER THE CONFIRMED DOCUMENT'S: its check refuses a home mounted
// that the document does not name, or one mounted with no document kept; its mount again is
// that document's and proved; and with none kept, a remount and a wake's proof are nothing.
func TestTheBarriersHomeIsTheConfirmedDocuments(t *testing.T) {
	t.Parallel()

	newHome := func(t *testing.T) (barrierHome, *kernelLog) {
		uid := uint32(os.Getuid())
		held := heldHome{dir: filepath.Join(t.TempDir(), "held"), uid: uid}
		k := &kernelLog{held: held}

		return barrierHome{target: "/var/lib/billet/home", owner: agentguest.HomeOwner{UID: 1001, GID: 1001},
			held: held, lock: homeLock{dir: filepath.Join(t.TempDir(), "barrier"), uid: uid},
			kernel: k.kernel()}, k
	}

	ctx := context.Background()

	h, k := newHome(t)

	if err := h.Check(ctx); err != nil {
		t.Errorf("no document and no home: Check = %v", err)
	}

	if err := h.Remount(ctx); err != nil || strings.Contains(k.acts(), "mount,") {
		t.Errorf("no document: Remount = %v, asked %s", err, k.acts())
	}

	if err := h.Mounted(ctx); err != nil {
		t.Errorf("no document: Mounted = %v", err)
	}

	home, document := nfsHome(t, "fs-0123456789abcdef0")
	k.mountedHome = &home

	if err := h.Check(ctx); err == nil {
		t.Error("a home mounted with no document kept passed the check, and could never be mounted back")
	}

	if err := h.held.keep(document); err != nil {
		t.Fatal(err)
	}

	if err := h.held.confirm(); err != nil {
		t.Fatal(err)
	}

	if err := h.Check(ctx); err != nil {
		t.Errorf("the confirmed home mounted: Check = %v", err)
	}

	other, _ := nfsHome(t, "fs-fedcba9876543210f")
	k.mountedHome = &other

	if err := h.Check(ctx); err == nil {
		t.Error("another home mounted passed the check against the confirmed document")
	}

	if err := h.Mounted(ctx); err == nil {
		t.Error("another home mounted was taken for the confirmed one on a wake")
	}

	k.mountedHome = nil
	k.asked = nil

	if err := h.Remount(ctx); err != nil || k.acts() != "mount,mounted" {
		t.Errorf("a remount = %v, asked %s", err, k.acts())
	}

	if k.mountedHome == nil || k.mountedHome.NFS.FileSystem != home.NFS.FileSystem {
		t.Errorf("a remount mounted %+v, not the confirmed document's home", k.mountedHome)
	}
}

package guest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/agentguest"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/guestsecrets"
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

	// THE DIRECTORY'S OWNER ALONE REFUSES THESE, which read no file's.
	if err := (heldHome{dir: held.dir, uid: uid + 1}).keep([]byte("x")); err == nil {
		t.Error("a document was kept in a directory another account owns")
	}

	if _, err := (heldHome{dir: held.dir, uid: uid + 1}).pending(); err == nil {
		t.Error("whether a document is pending was read from a directory another account owns")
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
// order, beside the pending document its held directory holds when a mount is asked: nothing
// is mounted on the host running the test. LIKE THE REAL ONE, its proof of a mounted home
// tells no home from another behind the same gateway: what a mount was made with is the
// receiver's to keep, never the kernel's to say.
type kernelLog struct {
	mu    sync.Mutex
	asked []string
	// elsewhere is a target asked of the kernel that is not the home's: a fixture's cleanup
	// fails the test on it, since the real kernel judges the target it is given.
	elsewhere []string

	held                                    heldHome
	mountErr, mountedErr, atErr, unmountErr error
	// mountLeaves says a mount that failed left a home mounted all the same.
	mountLeaves    bool
	pendingAtMount []byte
	mountedHome    *agentauth.GuestHome
	mountID        uint64
	unmountedID    uint64
	// leftElsewhere is a home's mount left in another namespace, which the global proof finds.
	leftElsewhere bool
	// mountedWait, when set, holds a proof of a mounted home until it is closed.
	mountedWait chan struct{}
	// onMountRefused runs as a fresh mount is refused for a home already there.
	onMountRefused func()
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

// target records a target asked that is not the home's.
func (k *kernelLog) target(target string) {
	if target == agentauth.HomeMount {
		return
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	k.elsewhere = append(k.elsewhere, target)
}

// watch fails t at its end on any target asked that was not the home's.
func (k *kernelLog) watch(t *testing.T) {
	t.Helper()

	t.Cleanup(func() {
		k.mu.Lock()
		defer k.mu.Unlock()

		if len(k.elsewhere) > 0 {
			t.Errorf("the kernel was asked of %v, not the home", k.elsewhere)
		}
	})
}

func (k *kernelLog) clear() {
	k.mu.Lock()
	defer k.mu.Unlock()

	k.asked = nil
}

func (k *kernelLog) kernel() homeKernel {
	mount := func(home agentauth.GuestHome, target string, _ agentguest.HomeOwner) error {
		k.note("mount")
		k.target(target)

		if raw, err := os.ReadFile(filepath.Join(k.held.dir, heldPending)); err == nil {
			k.pendingAtMount = raw
		}

		if k.mountErr == nil || k.mountLeaves {
			k.mountedHome, k.mountID = &home, k.mountID+1
		}

		return k.mountErr
	}

	return homeKernel{
		mount: mount,
		// AS MountNewHome DOES: a home found there is refused, never prepared.
		mountNew: func(home agentauth.GuestHome, target string, owner agentguest.HomeOwner) error {
			if k.mountedHome != nil {
				k.note("mount-refused")

				if k.onMountRefused != nil {
					k.onMountRefused()
				}

				return agentguest.ErrMounted
			}

			return mount(home, target, owner)
		},
		mounted: func(_ agentauth.GuestHome, target string) error {
			k.note("mounted")
			k.target(target)

			if k.mountedWait != nil {
				<-k.mountedWait
			}

			if k.mountedErr != nil {
				return k.mountedErr
			}

			if k.mountedHome == nil {
				return agentguest.ErrNoHome
			}

			return nil
		},
		at: func(target string) error {
			k.target(target)

			k.note("at")

			if k.atErr != nil {
				return k.atErr
			}

			if k.mountedHome == nil {
				return agentguest.ErrNoHome
			}

			return nil
		},
		mountID: func(target string) (uint64, error) {
			k.target(target)

			k.note("id")

			if k.mountedHome == nil {
				return 0, agentguest.ErrNoHome
			}

			return k.mountID, nil
		},
		unmount: func(target string, id uint64) error {
			k.target(target)

			k.note("unmount")
			k.unmountedID = id

			if k.unmountErr == nil {
				k.mountedHome = nil
			}

			return k.unmountErr
		},
		noneLeft: func(target string) error {
			k.target(target)

			k.note("none-left")

			if k.leftElsewhere {
				return errors.New("a home's mount is left in another namespace")
			}

			return nil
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
	f.k.watch(t)
	f.handle = mountHome(t.Context(), agentguest.HomeOwner{UID: 1001, GID: 1001}, f.held, f.journal, f.lock, f.k.kernel(),
		slog.New(slog.DiscardHandler))

	return f
}

// THE RECEIVER KEEPS A HOME'S DOCUMENT BEFORE IT MOUNTS IT, AND CONFIRMS IT ONLY FOR A MOUNT IT
// MADE AND PROVED (#514): a home already mounted is answered mounted only for the very document
// confirmed for it, or the very one pending (its receiver stopped between the two), and
// refused for any other, which leaves the confirmed document as it was; a mount that failed
// leaving nothing drops its pending document, and one that may have left a home keeps it.
func TestTheReceiverConfirmsOnlyADocumentItsOwnMountProved(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	_, first := nfsHome(t, "fs-0123456789abcdef0")
	_, second := nfsHome(t, "fs-fedcba9876543210f")

	if got := f.handle(first); got.Outcome != guestsecrets.Mounted {
		t.Fatalf("a home pushed = %+v", got)
	}

	if acts := f.k.acts(); acts != "at,mount,mounted" {
		t.Errorf("a home pushed asked the kernel %s", acts)
	}

	if !bytes.Equal(f.k.pendingAtMount, first) {
		t.Error("the home was mounted before its document was kept")
	}

	if got, kept, err := f.held.confirmed(); err != nil || !kept || !bytes.Equal(got, first) {
		t.Fatalf("the confirmed document is %d bytes, %v, %v; want the one mounted", len(got), kept, err)
	}

	// PUSHED AGAIN, THE SAME DOCUMENT: prepared again over the mount there (its directories) and
	// proved, never mounted over.
	f.k.clear()

	mountsBefore := f.k.mountID

	if got := f.handle(first); got.Outcome != guestsecrets.Mounted || f.k.acts() != "at,mounted,mount,mounted" ||
		f.k.mountID != mountsBefore+1 {
		t.Errorf("the same home pushed again = %+v, asked %s", got, f.k.acts())
	}

	// A MOUNT THERE NOT PROVED THE DOCUMENT'S HOME IS NEVER PREPARED: nothing of it changes.
	f.k.clear()
	f.k.mountedErr = errors.New("another file system")

	if got := f.handle(first); got.Outcome != guestsecrets.HomeRefused || f.k.acts() != "at,mounted" {
		t.Errorf("the same home pushed again over a mount not proved its = %+v, asked %s", got, f.k.acts())
	}

	f.k.mountedErr = nil

	// ANOTHER DOCUMENT WHILE A HOME IS MOUNTED: refused, the confirmed one as it was.
	if got := f.handle(second); got.Outcome != guestsecrets.HomeRefused {
		t.Errorf("another home pushed while one is mounted = %+v, want refused", got)
	}

	if got, _, err := f.held.confirmed(); err != nil || !bytes.Equal(got, first) {
		t.Errorf("another home pushed replaced the confirmed document (%v)", err)
	}

	// A MOUNT THAT FAILED LEAVING NOTHING DROPS ITS PENDING DOCUMENT.
	g := newReceiverFixture(t)
	g.k.mountErr = errors.New("unreachable")

	if got := g.handle(first); got.Outcome != guestsecrets.HomeRefused {
		t.Fatalf("a mount that failed = %+v", got)
	}

	if pending, err := g.held.pending(); err != nil || pending {
		t.Errorf("a mount that failed leaving nothing kept its pending document (%v, %v)", pending, err)
	}

	// ONE THAT MAY HAVE LEFT A HOME KEEPS IT; its own push asked again confirms it.
	g.k.mountLeaves = true

	if got := g.handle(first); got.Outcome != guestsecrets.HomeRefused {
		t.Fatalf("a mount that failed and left a home = %+v", got)
	}

	if pending, err := g.held.pending(); err != nil || !pending {
		t.Fatalf("a mount that may have left a home dropped its pending document (%v, %v)", pending, err)
	}

	// THE MOUNT NOW SUCCEEDS, so only the document decides: the pending one's home is settled
	// first, and another is refused against it.
	g.k.mountErr, g.k.mountLeaves = nil, false

	if got := g.handle(second); got.Outcome != guestsecrets.HomeRefused {
		t.Errorf("another document while the pending one's home is mounted = %+v, want refused", got)
	}

	if got := g.handle(first); got.Outcome != guestsecrets.Mounted {
		t.Fatalf("the pending document pushed again = %+v", got)
	}

	if got, kept, err := g.held.confirmed(); err != nil || !kept || !bytes.Equal(got, first) {
		t.Errorf("the pending document pushed again was not confirmed (%v, %v)", kept, err)
	}

	// CONFIRMED A, A UNMOUNTED, B MOUNTED BY A RECEIVER THAT STOPPED BEFORE CONFIRMING IT: B's
	// mount is B's, settled before anything else, and a push of A again is refused, never
	// answered mounted against B's home.
	h := newReceiverFixture(t)
	if got := h.handle(first); got.Outcome != guestsecrets.Mounted {
		t.Fatal(got)
	}

	homeB, _ := nfsHome(t, "fs-fedcba9876543210f")
	h.k.mountedHome = &homeB

	if err := h.held.keep(second); err != nil {
		t.Fatal(err)
	}

	if got := h.handle(first); got.Outcome != guestsecrets.HomeRefused {
		t.Errorf("the old document pushed while the pending one's home is mounted = %+v, want refused", got)
	}

	if got, _, err := h.held.confirmed(); err != nil || !bytes.Equal(got, second) {
		t.Errorf("the pending document whose home is mounted was not the one confirmed (%v)", err)
	}
}

// THE RECEIVER MOUNTS NOTHING WHILE A SUSPENSION'S BARRIER HOLDS THE GUEST in any phase but
// suspended, where the push before a wake is taken, and a wake's release, whose home a wake
// asked again proves; nor while its journal cannot be read; and none beside another operation
// on the home, whose lock it waits for within its bound.
func TestTheReceiverMountsNothingBesideTheBarrier(t *testing.T) {
	t.Parallel()

	const attempt = "0123456789abcdef0123456789abcdef"

	type held struct {
		phase           guestcheckout.Phase
		release, homeOp string
	}

	for state, mounts := range map[held]bool{
		{guestcheckout.PhaseFreezing, "", ""}: false, {guestcheckout.PhaseFrozen, "", ""}: false,
		{guestcheckout.PhaseUnmounting, "", ""}: false, {guestcheckout.PhaseSuspended, "", ""}: true,
		{guestcheckout.PhaseWaking, guestcheckout.EndedWoken, ""}:                                true,
		{guestcheckout.PhaseWaking, guestcheckout.EndedWoken, "remount"}:                         false,
		{guestcheckout.PhaseWaking, guestcheckout.EndedUnsuspended, ""}:                          false,
		{guestcheckout.PhaseWaking, guestcheckout.EndedUnsuspended, guestcheckout.HomeOpRemount}: true,
	} {
		phase := state.phase
		f := newReceiverFixture(t)

		held := guestcheckout.Journal{Phase: phase, Attempt: attempt, Release: state.release, HomeOp: state.homeOp}

		if phase == guestcheckout.PhaseUnmounting {
			held.HomeKnown, held.HadHome, held.HomeMount = true, true, 41
		}

		if err := f.journal.Store(held); err != nil {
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

// newTestBarrierHome is a barrier's home over a test's own directories and kernel.
func newTestBarrierHome(t *testing.T) (barrierHome, *kernelLog) {
	t.Helper()

	uid := uint32(os.Getuid())
	held := heldHome{dir: filepath.Join(t.TempDir(), "held"), uid: uid}
	k := &kernelLog{held: held}
	k.watch(t)

	return barrierHome{target: "/var/lib/billet/home", owner: agentguest.HomeOwner{UID: 1001, GID: 1001},
		held: held, lock: homeLock{dir: filepath.Join(t.TempDir(), "barrier"), uid: uid},
		kernel: k.kernel()}, k
}

// confirm keeps and confirms document, as the receiver does once its mount is proved.
func confirm(t *testing.T, held heldHome, document []byte) {
	t.Helper()

	if err := held.keep(document); err != nil {
		t.Fatal(err)
	}

	if err := held.confirm(); err != nil {
		t.Fatal(err)
	}
}

// THE BARRIER'S HOME IS ONLY EVER THE CONFIRMED DOCUMENT'S: its check answers the mount it
// finds, refuses a home mounted with no document confirmed and a document never confirmed;
// its unmount is held to the mount found; its mount again is that document's, proved, and
// none at all with no document; a wake's proof expects the home the guest was suspended with,
// and runs what follows it under the home's lock.
func TestTheBarriersHomeIsTheConfirmedDocuments(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	home, document := nfsHome(t, "fs-0123456789abcdef0")

	h, k := newTestBarrierHome(t)

	if state, err := h.Check(ctx); err != nil || state.Mounted {
		t.Errorf("no document and no home: Check = %+v, %v", state, err)
	}

	if err := h.Remount(ctx); err == nil {
		t.Error("a mount again with no confirmed document was answered done")
	}

	if err := h.Mounted(ctx, false, func() error { return nil }); err != nil {
		t.Errorf("no document, none expected: Mounted = %v", err)
	}

	if err := h.Mounted(ctx, true, func() error { return nil }); err == nil {
		t.Error("a guest suspended with a home and pushed none since was proved mounted")
	}

	k.mountedHome, k.mountID = &home, 41

	if _, err := h.Check(ctx); err == nil {
		t.Error("a home mounted with no document confirmed passed the check, and could never be mounted back")
	}

	confirm(t, h.held, document)

	state, err := h.Check(ctx)
	if err != nil || !state.Mounted || state.Mount != 41 {
		t.Errorf("the confirmed home mounted: Check = %+v, %v", state, err)
	}

	if err := h.Unmount(ctx, state.Mount); err != nil || k.unmountedID != 41 {
		t.Errorf("Unmount = %v, held to mount %d, want 41", err, k.unmountedID)
	}

	if err := h.Unmounted(ctx); err != nil {
		t.Errorf("after the unmount, Unmounted = %v", err)
	}

	k.clear()

	if err := h.Remount(ctx); err != nil || k.acts() != "at,mount,mounted" {
		t.Errorf("a mount again = %v, asked %s", err, k.acts())
	}

	if k.mountedHome == nil || k.mountedHome.NFS.FileSystem != home.NFS.FileSystem {
		t.Errorf("a mount again mounted %+v, not the confirmed document's home", k.mountedHome)
	}

	// A DOCUMENT NEVER CONFIRMED THAT IS NO HOME THIS GUEST MOUNTS cannot be settled, and is
	// could-not-tell to every one of them.
	if err := h.held.keep([]byte(`{"kind":"nfs"}`)); err != nil {
		t.Fatal(err)
	}

	if _, err := h.Check(ctx); err == nil {
		t.Error("a document never confirmed passed the check")
	}

	if err := h.Mounted(ctx, true, func() error { return nil }); err == nil {
		t.Error("a document never confirmed passed a wake's proof")
	}

	if err := h.held.dropPending(); err != nil {
		t.Fatal(err)
	}

	// WHAT FOLLOWS A WAKE'S PROOF RUNS UNDER THE HOME'S LOCK.
	ran := false

	if err := h.Mounted(ctx, true, func() error {
		ran = true

		short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()

		if unlock, err := h.lock.take(short); err == nil {
			unlock()

			return errors.New("the home's lock was free while a wake's proof held it")
		}

		return nil
	}); err != nil || !ran {
		t.Errorf("a wake's proof = %v, ran what follows it: %t", err, ran)
	}
}

// A DOCUMENT LEFT PENDING IS SETTLED BY WHAT IS MOUNTED, before anything reads the home: a home
// at the target is that document's (only the receiver mounts from one, and only where none
// is), prepared again, proved and confirmed; no home there is nothing mounted from it, and it
// is dropped. One whose home cannot be proved stays pending, and refuses.
func TestAPendingHomeDocumentIsSettledByWhatIsMounted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	home, document := nfsHome(t, "fs-0123456789abcdef0")

	h, k := newTestBarrierHome(t)
	if err := h.held.keep(document); err != nil {
		t.Fatal(err)
	}

	k.mountedHome, k.mountID = &home, 41

	state, err := h.Check(ctx)
	if err != nil || !state.Mounted {
		t.Fatalf("a pending document whose home is mounted: Check = %+v, %v", state, err)
	}

	if k.acts() != "at,mounted,mount,mounted,id,mounted" {
		t.Errorf("a pending document whose home is mounted asked %s", k.acts())
	}

	if got, kept, err := h.held.confirmed(); err != nil || !kept || !bytes.Equal(got, document) {
		t.Errorf("a pending document whose home is mounted was not confirmed (%v, %v)", kept, err)
	}

	// NO HOME THERE: dropped, and nothing confirmed is touched.
	h2, k2 := newTestBarrierHome(t)
	if err := h2.held.keep(document); err != nil {
		t.Fatal(err)
	}

	if err := h2.Unmounted(ctx); err != nil {
		t.Errorf("a pending document with no home mounted: Unmounted = %v", err)
	}

	if _, pending, err := h2.held.pendingDocument(); err != nil || pending {
		t.Errorf("a pending document with no home mounted was kept (%v, %v)", pending, err)
	}

	if k2.acts() != "at,at,none-left" {
		t.Errorf("a pending document with no home mounted asked %s", k2.acts())
	}

	// A HOME THAT CANNOT BE PROVED THE PENDING ONE'S: it stays pending, and refuses.
	h3, k3 := newTestBarrierHome(t)
	if err := h3.held.keep(document); err != nil {
		t.Fatal(err)
	}

	k3.mountedHome, k3.mountedErr = &home, errors.New("another file system")

	if err := h3.Mounted(ctx, true, func() error { return nil }); err == nil {
		t.Error("a pending document whose home could not be proved passed a wake's proof")
	}

	if k3.acts() != "at,mounted" {
		t.Errorf("a pending document whose home could not be proved asked %s, want nothing prepared", k3.acts())
	}

	if _, pending, err := h3.held.pendingDocument(); err != nil || !pending {
		t.Errorf("a pending document whose home could not be proved was settled (%v, %v)", pending, err)
	}
}

// A HOME LEFT IN ANOTHER MOUNT NAMESPACE IS A HOME MOUNTED: Unmounted asks the kernel's every
// namespace, never the target alone.
func TestAHomeLeftElsewhereIsNotUnmounted(t *testing.T) {
	t.Parallel()

	h, k := newTestBarrierHome(t)
	k.leftElsewhere = true

	if err := h.Unmounted(t.Context()); err == nil {
		t.Error("a home left in another namespace was answered unmounted")
	}

	if !strings.Contains(k.acts(), "none-left") {
		t.Errorf("Unmounted asked %s, never every namespace", k.acts())
	}
}

// WHAT FOLLOWS A PROOF ITS ASKER GAVE UP ON NEVER RUNS: the proof returns late, and what it
// would have committed is never committed.
func TestAnAbandonedProofCommitsNothing(t *testing.T) {
	t.Parallel()

	home, document := nfsHome(t, "fs-0123456789abcdef0")

	h, k := newTestBarrierHome(t)
	confirm(t, h.held, document)

	k.mountedHome, k.mountID = &home, 41
	k.mountedWait = make(chan struct{})

	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	ran := make(chan struct{}, 1)

	if err := h.Mounted(short, true, func() error {
		ran <- struct{}{}

		return nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a proof that outlived its bound = %v", err)
	}

	close(k.mountedWait)

	// THE LOCK COMES BACK ONCE THE PROOF RETURNS: by then it has decided.
	unlock, err := h.lock.take(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	unlock()

	select {
	case <-ran:
		t.Error("what follows a proof its asker gave up on ran")
	default:
	}
}

// WHAT FOLLOWS A PROOF ITS ASKER STILL WAITED FOR WHEN IT BEGAN IS SEEN THROUGH: its asker is
// answered what it did, never its bound's end, so a write made is never reported unmade.
func TestACommitBegunBeforeTheBoundIsAnswered(t *testing.T) {
	t.Parallel()

	home, document := nfsHome(t, "fs-0123456789abcdef0")

	h, k := newTestBarrierHome(t)
	confirm(t, h.held, document)

	k.mountedHome, k.mountID = &home, 41

	// THE ASKER GIVES UP FROM INSIDE THE COMMIT, so no clock decides which came first.
	short, cancel := context.WithCancel(t.Context())
	defer cancel()

	ran := false

	err := h.Mounted(short, true, func() error {
		cancel()

		// ITS ASKER IS SEEN TO HAVE GIVEN UP before the commit answers.
		<-short.Done()
		time.Sleep(20 * time.Millisecond)

		ran = true

		return nil
	})
	if err != nil || !ran {
		t.Errorf("a commit begun before its bound = %v, ran %t; want its own answer", err, ran)
	}
}

// THE CHECKOUT SERVICE'S BARRIER IS BUILT AS IT RUNS: its journal in the barrier's directory,
// the agent's unit and its supervisor thawed first, the home held to the one lock the
// receiver takes too, and the guest's own kernel asked, each of its calls the one that judges.
func TestTheCheckoutServicesBarrierIsWiredAsItRuns(t *testing.T) {
	t.Parallel()

	owner := agentguest.HomeOwner{UID: 1001, GID: 1001}
	b := newCheckoutBarrier("/var/lib/billet/home", owner, "billet-guest-coding-agent.service")

	if b.Journal != (guestcheckout.FileJournal{Dir: guestcheckout.DefaultBarrierDir}) {
		t.Errorf("the barrier's journal is %+v", b.Journal)
	}

	if b.SetClock == nil || reflect.ValueOf(b.SetClock).Pointer() != reflect.ValueOf(setClock).Pointer() {
		t.Error("the barrier does not set the guest's clock as the guest's own")
	}

	if b.AgentCgroup != "system.slice/billet-guest-coding-agent.service" ||
		!slices.Equal(b.AgentHelpers, []string{"system.slice/billet-guest-agent-supervise.service"}) {
		t.Errorf("the barrier thaws %q and %v first", b.AgentCgroup, b.AgentHelpers)
	}

	h, ok := b.Home.(barrierHome)
	if !ok {
		t.Fatalf("the barrier's home is a %T", b.Home)
	}

	if h.lock != guestHomeLock() || h.lock.dir != guestcheckout.DefaultBarrierDir || h.held.dir != defaultHeldHome ||
		h.target != "/var/lib/billet/home" || h.owner != owner {
		t.Errorf("the barrier's home is %+v", h)
	}

	same := func(a, b any) bool { return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer() }

	for name, ok := range map[string]bool{
		"mount":    same(h.kernel.mount, agentguest.MountHome),
		"mountNew": same(h.kernel.mountNew, agentguest.MountNewHome),
		"mounted":  same(h.kernel.mounted, agentguest.MountedHome),
		"at":       same(h.kernel.at, agentguest.HomeAt),
		"mountID":  same(h.kernel.mountID, agentguest.HomeMountID),
		"unmount":  same(h.kernel.unmount, agentguest.UnmountMount),
		"noneLeft": same(h.kernel.noneLeft, agentguest.NoHomeLeft),
	} {
		if !ok {
			t.Errorf("the barrier's kernel's %s is not the guest's own", name)
		}
	}

	// THE RECEIVER READS THE SAME JOURNAL AND TAKES THE SAME LOCK, as its handlers are built.
	src, err := os.ReadFile("secrets.go")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(src),
		"guestcheckout.FileJournal{Dir: guestcheckout.DefaultBarrierDir}, guestHomeLock(), guestKernel, log)") {
		t.Error("the receiver's home handler is not built over the one lock of the home and the guest's own kernel")
	}
}

// A MOUNT AGAIN OVER A HOME ALREADY THERE PROVES IT THE CONFIRMED ONE'S BEFORE IT PREPARES IT,
// and prepares nothing of one it cannot prove.
func TestAMountAgainOverAHomeThereProvesItFirst(t *testing.T) {
	t.Parallel()

	home, document := nfsHome(t, "fs-0123456789abcdef0")

	h, k := newTestBarrierHome(t)
	confirm(t, h.held, document)

	k.mountedHome, k.mountID = &home, 41

	if err := h.Remount(t.Context()); err != nil || k.acts() != "at,mounted,mount,mounted" {
		t.Errorf("a mount again over the confirmed home = %v, asked %s", err, k.acts())
	}

	k.clear()
	k.mountedErr = errors.New("another home")

	if err := h.Remount(t.Context()); err == nil || k.acts() != "at,mounted" {
		t.Errorf("a mount again over a home not proved the confirmed one = %v, asked %s", err, k.acts())
	}
}

// THE HOME'S LOCK IS NEVER TAKEN FOR AN ASKER THAT GAVE UP: nothing is begun on the home that
// no one waits for, even when the lock is free.
func TestTheHomesLockIsNotTakenForAnAskerThatGaveUp(t *testing.T) {
	t.Parallel()

	lock := homeLock{dir: filepath.Join(t.TempDir(), "barrier"), uid: uint32(os.Getuid())}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ran := false

	op := func() error {
		ran = true

		return nil
	}

	if err := lock.homeOp(ctx, op); err == nil {
		t.Errorf("an operation for an asker that gave up = %v", err)
	}

	// ONCE THE LOCK IS FREE AGAIN, whatever was begun under it has returned.
	unlock, err := lock.take(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	unlock()

	if ran {
		t.Error("an operation for an asker that gave up was begun")
	}
}

// A HOME THAT APPEARS BETWEEN THE RECEIVER'S LOOK AND ITS MOUNT IS REFUSED, never prepared as
// the document's: nothing proved it that home.
func TestTheReceiverPreparesNoHomeThatAppearedUnasked(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	other, _ := nfsHome(t, "fs-fedcba9876543210f")
	_, document := nfsHome(t, "fs-0123456789abcdef0")

	// THE LOOK SAYS NONE, AND THE HOME APPEARS BEFORE THE MOUNT: from then on it is there.
	f.k.atErr, f.k.mountedHome = agentguest.ErrNoHome, &other
	f.k.onMountRefused = func() { f.k.atErr = nil }

	if got := f.handle(document); got.Outcome != guestsecrets.HomeRefused {
		t.Errorf("a push over a home that appeared unasked = %+v", got)
	}

	if acts := f.k.acts(); acts != "at,mount-refused" {
		t.Errorf("a push over a home that appeared unasked asked %s", acts)
	}

	// NOTHING PENDING IS LEFT FOR A SETTLE TO TAKE THE HOME FOR ITS OWN, so the push asked
	// again is refused against the home there, and nothing is confirmed.
	if pending, err := f.held.pending(); err != nil || pending {
		t.Errorf("a push refused for a home already there left its document pending (%v, %v)", pending, err)
	}

	f.k.clear()

	if got := f.handle(document); got.Outcome != guestsecrets.HomeRefused || f.k.acts() != "at" {
		t.Errorf("the push asked again = %+v, asked %s", got, f.k.acts())
	}

	if _, kept, err := f.held.confirmed(); err != nil || kept {
		t.Errorf("a push over a home that appeared unasked confirmed its document (%v, %v)", kept, err)
	}
}

// THE CHECKOUT SERVICE ACTS ON THE HOME THE RECEIVER MOUNTS AND NO OTHER: a --home elsewhere is
// refused before anything is served, and the same home spelt with a trailing slash is the home.
func TestTheCheckoutServiceActsOnTheReceiversHomeAlone(t *testing.T) {
	t.Parallel()

	env := cli.Env{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}, Stdin: strings.NewReader("")}

	err := checkoutServe(t.Context(), env, []string{"--home", "/srv/elsewhere"})
	if err == nil || !strings.Contains(err.Error(), "--home names") {
		t.Errorf("a checkout service over another home = %v, want it refused", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := checkoutServe(ctx, env, []string{"--home", agentauth.HomeMount + "/"}); err != nil &&
		strings.Contains(err.Error(), "--home names") {
		t.Errorf("the receiver's home spelt with a trailing slash was refused: %v", err)
	}
}

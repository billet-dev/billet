package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// rootDiscards counts the discards of theInstance's root disk and the store questions asked
// about it, by name or by record.
func rootDiscards(h *harness) (discards, asked int) {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()

	for _, name := range h.disk.discarded {
		if name == theInstance {
			discards++
		}
	}

	for _, name := range h.disk.rootStoreAsked {
		if name == theInstance {
			asked++
		}
	}

	return discards, asked
}

// A ROOT RECORD SAYS ONLY WHAT IT SAYS (#1494): each kind as written reads back, and anything
// else is unreadable, never a guess.
func TestARootRecordReadsBackOnlyWhatItSays(t *testing.T) {
	t.Parallel()

	for _, record := range []rootRecord{
		{kind: rootNone}, {kind: rootByName}, {kind: rootReleased},
		{kind: rootStore, store: "ceph:aaaa/billet-cache"}, {kind: rootStore, store: "thin"},
	} {
		got, err := parseRootRecord([]byte(record.encode()))
		if err != nil || got != record {
			t.Errorf("%+v read back as %+v, %v", record, got, err)
		}
	}

	for _, raw := range []string{
		"", "\n", "none", "none\nnone\n", "none x\n", "store\n", "store \n", "store a b\n",
		"store -flag\n", "store a\x01b\n", "released\r\n", "discarded\n", "store " + strings.Repeat("a", 513) + "\n",
	} {
		if got, err := parseRootRecord([]byte(raw)); err == nil {
			t.Errorf("%q read as %+v, want it refused", raw, got)
		}
	}
}

// A RESERVATION RECORDS THAT NO ROOT DISK WAS ASKED FOR, so a List that finds it without its
// jail discards nothing and asks no store (#1494).
func TestAReservationRecordsNoRootDisk(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := h.p.reserveLifecycle(t.Context(), theInstance); err != nil {
		t.Fatalf("reserve: %v", err)
	}

	if record, found, err := h.p.rootRecordOf(theInstance); err != nil || !found || record.kind != rootNone {
		t.Fatalf("the reservation's root record = %+v, %t, %v, want none", record, found, err)
	}

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}

	if discards, asked := rootDiscards(h); discards != 0 || asked != 0 {
		t.Fatalf("a reservation that asked for no root disk had it discarded %d times and its store asked %d times",
			discards, asked)
	}

	for _, path := range []string{h.p.lifecycleFile(theInstance), h.p.rootRecordFile(theInstance),
		h.p.reservationFile(theInstance)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("List left %s after reconciling the reservation: %v", path, err)
		}
	}
}

// A LAUNCH RECORDS THE STORE ITS ROOT DISK IS MADE IN BEFORE THE CLONE IS ASKED FOR (#1494),
// where its jail does, in a record that outlives the jail.
func TestALaunchRecordsItsRootStoreBeforeTheClone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"

	var (
		at    rootRecord
		found bool
		err   error
	)

	h.disk.onClone = func() { at, found, err = h.p.rootRecordOf(theInstance) }

	h.launch(t)

	if err != nil || !found || at != (rootRecord{kind: rootStore, store: "ceph:aaaa/billet-cache"}) {
		t.Fatalf("when the clone was asked the root record was %+v, %t, %v, want the disk's store", at, found, err)
	}
}

// AND WHERE THE DISK MOVES IT (#707): a pool that makes the clone in the store records that
// store in the root record too before the clone is asked for.
func TestARootRecordFollowsTheLaunchToWhereItsCloneIsMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore, h.disk.rootStoreNow = "thin", "ceph:bbbb/billet-cache"
	disk := &storeRecordingDisk{fakeDisk: h.disk, store: "ceph:bbbb/billet-cache"}
	disk.jail = func() string {
		record, found, err := h.p.rootRecordOf(theInstance)
		if err != nil || !found {
			return "unread"
		}

		return string(record.kind) + " " + record.store
	}
	h.p.disk = disk

	h.launch(t)

	disk.mu.Lock()
	recordedAt := disk.recordedAt
	disk.mu.Unlock()

	if recordedAt != "store ceph:bbbb/billet-cache" {
		t.Fatalf("when the clone was asked the root record said %q, want the store it is made in", recordedAt)
	}
}

// A JAIL GONE BEFORE ITS LIFECYCLE RECORD LEAVES A CLEANUP THAT DISCARDS ONLY WHERE THE ROOT
// RECORD SAYS (#1494): with the node configured since with another store, a List keeps the
// record and asks nothing of the store it now has, a Destroy refuses, and once the store is
// the one again the disk is discarded there, once, and every record goes.
func TestALifecycleOnlyCleanupDiscardsOnlyWhereItsRootRecordSays(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	if err := h.p.jailFor(theInstance).remove(); err != nil {
		t.Fatalf("remove the jail as a crash after its removal leaves it: %v", err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List failed over a lifecycle record whose store is not this node's: %v", err)
	}

	if discards, _ := rootDiscards(h); discards != 0 {
		t.Fatalf("a List discarded the root disk %d times in a store it was not made in", discards)
	}

	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatalf("a List let go of the lifecycle record whose root disk is in another store: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errRootKept) {
		t.Fatalf("a Destroy of a lease whose root disk is in another store = %v, want it kept", err)
	}

	if discards, _ := rootDiscards(h); discards != 0 {
		t.Fatalf("a Destroy discarded the root disk %d times in a store it was not made in", discards)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:aaaa/billet-cache"
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("a Destroy with the store the disk was made in: %v", err)
	}

	if discards, _ := rootDiscards(h); discards != 1 {
		t.Fatalf("the root disk was discarded %d times, want once, where it was made", discards)
	}

	for _, path := range []string{h.p.lifecycleFile(theInstance), h.p.rootRecordFile(theInstance),
		h.p.reservationFile(theInstance)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the finished cleanup left %s: %v", path, err)
		}
	}
}

// A DESTROY RECORDS ITS ROOT DISK LET GO OF BEFORE ITS JAIL GOES (#1494): one that stops after
// the jail is gone leaves a cleanup that asks no store and discards nothing again, the store
// unreadable meanwhile.
func TestADestroyedRootIsNotAskedAboutOnceItsJailIsGone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	var failed atomic.Bool

	removeCgroup := h.p.removeCgroupFn
	h.p.removeCgroupFn = func(j jail) error {
		if _, err := os.Stat(j.dir()); errors.Is(err, os.ErrNotExist) && failed.CompareAndSwap(false, true) {
			return errors.New("firecracker: remove the cgroup: device or resource busy")
		}

		return removeCgroup(j)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil || !failed.Load() {
		t.Fatalf("the Destroy whose cgroup would not go after its jail = %v, want it failed there", err)
	}

	before, asked := rootDiscards(h)

	h.disk.mu.Lock()
	h.disk.rootStoreErr = errors.New("ceph: read the cluster's fsid: timed out")
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the Destroy after the jail went, its store unreadable: %v", err)
	}

	if discards, now := rootDiscards(h); before != 1 || discards != 1 || now != asked {
		t.Fatalf("the root disk was discarded %d then %d times and its store asked %d then %d times, want once "+
			"and no question after the jail went", before, discards, asked, now)
	}
}

// SO DOES A FAILED LAUNCH'S UNWIND, which discarded its root disk before its jail went.
func TestAnUnwoundLaunchRecordsItsRootReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.refuse = func(bin string, args []string) error {
		if bin == ipBinary && slices.Contains(args, "master") {
			return errors.New("RTNETLINK answers: Operation not permitted")
		}

		return nil
	}

	var failed atomic.Bool

	removeCgroup := h.p.removeCgroupFn
	h.p.removeCgroupFn = func(j jail) error {
		if _, err := os.Stat(j.dir()); errors.Is(err, os.ErrNotExist) && failed.CompareAndSwap(false, true) {
			return errors.New("firecracker: remove the cgroup: device or resource busy")
		}

		return removeCgroup(j)
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !failed.Load() {
		t.Fatalf("the launch whose unwind stopped after its jail = %v, want it failed there", err)
	}

	before, asked := rootDiscards(h)

	h.disk.mu.Lock()
	h.disk.rootStoreErr = errors.New("ceph: read the cluster's fsid: timed out")
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the Destroy after the unwound jail went, its store unreadable: %v", err)
	}

	if discards, now := rootDiscards(h); before != 1 || discards != 1 || now != asked {
		t.Fatalf("the root disk was discarded %d then %d times and its store asked %d then %d times, want once "+
			"and no question after the jail went", before, discards, asked, now)
	}
}

// AND AN UNWIND BEFORE THE CLONE, which asked for none, whatever the root record said by then: a
// launch whose root record named its store and could not be synced asks no store after it.
func TestAnUnwindBeforeTheCloneRecordsItsRootReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"

	roots := filepath.Join(h.p.cfg.ChrootBase, rootRecordDirName)
	jails := filepath.Dir(h.p.jailFor(theInstance).dir())

	var failing atomic.Int32

	syncDir := h.p.syncDir
	h.p.syncDir = func(path string) error {
		// THE RESERVATION'S SYNCS OF THE ROOT RECORD PASS; THE FIRST ONCE THE JAIL EXISTS (ITS
		// FLIP TO THE STORE), AND THE JAIL'S REMOVAL AFTER IT, FAIL: the record named the store,
		// and the jail is gone with the lifecycle record kept.
		if _, err := os.Stat(h.p.jailFor(theInstance).dir()); path == roots && err == nil &&
			failing.CompareAndSwap(0, 1) {
			return errors.New("sync: input/output error")
		}

		if path == jails && failing.Load() == 1 {
			failing.Store(2)

			return errors.New("sync: input/output error")
		}

		return syncDir(path)
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || failing.Load() != 2 {
		t.Fatalf("the launch whose root record and jail could not be synced = %v, want it failed at both", err)
	}

	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatalf("the unwind did not stop with the lifecycle record kept: %v", err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreErr = errors.New("ceph: read the cluster's fsid: timed out")
	cloned := len(h.disk.cloned)
	h.disk.mu.Unlock()

	if cloned != 0 {
		t.Fatalf("a launch refused before its clone cloned %d times", cloned)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the Destroy after the unwound jail went, its store unreadable: %v", err)
	}

	if discards, asked := rootDiscards(h); discards != 0 || asked != 0 {
		t.Fatalf("a root disk never asked for was discarded %d times and its store asked %d times", discards, asked)
	}
}

// A ROOT RECORD OF ANOTHER RESERVATION DESCRIBES NOTHING OF THIS ONE (#1494): a lifecycle record
// made again, as an older binary that knows no root record makes it, is cleaned up by name as
// before, the record left from before not believed.
func TestARootRecordOfAnotherReservationIsNotBelieved(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatal(err)
	}

	// AN OLDER BINARY'S RESERVATION OF THE NAME: its record alone, made anew, and the root
	// record and the link this binary left before it, as if it had never released them.
	if err := os.MkdirAll(h.p.lifecycleDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	old := filepath.Join(t.TempDir(), "old-record")
	if err := os.WriteFile(old, []byte(testDeployment+"\n"+h.p.execName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(h.p.reservationFile(theInstance)), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Link(old, h.p.reservationFile(theInstance)); err != nil {
		t.Fatal(err)
	}

	if err := h.p.replaceFile(filepath.Dir(h.p.rootRecordFile(theInstance)), h.p.rootRecordFile(theInstance),
		rootRecord{kind: rootReleased}.encode(), "root record", theInstance); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(h.p.lifecycleFile(theInstance), []byte(testDeployment+"\n"+h.p.execName+"\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	before, _ := rootDiscards(h)

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}

	if discards, _ := rootDiscards(h); discards != before+1 {
		t.Fatalf("the other reservation's root disk was discarded %d times, want once by name as before", discards-before)
	}
}

// A ROOT RECORD THAT CANNOT BE READ KEEPS THE LEASE FOR A PERSON (#1494): a List passes it by,
// discarding nothing, and a Destroy refuses it.
func TestAnUnreadableRootRecordKeepsTheLease(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	if err := h.p.jailFor(theInstance).remove(); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(h.p.rootRecordFile(theInstance), []byte("store\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List failed over a lifecycle record whose root record cannot be read: %v", err)
	}

	if discards, asked := rootDiscards(h); discards != 0 || asked != 0 {
		t.Fatalf("an unreadable root record had its disk discarded %d times and its store asked %d times",
			discards, asked)
	}

	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatalf("a List let go of the lifecycle record whose root record cannot be read: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errRootUnread) {
		t.Fatalf("a Destroy of a lease whose root record cannot be read = %v, want it refused", err)
	}
}

// A STORE'S ID THE ROOT RECORD COULD NOT READ BACK REFUSES THE LAUNCH BEFORE ITS CLONE.
func TestALaunchWhoseStoreARootRecordCannotNameIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa billet-cache"

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "cannot name") {
		t.Fatalf("a launch whose store holds a space = %v, want it refused naming the root record", err)
	}

	h.disk.mu.Lock()
	cloned := len(h.disk.cloned)
	h.disk.mu.Unlock()

	if cloned != 0 {
		t.Fatalf("a launch whose store the root record cannot name cloned %d times", cloned)
	}
}

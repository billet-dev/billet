package firecracker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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

	// ANY STORE'S ID, a cache pool's name with a space, a byte that is not ASCII or a newline
	// among them, which config.CheckCeph accepts.
	for _, record := range []rootRecord{
		{kind: rootNone}, {kind: rootByName}, {kind: rootReleased},
		{kind: rootStore, store: "ceph:aaaa/billet-cache"}, {kind: rootStore, store: "thin"},
		{kind: rootStore, store: "ceph:aaaa/billet cache"}, {kind: rootStore, store: "ceph:aaaa/cache-é"},
		{kind: rootStore, store: "a\nb"}, {kind: rootStore, store: strings.Repeat("a", maxRootStore)},
	} {
		got, err := parseRootRecord([]byte(record.encode()))
		if err != nil || got != record {
			t.Errorf("%+v read back as %+v, %v", record, got, err)
		}
	}

	for _, raw := range []string{
		"", "\n", "none", "none\nnone\n", "none x\n", "store\n", "store \n", "store a\n", "store \"\"\n",
		"store \"a\" b\n", "store \"\\u0061\"\n", "store \"a\n", "released\r\n", "discarded\n",
		"store " + strconv.Quote(strings.Repeat("a", maxRootStore+1)) + "\n",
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

	// A DISK THAT DISCARDS BY ITS RECORD, so a discard by the root record is told apart from
	// one by name.
	disk := &storeRecordingDisk{fakeDisk: h.disk, store: "ceph:aaaa/billet-cache", jail: func() string { return "" }}
	h.p.disk = disk

	h.launch(t)

	if err := h.stopThenRemoveJail(theInstance); err != nil {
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

	// WHAT WAS NEVER THE STORE'S IS LET GO OF ALL THE SAME: its uid and its tap.
	noClaims(t, h)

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

	disk.mu.Lock()
	recorded := slices.Clone(disk.recordedDiscards)
	disk.mu.Unlock()

	if discards, _ := rootDiscards(h); discards != 1 ||
		!slices.Equal(recorded, []string{theInstance + "@ceph:aaaa/billet-cache"}) {
		t.Fatalf("the root disk was discarded %d times, by record %v, want once, by its record", discards, recorded)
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

	if err := h.stopThenRemoveJail(theInstance); err != nil {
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

	// WHAT WAS NEVER THE STORE'S IS LET GO OF ALL THE SAME: its uid and its tap.
	noClaims(t, h)

	if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errRootUnread) {
		t.Fatalf("a Destroy of a lease whose root record cannot be read = %v, want it refused", err)
	}
}

// A STORE WHOSE NAME HOLDS A SPACE IS RECORDED AND READ BACK, its launch made, as config.CheckCeph
// accepts its pool.
func TestALaunchRecordsAStoreWhoseNameHoldsASpace(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet cache"
	h.launch(t)

	if record, found, err := h.p.rootRecordOf(theInstance); err != nil || !found ||
		record != (rootRecord{kind: rootStore, store: "ceph:aaaa/billet cache"}) {
		t.Fatalf("the root record = %+v, %t, %v, want the store as named", record, found, err)
	}
}

// A STORE'S ID THE ROOT RECORD COULD NOT READ BACK, one longer than it bounds, REFUSES THE
// LAUNCH BEFORE ITS CLONE.
func TestALaunchWhoseStoreARootRecordCannotNameIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = strings.Repeat("a", maxRootStore+1)

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "cannot name") {
		t.Fatalf("a launch whose store's id is longer than a root record holds = %v, want it refused naming "+
			"the root record", err)
	}

	h.disk.mu.Lock()
	cloned := len(h.disk.cloned)
	h.disk.mu.Unlock()

	if cloned != 0 {
		t.Fatalf("a launch whose store the root record cannot name cloned %d times", cloned)
	}
}

// thinRecordDisk answers a thin record as its own without asking anything, as a node's pool
// does (thinroot's RootStoreHolds), and records each discard by its record.
type thinRecordDisk struct {
	*fakeDisk

	mu               sync.Mutex
	recordedDiscards []string
}

func (d *thinRecordDisk) RootStoreHolds(ctx context.Context, name, recorded string) error {
	if recorded == "thin" {
		return nil
	}

	return d.fakeDisk.RootStoreHolds(ctx, name, recorded)
}

// PinRootStore is the pool's judgement, as RootStoreHolds is: its own volumes bind nothing (#2369).
func (d *thinRecordDisk) PinRootStore(ctx context.Context, name, recorded string) (context.Context, error) {
	if recorded == "thin" {
		return ctx, nil
	}

	return d.fakeDisk.PinRootStore(ctx, name, recorded)
}

func (d *thinRecordDisk) DiscardRootRecorded(ctx context.Context, name, recorded string) error {
	d.mu.Lock()
	d.recordedDiscards = append(d.recordedDiscards, name+"@"+recorded)
	d.mu.Unlock()

	return d.DiscardRoot(ctx, name)
}

// THE CASE #1494 WAS OPENED FOR: on a pool node, a thin job's lifecycle record outliving its jail
// is cleaned up on the pool alone, Ceph unreadable meanwhile, and a List neither fails nor asks it.
func TestAThinRootRecordIsCleanedUpWithoutTheStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "thin"
	disk := &thinRecordDisk{fakeDisk: h.disk}
	h.p.disk = disk

	h.launch(t)

	if err := h.stopThenRemoveJail(theInstance); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreErr = errors.New("ceph: read the cluster's fsid: timed out")
	h.disk.mu.Unlock()

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List over a thin job's lifecycle record, Ceph unreadable: %v", err)
	}

	disk.mu.Lock()
	recorded := slices.Clone(disk.recordedDiscards)
	disk.mu.Unlock()

	if _, asked := rootDiscards(h); asked != 0 || !slices.Equal(recorded, []string{theInstance + "@thin"}) {
		t.Fatalf("the thin root disk was discarded by record %v and the store asked %d times, want it discarded on "+
			"the pool and nothing asked", recorded, asked)
	}

	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the cleaned-up lifecycle record is still there: %v", err)
	}
}

// namelessDisk is a root disk that names no store: only RootDisk's own methods.
type namelessDisk struct{ RootDisk }

// A DISK THAT NAMES NO STORE IS RECORDED BYNAME, and its root disk is discarded by name as before.
func TestARootDiskOfADiskThatNamesNoStoreIsDiscardedByName(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.disk = namelessDisk{h.disk}
	h.launch(t)

	if record, found, err := h.p.rootRecordOf(theInstance); err != nil || !found || record.kind != rootByName {
		t.Fatalf("the root record of a disk that names no store = %+v, %t, %v, want byname", record, found, err)
	}

	if err := h.stopThenRemoveJail(theInstance); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}

	if discards, asked := rootDiscards(h); discards != 1 || asked != 0 {
		t.Fatalf("the root disk was discarded %d times and its store asked %d times, want once by name", discards,
			asked)
	}
}

// A LAUNCH THAT UNDOES ITS DISK'S MOVE BEFORE A RETRY UNDOES THE ROOT RECORD'S TOO (#707): when the
// retry is asked the root record names the first store again, as the jail does.
func TestARootRecordFollowsALaunchBackBeforeItRetries(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore, h.disk.rootStoreNow = "thin", "ceph:aaaa/billet-cache"
	h.disk.cloneGone = 1
	h.disk.resolvedAfter = "ubuntu-2404-x64@g2"

	disk := &retryingDisk{fakeDisk: h.disk}
	disk.jail = func() string {
		record, found, err := h.p.rootRecordOf(theInstance)
		if err != nil || !found {
			return "unread"
		}

		return string(record.kind) + " " + record.store
	}
	h.p.disk = disk

	spec := aSpec()
	spec.Image = "ubuntu-2404-x64@verified"
	h.launchSpec(t, spec)

	disk.mu.Lock()
	tries, atRetry := disk.tries, disk.atRetry
	disk.mu.Unlock()

	if tries != 2 || atRetry != "store thin" {
		t.Fatalf("after %d tries the root record said %q at the retry, want the pool again", tries, atRetry)
	}
}

// A RELAUNCH OF A NAME WHOSE ROOT RECORD NAMES ANOTHER STORE IS REFUSED, keeping the record, until
// the store is this node's again, when the earlier disk is discarded there and the launch made.
func TestARelaunchOverARootRecordOfAnotherStoreWaitsForIt(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	if err := h.stopThenRemoveJail(theInstance); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if _, err := h.p.Launch(t.Context(), aSpec()); !errors.Is(err, errRootKept) {
		t.Fatalf("a relaunch over a root record of another store = %v, want it kept", err)
	}

	if discards, _ := rootDiscards(h); discards != 0 {
		t.Fatalf("the relaunch discarded the earlier root disk %d times in a store it was not made in", discards)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = ""
	h.disk.mu.Unlock()

	h.launch(t)

	if discards, _ := rootDiscards(h); discards != 1 {
		t.Fatalf("the earlier root disk was discarded %d times before the relaunch, want once", discards)
	}
}

// A BOUND LINK WITH NO STATE, OR A RESERVATION THAT IS NOT A FILE, IS COULD-NOT-TELL (#1494): billet
// leaves neither, so the lease is kept, never discarded by name.
func TestARootRecordBilletDidNotLeaveIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for name, leave := range map[string]func(h *harness) error{
		"a bound link with no state": func(h *harness) error { return os.Remove(h.p.rootRecordFile(theInstance)) },
		"a reservation that is not a file": func(h *harness) error {
			if err := os.Remove(h.p.reservationFile(theInstance)); err != nil {
				return err
			}

			return os.Mkdir(h.p.reservationFile(theInstance), 0o700)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.rootStore = "ceph:aaaa/billet-cache"
			h.launch(t)

			if err := h.stopThenRemoveJail(theInstance); err != nil {
				t.Fatal(err)
			}

			if err := leave(h); err != nil {
				t.Fatal(err)
			}

			if _, err := h.p.List(t.Context()); err != nil {
				t.Fatalf("List: %v", err)
			}

			if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errRootUnread) {
				t.Fatalf("a Destroy over %s = %v, want could-not-tell", name, err)
			}

			if discards, _ := rootDiscards(h); discards != 0 {
				t.Fatalf("%s had its root disk discarded %d times", name, discards)
			}
		})
	}
}

// A CLAIM THAT CANNOT BE READ BESIDE A KEPT ROOT DISK FAILS THE LIST, as it did before root
// records: the List passes by a record only when its root disk is all that is kept.
func TestAClaimsFailureBesideAKeptRootDiskFailsTheList(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	if err := h.stopThenRemoveJail(theInstance); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	// A CLAIM claimedBy CANNOT READ: a directory where a claim's file would be.
	unreadable := filepath.Join(h.p.claimsDir("taps"), "bt-unreadable")
	if err := os.MkdirAll(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.List(t.Context()); err == nil || errors.Is(err, errRootKept) {
		t.Fatalf("List over a kept root disk and a claim it cannot read = %v, want the claim's failure", err)
	}

	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List over the kept root disk alone: %v", err)
	}
}

// A RESERVATION WHOSE PUBLICATION FAILED KEEPS ITS BOUND none: a lifecycle record a failed
// removal left is one with no root disk, which a cleanup must not discard by name.
func TestAFailedReservationKeepsItsRootRecord(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	wantFailure := errors.New("injected lifecycle directory sync failure")
	h.p.syncDir = func(path string) error {
		if path == h.p.lifecycleDir() {
			return wantFailure
		}

		return syncTestDirectory(path)
	}

	if err := h.p.writeLifecycleOwner(theInstance); !errors.Is(err, wantFailure) {
		t.Fatalf("writeLifecycleOwner = %v, want the sync failure", err)
	}

	raw, err := os.ReadFile(h.p.rootRecordFile(theInstance))
	if err != nil || string(raw) != (rootRecord{kind: rootNone}).encode() {
		t.Fatalf("the failed reservation's root record = %q, %v, want none kept", raw, err)
	}

	// A CRASH THAT UNDOES THE UNFLUSHED REMOVAL brings the lifecycle record back: the same
	// inode, which the reservation still links, so its none is believed and nothing is
	// discarded by name.
	if _, err := os.Lstat(h.p.reservationFile(theInstance)); err != nil {
		t.Fatalf("the failed reservation's link went: %v", err)
	}

	h.p.syncDir = syncTestDirectory

	if err := os.Link(h.p.reservationFile(theInstance), h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatal(err)
	}

	if root, err := h.p.lifecycleRootOf(theInstance); err != nil || !root.skip {
		t.Fatalf("the lifecycle record a crash brought back is cleaned up as %+v, %v, want nothing discarded",
			root, err)
	}
}

// A SWEEP FORGETS NO ROOT RECORD WHILE THE LIFECYCLE RECORDS' DIRECTORY CANNOT BE FLUSHED: the
// absence it judges by could be undone by a crash, which would bring back a lifecycle record
// with nothing bound to it.
func TestASweepForgetsNothingWhileTheLifecycleDirectoryCannotBeFlushed(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	const gone = "billet-gone"

	for _, dir := range []string{h.p.lifecycleDir(), filepath.Dir(h.p.rootRecordFile(gone)),
		filepath.Dir(h.p.reservationFile(gone))} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for _, path := range []string{h.p.rootRecordFile(gone), h.p.reservationFile(gone)} {
		if err := os.WriteFile(path, []byte(rootRecord{kind: rootNone}.encode()), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	h.p.syncDir = func(path string) error {
		if path == h.p.lifecycleDir() {
			return errors.New("sync: input/output error")
		}

		return syncTestDirectory(path)
	}

	h.p.sweepRootRecords()

	for _, path := range []string{h.p.rootRecordFile(gone), h.p.reservationFile(gone)} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("a sweep that could not flush the lifecycle records forgot %s: %v", path, err)
		}
	}

	h.p.syncDir = syncTestDirectory
	h.p.sweepRootRecords()

	for _, path := range []string{h.p.rootRecordFile(gone), h.p.reservationFile(gone)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a sweep that flushed the lifecycle records left %s: %v", path, err)
		}
	}
}

// WHAT A CRASH OR AN OLDER BINARY'S TEARDOWN LEFT OF A ROOT RECORD IS SWEPT BY A LIST: a record
// and a reservation whose lifecycle record is gone, and a staged record never placed; a live
// lease's is kept.
func TestAListSweepsRootRecordsNoLifecycleRecordNames(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	const gone = "billet-gone"

	roots := filepath.Dir(h.p.rootRecordFile(gone))
	staged := filepath.Join(roots, "."+gone+"-123")

	for path, contents := range map[string]string{
		h.p.rootRecordFile(gone):  rootRecord{kind: rootReleased}.encode(),
		h.p.reservationFile(gone): "a lifecycle record since removed\n",
		staged:                    rootRecord{kind: rootNone}.encode(),
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}

	for _, path := range []string{h.p.rootRecordFile(gone), h.p.reservationFile(gone), staged} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("List left %s: %v", path, err)
		}
	}

	if record, found, err := h.p.rootRecordOf(theInstance); err != nil || !found || record.kind != rootStore {
		t.Fatalf("the live lease's root record = %+v, %t, %v, want it kept", record, found, err)
	}
}

// A ROOT DISK KEPT FOR ANOTHER STORE IS FORGOTTEN, AND NOTHING ELSE IS (#1383): with its jail gone and
// the node configured with another store since, its lifecycle record is kept on every List; ForgetRoot
// marks it released, saying the store it was kept for, and the next List finishes the lease's cleanup,
// discarding nothing anywhere. A jail still there, a store this node holds, one that cannot be told,
// another deployment's record, no record, or a name that is no lease, each refuses with the record kept.
func TestARootKeptForAnotherStoreIsForgotten(t *testing.T) {
	t.Parallel()

	kept := func(t *testing.T) *harness {
		t.Helper()

		h := newHarness(t)
		h.disk.rootStore = "ceph:aaaa/billet-cache"
		h.launch(t)

		if err := h.stopThenRemoveJail(theInstance); err != nil {
			t.Fatalf("remove the jail as a crash after its removal leaves it: %v", err)
		}

		h.disk.mu.Lock()
		h.disk.rootStore, h.disk.rootStoreNow = "ceph:bbbb/billet-cache", "ceph:bbbb/billet-cache"
		h.disk.mu.Unlock()

		if _, err := h.p.List(t.Context()); err != nil {
			t.Fatalf("List: %v", err)
		}

		if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
			t.Fatalf("the lease's record was not kept for its store: %v", err)
		}

		return h
	}

	t.Run("forgotten", func(t *testing.T) {
		t.Parallel()

		h := kept(t)

		store, err := h.p.ForgetRoot(t.Context(), theInstance)
		if err != nil || store != "ceph:aaaa/billet-cache" {
			t.Fatalf("ForgetRoot = %q, %v; want the store it was kept for", store, err)
		}

		if _, err := h.p.List(t.Context()); err != nil {
			t.Fatalf("the List after the forget: %v", err)
		}

		for _, path := range []string{h.p.lifecycleFile(theInstance), h.p.rootRecordFile(theInstance),
			h.p.reservationFile(theInstance)} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the finished cleanup left %s: %v", path, err)
			}
		}

		if discards, _ := rootDiscards(h); discards != 0 {
			t.Fatalf("a forgotten root disk was discarded %d times", discards)
		}

		noClaims(t, h)
	})

	refused := func(t *testing.T, h *harness, id string) {
		t.Helper()

		before, readErr := os.ReadFile(h.p.rootRecordFile(theInstance))
		_, linkBefore := os.Lstat(h.p.reservationFile(theInstance))

		if store, err := h.p.ForgetRoot(t.Context(), id); err == nil {
			t.Fatalf("ForgetRoot = %q, nil; want it refused", store)
		}

		after, afterErr := os.ReadFile(h.p.rootRecordFile(theInstance))
		if !bytes.Equal(after, before) || (readErr == nil) != (afterErr == nil) {
			t.Fatalf("a refused forget changed the root record: %q (%v), then %q (%v)", before, readErr, after, afterErr)
		}

		// AND ITS BINDING: a record made bound where it was not turns a discard by name into none.
		if _, linkAfter := os.Lstat(h.p.reservationFile(theInstance)); (linkBefore == nil) != (linkAfter == nil) {
			t.Fatalf("a refused forget changed the root record's binding: %v, then %v", linkBefore, linkAfter)
		}
	}

	// A RECORD THAT KEEPS NO STORE IS NOTHING TO FORGET: one an older binary left unbound, or of a disk that
	// names no store, is discarded by name here, and one of none or released discards nothing already.
	for name, record := range map[string]string{"byname": "byname\n", "none": "none\n", "released": "released\n"} {
		t.Run("a record of "+name, func(t *testing.T) {
			t.Parallel()

			h := kept(t)

			if err := os.WriteFile(h.p.rootRecordFile(theInstance), []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}

			refused(t, h, theInstance)
		})
	}

	t.Run("a record no reservation binds", func(t *testing.T) {
		t.Parallel()

		h := kept(t)

		if err := os.Remove(h.p.reservationFile(theInstance)); err != nil {
			t.Fatal(err)
		}

		refused(t, h, theInstance)
	})

	t.Run("a jail still there", func(t *testing.T) {
		t.Parallel()

		// ITS ROOT IN ANOTHER STORE TOO, so only the jail refuses.
		h := newHarness(t)
		h.disk.rootStore = "ceph:aaaa/billet-cache"
		h.launch(t)

		h.disk.mu.Lock()
		h.disk.rootStore, h.disk.rootStoreNow = "ceph:bbbb/billet-cache", "ceph:bbbb/billet-cache"
		h.disk.mu.Unlock()

		refused(t, h, theInstance)
	})

	// A ROOT A LOCAL DISK HOLDS WHEREVER IT WAS RECORDED, as a pool's volume is (thinroot.RootStore),
	// though the store a clone is made in now is another: the node's to discard, never forgotten.
	t.Run("a root the node's disk holds", func(t *testing.T) {
		t.Parallel()

		h := kept(t)

		h.disk.mu.Lock()
		h.disk.rootStoreLocal = true
		h.disk.mu.Unlock()

		refused(t, h, theInstance)
	})

	t.Run("a store this node holds", func(t *testing.T) {
		t.Parallel()

		h := kept(t)

		h.disk.mu.Lock()
		h.disk.rootStore, h.disk.rootStoreNow = "ceph:aaaa/billet-cache", "ceph:aaaa/billet-cache"
		h.disk.mu.Unlock()

		refused(t, h, theInstance)
	})

	t.Run("a store that cannot be told", func(t *testing.T) {
		t.Parallel()

		h := kept(t)

		h.disk.mu.Lock()
		h.disk.rootStoreErr = errors.New("ceph: the cluster did not answer")
		h.disk.mu.Unlock()

		refused(t, h, theInstance)
	})

	t.Run("another deployment's", func(t *testing.T) {
		t.Parallel()

		h := kept(t)

		stranger, err := New(otherTestDeployment, h.p.cfg, &fakeDisk{device: "/dev/rbd1", rootStore: "ceph:cccc/billet-cache",
			rootStoreNow: "ceph:cccc/billet-cache"})
		if err != nil {
			t.Fatalf("New for the second deployment: %v", err)
		}

		before, err := os.ReadFile(h.p.rootRecordFile(theInstance))
		if err != nil {
			t.Fatal(err)
		}

		if store, err := stranger.ForgetRoot(t.Context(), theInstance); err == nil {
			t.Fatalf("another deployment forgot this one's root disk, kept for %q", store)
		}

		after, err := os.ReadFile(h.p.rootRecordFile(theInstance))
		if err != nil || !bytes.Equal(after, before) {
			t.Fatalf("another deployment changed this one's root record: %q, then %q (%v)", before, after, err)
		}
	})

	t.Run("no lifecycle record", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		refused(t, h, theInstance)
	})

	t.Run("no lease", func(t *testing.T) {
		t.Parallel()

		h := kept(t)
		refused(t, h, "not-a-lease")
	})
}

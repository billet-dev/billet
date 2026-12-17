package firecracker

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"hash/fnv"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/regularfile"
)

func TestClaimMakesTheDeploymentMarkerDurableBeforeReturning(t *testing.T) {
	t.Parallel()

	var synced []string

	var published string

	h := newHarness(t, withDurability(
		func(file *os.File) error {
			synced = append(synced, "file:"+filepath.Base(file.Name()))

			return file.Sync()
		},
		func(path string) error {
			synced = append(synced, durabilityOfDirectory(path, published))

			return syncTestDirectory(path)
		},
	))
	j := h.p.jailFor(theInstance)
	published = j.dir()

	if err := h.p.claim(j); err != nil {
		t.Fatalf("claim: %v", err)
	}

	want := ownerDurabilityOperations(j, claimStaging(t, j, synced))
	if strings.Join(synced, "\n") != strings.Join(want, "\n") {
		t.Fatalf("durability operations = %q, want %q", synced, want)
	}
}

// A CLAIM CUT SHORT BEFORE ITS PUBLICATION BLOCKS NOTHING (#1086): the process dying between a jail's
// staging and its rename leaves no jail named for the lease, only a staging directory, which the next List
// removes and does not refuse over, and the lease's next launch succeeds. Before, a crash between the
// directory and its marker left a jail with no marker, which every List refused until an operator
// removed it.
func TestAClaimCutShortBeforeItsPublicationBlocksNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	j := h.p.jailFor(theInstance)
	died := errors.New("the node process died here")

	h.p.claimStagedHook = func(string) error { return died }

	if err := h.p.claim(j); !errors.Is(err, died) {
		t.Fatalf("claim = %v, want it cut short", err)
	}

	if _, err := os.Lstat(j.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a claim cut short before its publication left the jail's name: %v", err)
	}

	execDir := filepath.Dir(j.dir())

	staged := func() []string {
		entries, err := os.ReadDir(execDir)
		if err != nil {
			t.Fatal(err)
		}

		var names []string

		for _, e := range entries {
			if strings.HasPrefix(e.Name(), claimStagingPrefix) {
				names = append(names, e.Name())
			}
		}

		return names
	}

	if got := staged(); len(got) != 1 {
		t.Fatalf("a claim cut short left %v, want its one staging directory", got)
	}

	h.p.claimStagedHook = nil

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List after a claim cut short: %v", err)
	}

	if got := staged(); len(got) != 0 {
		t.Errorf("List left the staging directories %v", got)
	}

	h.launch(t)

	if owner, err := ownerOf(j); err != nil || owner != h.p.owner {
		t.Errorf("the lease's next launch holds a jail owned by %q (%v)", owner, err)
	}
}

// A JAIL OF THE LEASE'S NAME THAT APPEARS BEFORE THE PUBLICATION IS LEFT AS IT IS (#1086): the rename
// refuses an existing name, even an empty directory a plain rename would replace, the claim answers
// ErrJailExists, and its own staging goes.
func TestAClaimRefusesAJailThatAppearedBeforeItsPublication(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	j := h.p.jailFor(theInstance)

	h.p.claimStagedHook = func(string) error { return os.Mkdir(j.dir(), 0o755) }

	if err := h.p.claim(j); !errors.Is(err, ErrJailExists) {
		t.Fatalf("claim = %v, want ErrJailExists", err)
	}

	left, err := os.ReadDir(j.dir())
	if err != nil || len(left) != 0 {
		t.Errorf("the jail that appeared first was not left as it was, empty: %v (%v)", left, err)
	}

	entries, err := os.ReadDir(filepath.Dir(j.dir()))
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), claimStagingPrefix) {
			t.Errorf("the refused claim left its staging directory %s", e.Name())
		}
	}
}

// A STAGING DIRECTORY HOLDING MORE THAN A CLAIM WRITES IS NOT REMOVED (#1086), and List does not refuse
// over it: it is not a claim's, and nothing of billet's knows what it is.
func TestAStagingDirectoryHoldingMoreThanAClaimIsLeft(t *testing.T) {
	t.Parallel()

	regular := func(name string) func(string) error {
		return func(dir string) error { return os.WriteFile(filepath.Join(dir, name), nil, 0o600) }
	}

	for _, tc := range []struct {
		name    string
		make    func(dir string) error
		removed bool
	}{
		// A CRASH RIGHT AFTER ITS DIRECTORY WAS MADE, before its marker.
		{name: "empty", make: func(string) error { return nil }, removed: true},
		{name: "a marker alone", make: regular("billet-owner"), removed: true},
		{name: "a staged boot alone", make: regular(pendingCgroupFile + ".new"), removed: true},
		{name: "a whole claim", make: func(dir string) error {
			return errors.Join(regular("billet-owner")(dir), regular(pendingCgroupFile)(dir))
		}, removed: true},
		{name: "a chroot", make: func(dir string) error { return os.Mkdir(filepath.Join(dir, "root"), 0o755) }},
		{name: "a directory named as the marker", make: func(dir string) error {
			return os.Mkdir(filepath.Join(dir, "billet-owner"), 0o755)
		}},
		{name: "a link named as the marker", make: func(dir string) error {
			return os.Symlink("/etc/hostname", filepath.Join(dir, "billet-owner"))
		}},
		{name: "another file ending .new", make: regular("rootfs.new")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			j := h.p.jailFor(theInstance)
			staging := filepath.Join(filepath.Dir(j.dir()), claimStagingPrefix+j.id+"-left")

			if err := os.MkdirAll(staging, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := tc.make(staging); err != nil {
				t.Fatal(err)
			}

			if _, err := h.p.List(t.Context()); err != nil {
				t.Fatalf("List beside a staging directory: %v", err)
			}

			_, err := os.Lstat(staging)

			switch {
			case tc.removed && !errors.Is(err, os.ErrNotExist):
				t.Errorf("List left a staging directory a claim left: %v", err)
			case !tc.removed && err != nil:
				t.Errorf("List removed a staging directory holding more than a claim writes: %v", err)
			}
		})
	}
}

// A JAIL WHOSE PUBLICATION COULD NOT BE MADE DURABLE IS TAKEN BACK (#1086): this call published it, so
// there is no previous microVM to keep, and leaving it would refuse the lease's next launch as ErrJailExists.
func TestAJailWhosePublicationCouldNotBeSyncedIsTakenBack(t *testing.T) {
	t.Parallel()

	var published string

	failing := true
	injected := errors.New("injected sync failure after the publication")

	// THE EXEC DIRECTORY'S SYNCS AFTER THE INJECTED ONE: the taken-back jail's removal is made durable.
	var after []string

	h := newHarness(t, withDurability(nil, func(path string) error {
		op := durabilityOfDirectory(path, published)
		if failing && strings.HasPrefix(op, "published:") {
			after = []string{}

			return injected
		}

		if after != nil && failing {
			after = append(after, op)
		}

		return syncTestDirectory(path)
	}))
	j := h.p.jailFor(theInstance)
	published = j.dir()

	if err := h.p.claim(j); !errors.Is(err, injected) {
		t.Fatalf("claim = %v, want the injected sync failure", err)
	}

	if _, err := os.Lstat(j.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a jail whose publication could not be synced was left: %v", err)
	}

	if want := []string{"dir:" + filepath.Dir(j.dir())}; !slices.Equal(after, want) {
		t.Errorf("syncs after the failed one = %q, want the taken-back jail's removal synced: %q", after, want)
	}

	failing = false

	if err := h.p.claim(j); err != nil {
		t.Fatalf("the lease's next claim: %v", err)
	}
}

// A LINK NAMED AS A STAGING DIRECTORY IS NOT ONE (#1086): List neither follows it nor removes it.
func TestAStagingLinkIsLeft(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	j := h.p.jailFor(theInstance)
	target := t.TempDir()
	link := filepath.Join(filepath.Dir(j.dir()), claimStagingPrefix+j.id+"-link")

	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List beside a staging link: %v", err)
	}

	if _, err := os.Lstat(link); err != nil {
		t.Errorf("List removed a link named as a staging directory: %v", err)
	}

	if _, err := os.Stat(target); err != nil {
		t.Errorf("List removed what a staging link points at: %v", err)
	}
}

func TestClaimMakesNewChrootAncestorsDurable(t *testing.T) {
	t.Parallel()

	var synced []string

	var published string

	h := newHarness(t, withDurability(
		func(file *os.File) error {
			synced = append(synced, "file:"+filepath.Base(file.Name()))

			return file.Sync()
		},
		func(path string) error {
			synced = append(synced, durabilityOfDirectory(path, published))

			return syncTestDirectory(path)
		},
	))
	existing := t.TempDir()
	h.p.cfg.ChrootBase = filepath.Join(existing, "site", "jailer")
	j := h.p.jailFor(theInstance)
	published = j.dir()

	if err := h.p.claim(j); err != nil {
		t.Fatalf("claim: %v", err)
	}

	want := ownerDurabilityOperations(j, claimStaging(t, j, synced))
	if strings.Join(synced, "\n") != strings.Join(want, "\n") {
		t.Fatalf("durability operations = %q, want %q", synced, want)
	}
}

func TestClaimSyncsTheBaseWhenTheExecDirectoryAlreadyExists(t *testing.T) {
	t.Parallel()

	var synced []string
	h := newHarness(t, withDurability(
		nil,
		func(path string) error {
			synced = append(synced, "dir:"+path)

			return syncTestDirectory(path)
		},
	))
	j := h.p.jailFor(theInstance)
	if err := os.MkdirAll(filepath.Dir(j.dir()), 0o700); err != nil {
		t.Fatalf("stage an executable directory another process made visible: %v", err)
	}

	if err := h.p.claim(j); err != nil {
		t.Fatalf("claim: %v", err)
	}

	if !slices.Contains(synced, "dir:"+j.base) {
		t.Fatalf("claim treated a visible executable directory as durable: syncs=%q", synced)
	}
}

func TestResourceRecordIsDurableBeforeAllocationContinues(t *testing.T) {
	t.Parallel()

	var synced []string
	h := newHarness(t, withDurability(
		func(file *os.File) error {
			synced = append(synced, "file:"+filepath.Base(file.Name()))

			return file.Sync()
		},
		func(path string) error {
			synced = append(synced, "dir:"+path)

			return syncTestDirectory(path)
		},
	))
	j := h.p.jailFor(theInstance)
	if err := os.MkdirAll(j.dir(), 0o700); err != nil {
		t.Fatalf("make jail: %v", err)
	}

	if err := h.p.writeResources(j, resources{UID: 900001, GID: 900001, Tap: "billet0"}); err != nil {
		t.Fatalf("writeResources: %v", err)
	}

	if len(synced) != 2 || !strings.HasPrefix(synced[0], "file:.resources-") || synced[1] != "dir:"+j.dir() {
		t.Fatalf("durability operations = %q, want the staged file then %s", synced, j.dir())
	}
	if _, err := os.Stat(j.resourceFile()); err != nil {
		t.Fatalf("resource record was not installed before the directory sync returned: %v", err)
	}
}

func TestAFailedOwnerSyncLeavesNoAmbiguousJail(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withDurability(
		func(*os.File) error { return fmt.Errorf("injected owner sync failure") },
		nil,
	))
	j := h.p.jailFor(theInstance)

	if err := h.p.claim(j); err == nil || !strings.Contains(err.Error(), "injected owner sync failure") {
		t.Fatalf("claim error = %v, want the durability failure", err)
	}
	if _, err := os.Stat(j.dir()); !os.IsNotExist(err) {
		t.Fatalf("failed claim left an ownerless jail that blocks inventory: %v", err)
	}

	// AND ITS OWN STAGING GONE WITH IT (#1086), not left for List to sweep.
	entries, err := os.ReadDir(filepath.Dir(j.dir()))
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), claimStagingPrefix) {
			t.Errorf("a claim that failed before its publication left its staging directory %s", e.Name())
		}
	}
}

func TestLaunchAllocatesNothingUntilTheOwnerIsDurable(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withDurability(
		func(file *os.File) error {
			if filepath.Base(file.Name()) == "billet-owner" {
				return fmt.Errorf("injected owner sync failure")
			}

			return file.Sync()
		},
		nil,
	))

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil ||
		!strings.Contains(err.Error(), "injected owner sync failure") {
		t.Fatalf("Launch error = %v, want the owner durability failure", err)
	}
	if got := h.disk.clonedFrom(); got != "" {
		t.Fatalf("Launch cloned %s before its deployment owner was durable", got)
	}
	if got := h.commands(); len(got) != 0 {
		t.Fatalf("Launch changed host resources before its deployment owner was durable: %v", got)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !os.IsNotExist(err) {
		t.Fatalf("failed claim left a lifecycle reservation behind: %v", err)
	}
}

func TestLifecycleCleanupSyncsTheRemovalAfterAPublishFailure(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	wantFailure := fmt.Errorf("injected lifecycle directory sync failure")
	var lifecycleSyncs int
	h.p.syncDir = func(path string) error {
		if path == h.p.lifecycleDir() {
			lifecycleSyncs++
			if lifecycleSyncs == 1 {
				return wantFailure
			}
		}

		return syncTestDirectory(path)
	}

	err := h.p.writeLifecycleOwner(theInstance)
	if err == nil || !strings.Contains(err.Error(), wantFailure.Error()) {
		t.Fatalf("writeLifecycleOwner error = %v, want %v", err, wantFailure)
	}
	if lifecycleSyncs != 2 {
		t.Fatalf("lifecycle directory syncs = %d, want publish failure plus removal sync", lifecycleSyncs)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !os.IsNotExist(err) {
		t.Fatalf("failed lifecycle publication left its record behind: %v", err)
	}
}

func TestLifecycleAuthorityIsCompleteBeforeItsCanonicalNameIsVisible(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	var ownerSyncs, execSyncs int
	h.p.syncFile = func(file *os.File) error {
		if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lifecycle authority became visible before its staged record was complete: %v", err)
		}
		switch filepath.Dir(file.Name()) {
		case h.p.lifecycleDir():
			ownerSyncs++
		case h.p.lifecycleExecDir():
			execSyncs++
		}

		return file.Sync()
	}

	if err := h.p.writeLifecycleOwner(theInstance); err != nil {
		t.Fatalf("writeLifecycleOwner: %v", err)
	}

	owner, err := lifecycleOwnerOf(h.p.lifecycleFile(theInstance))
	if err != nil {
		t.Fatalf("read the published lifecycle authority: %v", err)
	}
	execName, err := lifecycleExecOf(h.p.lifecycleExecFile(theInstance))
	if err != nil {
		t.Fatalf("read the published executable identity: %v", err)
	}
	if owner != testDeployment || execName != h.p.execName {
		t.Fatalf("published lifecycle authority = owner %q, executable %q", owner, execName)
	}
	if ownerSyncs != 1 || execSyncs != 1 {
		t.Fatalf("lifecycle syncs = owner %d, executable %d; want one of each", ownerSyncs, execSyncs)
	}
}

func TestFailedLifecycleRecordSyncPublishesNoAuthority(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	wantFailure := errors.New("injected staged lifecycle sync failure")
	h.p.syncFile = func(file *os.File) error {
		if filepath.Dir(file.Name()) == h.p.lifecycleDir() {
			return wantFailure
		}

		return file.Sync()
	}

	if err := h.p.writeLifecycleOwner(theInstance); !errors.Is(err, wantFailure) {
		t.Fatalf("writeLifecycleOwner error = %v, want %v", err, wantFailure)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed staged sync published lifecycle authority: %v", err)
	}
	if _, err := os.Stat(h.p.lifecycleExecFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed authority publication retained executable metadata: %v", err)
	}
}

func TestLifecycleAuthorityKeepsTheRollbackCompatibleOwnerFormat(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := h.p.writeLifecycleOwner(theInstance); err != nil {
		t.Fatalf("writeLifecycleOwner: %v", err)
	}

	raw, err := os.ReadFile(h.p.lifecycleFile(theInstance))
	if err != nil {
		t.Fatalf("read lifecycle authority: %v", err)
	}
	if got, want := string(raw), testDeployment+"\n"; got != want {
		t.Fatalf("lifecycle authority = %q, want rollback-compatible %q", got, want)
	}
}

func TestLifecycleAuthorityMigratesThePredecessorRecordFormat(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := os.MkdirAll(h.p.lifecycleDir(), 0o700); err != nil {
		t.Fatalf("make lifecycle directory: %v", err)
	}
	if err := os.WriteFile(h.p.lifecycleFile(theInstance),
		[]byte(testDeployment+"\n"+h.p.execName+"\n"), 0o600); err != nil {
		t.Fatalf("stage predecessor lifecycle authority: %v", err)
	}

	authorized, err := h.p.authorizeLifecycle(theInstance, h.p.jailFor(theInstance), true)
	if err != nil {
		t.Fatalf("authorize predecessor lifecycle authority: %v", err)
	}
	if !authorized {
		t.Fatal("the predecessor lifecycle authority did not authorize its own jail")
	}
	if execName, err := lifecycleExecOf(h.p.lifecycleExecFile(theInstance)); err != nil ||
		execName != h.p.execName {
		t.Fatalf("migrated executable = %q, err=%v; want %q", execName, err, h.p.execName)
	}
}

func TestPredecessorAuthorityReplacesAStaleSidecarFromAnInterruptedPublication(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := h.p.writeLifecycleOwner(theInstance); err != nil {
		t.Fatalf("stage interrupted current publication: %v", err)
	}
	if err := os.Remove(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatalf("leave only the stale executable sidecar: %v", err)
	}

	rollbackExec := "firecracker-after-rollback"
	if err := os.WriteFile(h.p.lifecycleFile(theInstance),
		[]byte(testDeployment+"\n"+rollbackExec+"\n"), 0o600); err != nil {
		t.Fatalf("stage the rollback binary's lifecycle authority: %v", err)
	}
	j := jail{base: h.p.cfg.ChrootBase, execName: rollbackExec, id: theInstance}
	authorized, err := h.p.authorizeLifecycle(theInstance, j, true)
	if err != nil {
		t.Fatalf("authorize the rollback relaunch: %v", err)
	}
	if !authorized {
		t.Fatal("the rollback relaunch did not retain teardown authority")
	}
	if execName, err := lifecycleExecOf(h.p.lifecycleExecFile(theInstance)); err != nil ||
		execName != rollbackExec {
		t.Fatalf("recovered executable = %q, err=%v; want %q", execName, err, rollbackExec)
	}
}

func TestLifecycleExecutableNamesCannotBreakTheirRecordBoundary(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := h.p.writeLifecycleRecord(theInstance, "firecracker\nother"); err == nil {
		t.Fatal("a newline-containing executable name was accepted for lifecycle authority")
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an invalid executable name published lifecycle authority: %v", err)
	}
}

func TestProviderRejectsAResolvedBinaryNameThatCannotRoundTrip(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	badName := "firecracker" + string([]byte{'\n'}) + "other"
	badBinary := filepath.Join(filepath.Dir(h.p.execPath), badName)
	if err := forkSafeWriteFile(badBinary, []byte("#!/bin/true\n"), 0o700); err != nil {
		t.Fatalf("write the invalidly named binary: %v", err)
	}
	cfg := h.p.cfg
	cfg.BinaryPath = badBinary

	if _, err := New(testDeployment, cfg, h.disk); err == nil {
		t.Fatal("New accepted a resolved binary name lifecycle recovery cannot round-trip")
	}
}

func TestAbsentLifecycleAuthorityRetriesAFailedReleaseSync(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := h.p.writeLifecycleOwner(theInstance); err != nil {
		t.Fatalf("stage lifecycle authority: %v", err)
	}

	wantFailure := fmt.Errorf("injected lifecycle release sync failure")
	var lifecycleSyncs int
	h.p.syncDir = func(path string) error {
		if path == h.p.lifecycleDir() {
			lifecycleSyncs++
			if lifecycleSyncs == 1 {
				return wantFailure
			}
		}

		return syncTestDirectory(path)
	}

	if err := h.p.releaseLifecycle(theInstance); err == nil ||
		!strings.Contains(err.Error(), wantFailure.Error()) {
		t.Fatalf("releaseLifecycle error = %v, want %v", err, wantFailure)
	}
	authorized, err := h.p.authorizeLifecycle(theInstance, jail{}, false)
	if err != nil {
		t.Fatalf("retry absent lifecycle authority: %v", err)
	}
	if authorized {
		t.Fatal("an absent lifecycle record authorized destruction")
	}
	if lifecycleSyncs != 2 {
		t.Fatalf("lifecycle directory syncs = %d, want failed release plus retry", lifecycleSyncs)
	}
}

func TestLifecycleLockWaitHonorsCancellation(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	unlock, err := h.p.lockLifecycle(t.Context())
	if err != nil {
		t.Fatalf("take the first lifecycle lock: %v", err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if second, err := h.p.lockLifecycle(ctx); err == nil {
		second()
		t.Fatal("a lifecycle lock waiter ignored its canceled context")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lifecycle lock wait error = %v, want context deadline", err)
	}

	if second, err := h.p.lockLease(ctx, theInstance); err == nil {
		second()
		t.Fatal("a lease lock waiter ignored its canceled context while List held the host")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lease lock wait error = %v, want context deadline", err)
	}
}

// LEASES LAUNCH AT ONCE, ONE LEASE AT A TIME, AND A WAITING LIST STOPS NEW ONES.
// A node that launched one microVM at a time started one runner every 30 to 65
// seconds while 230 jobs waited (2026-10-03).
func TestLeaseLocksAdmitOtherLeasesAndYieldToAWaitingList(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// A REFUSAL IS ASSERTED AS A DEADLINE, and only a deadline: any other error
	// would be a failure to look, not a lock that was held.
	refused := func(what string, ctx context.Context, take func(context.Context) (func(), error)) {
		t.Helper()

		unlock, err := take(ctx)
		if err == nil {
			unlock()
			t.Errorf("%s was taken", what)

			return
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s answered %v, want it to wait out its deadline", what, err)
		}
	}
	short := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(t.Context(), 50*time.Millisecond)
	}

	first, err := h.p.lockLease(t.Context(), theInstance)
	if err != nil {
		t.Fatalf("lock the first lease: %v", err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			first()
		}
	}
	defer release()

	// ANOTHER LEASE PROCEEDS, given all the time it could want: an expected
	// success must not depend on the scheduler. The two names are on different
	// stripes, so this is about the host lock rather than a stripe collision.
	other := otherLeaseOnAnotherStripe(t, theInstance)
	second, err := h.p.lockLease(t.Context(), other)
	if err != nil {
		t.Fatalf("a different lease could not proceed beside the first: %v", err)
	}
	second()

	// THE SAME LEASE WAITS.
	ctx, cancel := short()
	refused("a second lock on the same lease", ctx, func(ctx context.Context) (func(), error) {
		return h.p.lockLease(ctx, theInstance)
	})
	cancel()

	// A LIST WAITS FOR THE LEASE, AND WHILE IT WAITS NO NEW LEASE STARTS. The
	// worker owns its unlock and is joined on every way out of the test.
	listCtx, stopList := context.WithCancel(t.Context())
	listed := make(chan error, 1)
	took := make(chan struct{})
	var worker sync.WaitGroup
	worker.Go(func() {
		unlock, err := h.p.lockLifecycle(listCtx)
		if err == nil {
			close(took)
			<-listCtx.Done()
			unlock()
		}
		listed <- err
	})
	defer func() {
		stopList()
		worker.Wait()
	}()

	// QUEUED, NOT MERELY STARTED: the gate refuses a non-blocking acquire exactly
	// while a waiter is ahead of it, so this observes List in the queue rather
	// than guessing at a sleep.
	waitUntil(t, func() bool {
		if h.p.gate().TryAcquire(1) {
			h.p.gate().Release(1)

			return false
		}

		return true
	})

	select {
	case <-took:
		t.Fatal("List took the host while a lease was being launched")
	default:
	}

	ctx, cancel = short()
	refused("a new lease while List was waiting", ctx, func(ctx context.Context) (func(), error) {
		return h.p.lockLease(ctx, other)
	})
	cancel()

	release()

	select {
	case <-took:
	case err := <-listed:
		t.Fatalf("List did not take the host once the lease was released: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("List did not take the host within ten seconds of the lease being released")
	}
}

// AN ORPHAN'S CLEANUP DELETES ONLY A TAP IT STILL HOLDS. With leases launching at
// once, a launch can reap an orphan's tap claim and create its own device under the
// same name between claimedBy's snapshot and the deletion; deleting by the snapshot
// would cut that guest's network.
func TestOrphanCleanupLeavesATapAnotherLeaseHasTaken(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := h.p.claimsDir("taps")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	other := otherLeaseOnAnotherStripe(t, theInstance)
	if err := os.WriteFile(filepath.Join(dir, "bt-0"), []byte(other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bt-1"), []byte(theInstance+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Both are billet's taps, owned by jail uids no lease holds now.
	h.putDevice("bt-0", h.p.cfg.JailUIDMin)
	h.putDevice("bt-1", h.p.cfg.JailUIDMin+1)

	// The snapshot said bt-0 was ours; another lease has since taken it.
	if err := h.p.releaseOrphaned(t.Context(), resources{Tap: "bt-0"}, theInstance); err != nil {
		t.Fatalf("releaseOrphaned: %v", err)
	}
	// And bt-1 is still ours, so it goes.
	if err := h.p.releaseOrphaned(t.Context(), resources{Tap: "bt-1"}, theInstance); err != nil {
		t.Fatalf("releaseOrphaned: %v", err)
	}

	deleted := map[string]bool{}
	h.mu.Lock()
	for _, run := range h.runs {
		if len(run.args) >= 2 && run.args[0] == "link" && run.args[1] == "del" {
			deleted[run.args[len(run.args)-1]] = true
		}
	}
	h.mu.Unlock()

	if deleted["bt-0"] {
		t.Error("an orphan's cleanup deleted bt-0, which another lease had claimed")
	}
	if deleted[""] || deleted["dev"] {
		t.Error("an orphan's cleanup tried to delete a device with no name instead of skipping it")
	}
	if len(deleted) != 1 {
		t.Errorf("an orphan's cleanup deleted %v, want only bt-1", deleted)
	}
	if !deleted["bt-1"] {
		t.Error("an orphan's cleanup left the tap it still held")
	}
	if h.hasDevice("bt-1") || !h.hasDevice("bt-0") {
		t.Errorf("after an orphan's cleanup the host has bt-0 %v and bt-1 %v, want only bt-0",
			h.hasDevice("bt-0"), h.hasDevice("bt-1"))
	}

	raw, err := os.ReadFile(filepath.Join(dir, "bt-0"))
	if err != nil || strings.TrimSpace(string(raw)) != other {
		t.Errorf("the other lease's claim on bt-0 = %q (%v), want it kept", raw, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bt-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the orphan's own claim on bt-1 was not released: %v", err)
	}
}

// waitUntil polls cond for up to ten seconds.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition never held")
		}
		time.Sleep(time.Millisecond)
	}
}

// otherLeaseOnAnotherStripe is a lease name whose lock stripe differs from id's.
func otherLeaseOnAnotherStripe(t *testing.T, id string) string {
	t.Helper()

	stripe := func(name string) uint32 {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(name))

		return hash.Sum32() % leaseLockStripes
	}

	for i := range 1000 {
		candidate := provider.InstanceName(fmt.Sprintf("%032x", i+1))
		if stripe(candidate) != stripe(id) {
			return candidate
		}
	}

	t.Fatal("no lease name on another stripe")

	return ""
}

func TestLifecycleLockRefusesAnAlreadyCanceledContext(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	lock, err := h.p.lockLifecycle(ctx)
	if err == nil {
		lock()
		t.Fatal("the lifecycle lock admitted an already-canceled operation")
	}
	if lock != nil {
		t.Fatal("a canceled lifecycle operation retained the host-wide lock")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lifecycle lock error = %v, want context cancellation", err)
	}
}

func TestCanceledDestroyDoesNotActOnALiveMicroVM(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)
	j := h.p.jailFor(theInstance)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := h.p.Destroy(ctx, theInstance); !errors.Is(err, context.Canceled) {
		t.Fatalf("Destroy error = %v, want context cancellation", err)
	}
	if _, err := os.Stat(j.dir()); err != nil {
		t.Fatalf("canceled Destroy removed the live microVM jail: %v", err)
	}
	if got := h.disk.discards(); len(got) != 0 {
		t.Fatalf("canceled Destroy discarded the live microVM disk: %v", got)
	}
}

func TestListReconcilesALifecycleRecordWhoseJailWasNeverCreated(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := h.p.writeLifecycleOwner(theInstance); err != nil {
		t.Fatalf("stage an interrupted launch reservation: %v", err)
	}

	instances, err := h.p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(instances) != 0 {
		t.Fatalf("List reported a lifecycle-only record as compute: %+v", instances)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !os.IsNotExist(err) {
		t.Fatalf("List left an interrupted launch permanently reserved: %v", err)
	}
	// ITS ROOT RECORD SAYS NO ROOT DISK WAS ASKED FOR (#1494), so none is discarded and no store
	// asked; a record without one is discarded by name (TestListReconcilesTheOwnerOnlyPredecessorCrashState).
	if discards, asked := rootDiscards(h); discards != 0 || asked != 0 {
		t.Fatalf("List discarded the root disk a reservation never asked for %d times and asked its store %d "+
			"times", discards, asked)
	}
}

func TestListReconcilesTheOwnerOnlyPredecessorCrashState(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := os.MkdirAll(h.p.lifecycleDir(), 0o700); err != nil {
		t.Fatalf("make lifecycle directory: %v", err)
	}
	if err := os.WriteFile(h.p.lifecycleFile(theInstance), []byte(testDeployment+"\n"), 0o600); err != nil {
		t.Fatalf("stage the owner-only predecessor record: %v", err)
	}

	instances, err := h.p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(instances) != 0 {
		t.Fatalf("List reported an owner-only crash record as compute: %+v", instances)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("List left the predecessor's interrupted launch reserved: %v", err)
	}
	// NO ROOT RECORD, so the disk is discarded by name, as before root records (#1494).
	if got := h.disk.discards(); len(got) != 1 || got[0] != theInstance {
		t.Fatalf("List did not conservatively reconcile the predecessor's interrupted launch disk: %v", got)
	}
}

func TestOwnerOnlyRecoveryRetainsAuthorityUntilEveryHistoricalCgroupIsGone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := os.MkdirAll(h.p.lifecycleDir(), 0o700); err != nil {
		t.Fatalf("make lifecycle directory: %v", err)
	}
	if err := os.WriteFile(h.p.lifecycleFile(theInstance), []byte(testDeployment+"\n"), 0o600); err != nil {
		t.Fatalf("stage the owner-only predecessor record: %v", err)
	}

	cgroupBase := t.TempDir()
	wantDirs := []string{"firecracker-v1.15.0", "firecracker-v1.16.1"}
	for _, dir := range wantDirs {
		if err := os.Mkdir(filepath.Join(cgroupBase, dir), 0o700); err != nil {
			t.Fatalf("make historical cgroup directory: %v", err)
		}
	}
	mountinfo := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(mountinfo, []byte("47 44 0:30 / "+cgroupBase+" rw - cgroup2 cgroup2 rw\n"), 0o600); err != nil {
		t.Fatalf("write the test mount table: %v", err)
	}
	h.p.procMountInfoPath = mountinfo
	wantFailure := errors.New("legacy cgroup is still occupied")
	var removed []string
	h.p.removeCgroupAtFn = func(root string, j jail) error {
		if root != cgroupBase {
			t.Fatalf("cgroup root = %q, want discovered %q", root, cgroupBase)
		}
		removed = append(removed, j.execName)
		if j.execName == "firecracker-v1.15.0" {
			return wantFailure
		}

		return nil
	}

	if _, err := h.p.List(t.Context()); !errors.Is(err, wantFailure) {
		t.Fatalf("List error = %v, want %v", err, wantFailure)
	}
	if !slices.Equal(removed, wantDirs) {
		t.Fatalf("historical cgroup removals = %v, want %v", removed, wantDirs)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatalf("failed legacy cgroup cleanup retired its retry authority: %v", err)
	}
	if got := h.disk.discards(); len(got) != 0 {
		t.Fatalf("failed legacy cgroup cleanup discarded the root disk: %v", got)
	}

	removed = nil
	h.p.removeCgroupAtFn = func(root string, j jail) error {
		removed = append(removed, j.execName)

		return nil
	}
	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List retry: %v", err)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful legacy cgroup retry retained lifecycle authority: %v", err)
	}
	if !slices.Equal(removed, wantDirs) {
		t.Fatalf("retried cgroup removals = %v, want %v", removed, wantDirs)
	}
}

func TestOwnerOnlyRecoveryPreservesAuthorityWhenTheCgroupHierarchyIsUnverifiable(t *testing.T) {
	t.Parallel()

	// NO CGROUP2 MOUNT, OR ONE OF A SUBTREE (#1392), whose listing would hold none of the
	// executables' directories and so read as nothing left to remove.
	for name, table := range map[string]string{
		"no cgroup2 mount":  "53 48 0:25 / /proc rw - proc proc rw\n",
		"a subtree's mount": "47 44 0:30 /tenant " + t.TempDir() + " rw - cgroup2 cgroup2 rw\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			if err := os.MkdirAll(h.p.lifecycleDir(), 0o700); err != nil {
				t.Fatalf("make lifecycle directory: %v", err)
			}
			if err := os.WriteFile(h.p.lifecycleFile(theInstance), []byte(testDeployment+"\n"), 0o600); err != nil {
				t.Fatalf("stage the owner-only predecessor record: %v", err)
			}
			mountinfo := filepath.Join(t.TempDir(), "mountinfo")
			if err := os.WriteFile(mountinfo, []byte(table), 0o600); err != nil {
				t.Fatalf("write the test mount table: %v", err)
			}
			h.p.procMountInfoPath = mountinfo

			if _, err := h.p.List(t.Context()); err == nil ||
				(name == "a subtree's mount" && !errors.Is(err, errNotTheHierarchy)) {
				t.Fatalf("List = %v without a verifiable cgroup-v2 hierarchy, want refused", err)
			}
			if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
				t.Fatalf("unverifiable cgroup hierarchy retired lifecycle authority: %v", err)
			}
			if got := h.disk.discards(); len(got) != 0 {
				t.Fatalf("unverifiable cgroup hierarchy discarded the root disk: %v", got)
			}
		})
	}
}

func TestAbsentLifecycleSidecarRetriesAFailedReleaseSync(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := os.MkdirAll(h.p.lifecycleExecDir(), 0o700); err != nil {
		t.Fatalf("make lifecycle executable directory: %v", err)
	}
	if err := os.WriteFile(h.p.lifecycleExecFile(theInstance), []byte(h.p.execName+"\n"), 0o600); err != nil {
		t.Fatalf("stage lifecycle executable: %v", err)
	}

	wantFailure := errors.New("injected executable directory sync failure")
	var execSyncs int
	h.p.syncDir = func(path string) error {
		if path == h.p.lifecycleExecDir() {
			execSyncs++
			if execSyncs == 1 {
				return wantFailure
			}
		}

		return syncTestDirectory(path)
	}

	if err := h.p.removeLifecycleExec(theInstance); !errors.Is(err, wantFailure) {
		t.Fatalf("first removal error = %v, want %v", err, wantFailure)
	}
	if err := h.p.removeLifecycleExec(theInstance); err != nil {
		t.Fatalf("retry absent executable removal: %v", err)
	}
	if execSyncs != 2 {
		t.Fatalf("executable directory syncs = %d, want failed removal plus absent retry", execSyncs)
	}
}

func TestListSkipsAnUnreadableLifecycleOnlyRecord(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := os.MkdirAll(h.p.lifecycleDir(), 0o700); err != nil {
		t.Fatalf("make lifecycle directory: %v", err)
	}
	if err := os.WriteFile(h.p.lifecycleFile(theInstance), nil, 0o600); err != nil {
		t.Fatalf("stage an interrupted lifecycle publication: %v", err)
	}
	staged := filepath.Join(h.p.lifecycleDir(), "."+theInstance+"-interrupted")
	if err := os.WriteFile(staged, []byte(testDeployment+"\n"), 0o600); err != nil {
		t.Fatalf("stage the unpublished lifecycle record: %v", err)
	}

	instances, err := h.p.List(t.Context())
	if err != nil {
		t.Fatalf("List let an unreadable lifecycle-only record invalidate jail inventory: %v", err)
	}
	if len(instances) != 0 {
		t.Fatalf("List reported an unreadable lifecycle-only record as compute: %+v", instances)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatalf("List destroyed the unreadable authority it could not attribute: %v", err)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("List destroyed the unpublished record it could not attribute: %v", err)
	}
	if got := h.disk.discards(); len(got) != 0 {
		t.Fatalf("List destroyed resources using unreadable lifecycle authority: %v", got)
	}
}

func TestLifecycleCleanupRetriesTheRecordedCgroupBeforeRetiringAuthority(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	recordedExec := h.p.execName
	if err := h.p.writeLifecycleOwner(theInstance); err != nil {
		t.Fatalf("stage lifecycle authority: %v", err)
	}

	h.p.execName = "firecracker-after-upgrade"
	wantFailure := errors.New("cgroup is still occupied")
	var removed jail
	h.p.removeCgroupFn = func(j jail) error {
		removed = j

		return wantFailure
	}

	if _, err := h.p.List(t.Context()); !errors.Is(err, wantFailure) {
		t.Fatalf("List error = %v, want the cgroup cleanup failure", err)
	}
	if removed.execName != recordedExec {
		t.Fatalf("cgroup cleanup used executable %q, want recorded %q", removed.execName, recordedExec)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatalf("failed cgroup cleanup retired its only retry authority: %v", err)
	}
	if got := h.disk.discards(); len(got) != 0 {
		t.Fatalf("cleanup discarded a disk while its cgroup could still contain a VMM: %v", got)
	}

	h.p.removeCgroupFn = func(j jail) error {
		removed = j

		return nil
	}
	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List retry: %v", err)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful cgroup retry retained lifecycle authority: %v", err)
	}
	if _, err := os.Stat(h.p.lifecycleExecFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful cgroup retry retained executable metadata: %v", err)
	}
}

func TestLaunchAllocatesNothingWhenAnAncestorCannotBeSynced(t *testing.T) {
	t.Parallel()

	var failPath string
	h := newHarness(t, withDurability(nil, func(path string) error {
		if path == failPath {
			return fmt.Errorf("injected ancestor sync failure")
		}

		return syncTestDirectory(path)
	}))
	j := h.p.jailFor(theInstance)
	failPath = j.base

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil ||
		!strings.Contains(err.Error(), "injected ancestor sync failure") {
		t.Fatalf("Launch error = %v, want the ancestor durability failure", err)
	}
	if got := h.disk.clonedFrom(); got != "" {
		t.Fatalf("Launch cloned %s before its directory chain was durable", got)
	}
	if _, err := os.Stat(j.dir()); !os.IsNotExist(err) {
		t.Fatalf("failed claim left an ambiguous jail: %v", err)
	}
}

func TestAJailWithoutADeploymentMarkerCannotBeClaimedOrDestroyed(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	j := h.p.jailFor(theInstance)
	if err := os.MkdirAll(j.root(), 0o700); err != nil {
		t.Fatalf("stage an ownerless jail: %v", err)
	}
	h.writeExitedPID(theInstance)

	if _, found, err := h.p.Find(t.Context(), theInstance); err == nil || found {
		t.Fatalf("Find trusted a jail with no deployment marker: found=%v err=%v", found, err)
	} else if !strings.Contains(err.Error(), "deployment") {
		t.Fatalf("Find returned an unrelated error: %v", err)
	}

	if _, err := h.p.List(t.Context()); err == nil {
		t.Fatal("List returned an authoritative inventory while a jail had no deployment marker")
	} else if !strings.Contains(err.Error(), "deployment") {
		t.Fatalf("List returned an unrelated error: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("Destroy acted on a jail whose deployment ownership was unknown")
	} else if !strings.Contains(err.Error(), "deployment") {
		t.Fatalf("Destroy returned an unrelated error: %v", err)
	}

	if _, err := os.Stat(j.dir()); err != nil {
		t.Errorf("Destroy removed the ownerless jail: %v", err)
	}
	if got := h.disk.discards(); len(got) != 0 {
		t.Errorf("Destroy discarded a disk whose deployment ownership was unknown: %v", got)
	}
	for _, command := range h.commands() {
		if len(command.args) >= 2 && command.args[0] == "link" && command.args[1] == "del" {
			t.Error("Destroy removed networking whose deployment ownership was unknown")
		}
	}
}

func TestDestroyWithoutDeploymentAuthorityDoesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy an unknown microVM: %v", err)
	}
	if got := h.disk.discards(); len(got) != 0 {
		t.Fatalf("Destroy discarded by lease name without deployment authority: %v", got)
	}
}

func TestMalformedOwnerRecordsCannotAuthorizeDestroy(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		" " + testDeployment + "\n",
		testDeployment + " \n",
		testDeployment,
		testDeployment + "\nextra\n",
		strings.ToUpper(testDeployment) + "\n",
		testDeployment[:len(testDeployment)-1] + "\n",
		testDeployment[:len(testDeployment)-1] + "\x00\n",
		testDeployment[:len(testDeployment)-1] + "\xff\n",
	} {
		t.Run(fmt.Sprintf("%q", raw), func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			j := h.p.jailFor(theInstance)
			if err := os.MkdirAll(j.root(), 0o700); err != nil {
				t.Fatalf("stage jail: %v", err)
			}
			if err := os.WriteFile(j.ownerFile(), []byte(raw), 0o600); err != nil {
				t.Fatalf("write malformed owner record: %v", err)
			}
			h.writeExitedPID(theInstance)

			if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
				t.Fatal("Destroy accepted a malformed deployment owner record")
			}
			if got := h.disk.discards(); len(got) != 0 {
				t.Fatalf("Destroy discarded with malformed deployment authority: %v", got)
			}
			if _, err := os.Stat(j.dir()); err != nil {
				t.Fatalf("Destroy removed a jail with malformed deployment authority: %v", err)
			}
		})
	}
}

func syncTestDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}

	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}

	return dir.Close()
}

func ownerDurabilityOperations(j jail, staging string) []string {
	// THE CLAIM BUILT UNDER ITS STAGING NAME (#1086): the owner and its directory, the boot the
	// claim is made in (#1392), then the rename's directory, and the chroot's ancestors.
	operations := []string{
		"file:" + filepath.Base(j.ownerFile()),
		"dir:" + staging,
		"dir:" + filepath.Dir(j.dir()),
		"file:" + pendingCgroupFile + ".new",
		"dir:" + staging,
		// SYNCED ONCE THE JAIL'S NAME EXISTS, so the rename's entry is what is made durable.
		"published:" + filepath.Dir(j.dir()),
	}

	for current := j.base; ; current = filepath.Dir(current) {
		operations = append(operations, "dir:"+current)
		if filepath.Dir(current) == current {
			return operations
		}
	}
}

// durabilityOfDirectory names a directory's sync for a durability log, saying whether the
// jail's published name already existed in it when it was synced.
func durabilityOfDirectory(path, published string) string {
	if published != "" && path == filepath.Dir(published) {
		if _, err := os.Lstat(published); err == nil {
			return "published:" + path
		}
	}

	return "dir:" + path
}

// claimStaging is the staging directory a claim of j synced, read from the durability log, which
// must name one under j's exec directory with the claim's prefix.
func claimStaging(t *testing.T, j jail, synced []string) string {
	t.Helper()

	prefix := "dir:" + filepath.Join(filepath.Dir(j.dir()), claimStagingPrefix+j.id+"-")
	for _, op := range synced {
		if strings.HasPrefix(op, prefix) {
			return strings.TrimPrefix(op, "dir:")
		}
	}

	t.Fatalf("the claim synced no staging directory under %s: %q", prefix, synced)

	return ""
}

// A REMOVAL'S EMPTY REMAINDER IS NO JAIL (#1383): a jail's removal unlinks its owner marker second to
// last and its directory last, so a crash between the two left a directory that named no owner, and
// every List refused the whole host over it. The empty remainder is removed and its lease's lifecycle
// cleanup finishes, by a List or a Destroy; a directory that names no owner and holds anything else
// still stops the List.
func TestARemovalsEmptyRemainderIsNoJail(t *testing.T) {
	t.Parallel()

	remainder := func(t *testing.T) (*harness, jail) {
		t.Helper()

		h := newHarness(t)
		h.launch(t)

		j := h.p.jailFor(theInstance)
		if err := h.stopThenRemoveJail(theInstance); err != nil {
			t.Fatalf("remove the jail: %v", err)
		}

		// THE CRASH BETWEEN THE OWNER MARKER AND THE DIRECTORY.
		if err := os.Mkdir(j.dir(), 0o755); err != nil {
			t.Fatal(err)
		}

		return h, j
	}

	finished := func(t *testing.T, h *harness, j jail) {
		t.Helper()

		if _, err := os.Lstat(j.dir()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the remainder is still there: %v", err)
		}

		if _, err := os.Lstat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the lease's lifecycle cleanup did not finish: %v", err)
		}

		noClaims(t, h)
	}

	t.Run("a List", func(t *testing.T) {
		t.Parallel()

		h, j := remainder(t)

		if _, err := h.p.List(t.Context()); err != nil {
			t.Fatalf("List over a removal's empty remainder: %v", err)
		}

		finished(t, h, j)
	})

	t.Run("a Destroy", func(t *testing.T) {
		t.Parallel()

		h, j := remainder(t)

		if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
			t.Fatalf("Destroy over a removal's empty remainder: %v", err)
		}

		finished(t, h, j)
	})

	t.Run("anything else in it", func(t *testing.T) {
		t.Parallel()

		h, j := remainder(t)

		if err := os.WriteFile(filepath.Join(j.dir(), "stray"), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := h.p.List(t.Context()); err == nil {
			t.Fatal("List passed over a directory that names no owner and holds something")
		}

		if _, err := os.Lstat(filepath.Join(j.dir(), "stray")); err != nil {
			t.Fatalf("what was in it was removed: %v", err)
		}
	})
}

// A JAIL'S REMOVAL NEVER CROSSES A MOUNT BENEATH IT (#1383): RemoveAll descends into a mount, a
// resume's scratch (#514) or a bind mount of the same filesystem among them, and empties it before the
// mountpoint answers EBUSY. The removal walks by descriptor, follows no link, and stops at a directory
// on another mount before anything in it is taken.
func TestAJailsRemovalNeverCrossesAMountBeneathIt(t *testing.T) {
	t.Parallel()

	here := regularfile.Mount{Dev: 1, Known: true, ID: 1}

	// mountsAt answers the mount of each directory removeOnMount opens: another mount for one named
	// mnt, this one for everything else.
	unread := errors.New("statx: permission denied")

	mountsAt := func(f *os.File) (regularfile.Mount, error) {
		switch filepath.Base(f.Name()) {
		case "mnt":
			return regularfile.Mount{Dev: 1, Known: true, ID: 2}, nil
		case "unread":
			return regularfile.Mount{}, unread
		}

		return here, nil
	}

	tree := func(t *testing.T) (string, *os.File) {
		t.Helper()

		base := t.TempDir()
		for _, d := range []string{"root/a/b", "root/mnt"} {
			if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		for _, f := range []string{"root/a/b/file", "root/mnt/precious"} {
			if err := os.WriteFile(filepath.Join(base, f), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		dir, err := os.Open(base)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = dir.Close() })

		return base, dir
	}

	t.Run("a mount beneath it", func(t *testing.T) {
		t.Parallel()

		base, dir := tree(t)

		if err := removeOnMount(dir, here, "root", mountsAt); !errors.Is(err, errAcrossMount) {
			t.Fatalf("removeOnMount = %v, want it stopped at the mount", err)
		}

		if _, err := os.Stat(filepath.Join(base, "root", "mnt", "precious")); err != nil {
			t.Fatalf("what was on the mount beneath the jail was taken: %v", err)
		}
	})

	// A MOUNT THAT CANNOT BE READ IS NO PROOF THE DIRECTORY IS THE JAIL'S: nothing in it is taken.
	t.Run("a mount that cannot be read", func(t *testing.T) {
		t.Parallel()

		base, dir := tree(t)

		if err := os.Rename(filepath.Join(base, "root", "mnt"), filepath.Join(base, "root", "unread")); err != nil {
			t.Fatal(err)
		}

		if err := removeOnMount(dir, here, "root", mountsAt); !errors.Is(err, unread) {
			t.Fatalf("removeOnMount = %v, want it stopped where the mount could not be read", err)
		}

		if _, err := os.Stat(filepath.Join(base, "root", "unread", "precious")); err != nil {
			t.Fatalf("what was beneath a mount that could not be read was taken: %v", err)
		}
	})

	t.Run("no mount beneath it", func(t *testing.T) {
		t.Parallel()

		base, dir := tree(t)

		if err := os.RemoveAll(filepath.Join(base, "root", "mnt")); err != nil {
			t.Fatal(err)
		}

		if err := removeOnMount(dir, here, "root", mountsAt); err != nil {
			t.Fatalf("removeOnMount: %v", err)
		}

		if _, err := os.Lstat(filepath.Join(base, "root")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the chroot is still there: %v", err)
		}
	})

	t.Run("a link beneath it", func(t *testing.T) {
		t.Parallel()

		base, dir := tree(t)
		outside := t.TempDir()

		if err := os.WriteFile(filepath.Join(outside, "kept"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.RemoveAll(filepath.Join(base, "root", "mnt")); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(outside, filepath.Join(base, "root", "a", "out")); err != nil {
			t.Fatal(err)
		}

		if err := removeOnMount(dir, here, "root", mountsAt); err != nil {
			t.Fatalf("removeOnMount: %v", err)
		}

		if _, err := os.Stat(filepath.Join(outside, "kept")); err != nil {
			t.Fatalf("the removal followed a link out of the jail: %v", err)
		}
	})
}

// A JAIL'S REMOVAL USES THE REMOVAL THAT NEVER CROSSES A MOUNT (#1383), read from its source, since a
// real mount beneath a jail needs root: jail.remove calls removeOnMount, for the chroot and each entry
// beside it, and never os.RemoveAll.
func TestAJailsRemovalUsesTheRemovalThatNeverCrossesAMount(t *testing.T) {
	t.Parallel()

	parsed, err := parser.ParseFile(token.NewFileSet(), "jail.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var body *ast.BlockStmt

	for _, d := range parsed.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == "remove" && f.Recv != nil && f.Body != nil {
			body = f.Body
		}
	}

	if body == nil {
		t.Fatal("jail.remove is not in jail.go")
	}

	onMount, removeAll := 0, 0

	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if fun.Name == "removeOnMount" {
				onMount++
			}
		case *ast.SelectorExpr:
			if x, ok := fun.X.(*ast.Ident); ok && x.Name == "os" && fun.Sel.Name == "RemoveAll" {
				removeAll++
			}
		}

		return true
	})

	if onMount < 2 || removeAll != 0 {
		t.Fatalf("jail.remove calls removeOnMount %d times and os.RemoveAll %d times; want the chroot and the "+
			"entries beside it removed on its mount alone, and never by RemoveAll", onMount, removeAll)
	}
}

// A REMAINDER HIDES NO JAIL OF ITS LEASE IN ANOTHER EXEC DIRECTORY (#1383): a List still reports the
// live one and runs no lifecycle cleanup of its lease, and a Destroy, once the remainder is gone, finds
// the live one and destroys it, rather than finish a teardown of a jail that is still there.
func TestARemainderHidesNoJailOfItsLeaseElsewhere(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*harness, jail, string) {
		t.Helper()

		h := newHarness(t)
		h.launch(t)

		live := h.p.jailFor(theInstance)

		// AN EXEC DIRECTORY SORTED FIRST, holding only a removal's remainder of the same lease.
		remainder := filepath.Join(h.p.cfg.ChrootBase, "aa-firecracker", theInstance)
		if err := os.MkdirAll(remainder, 0o755); err != nil {
			t.Fatal(err)
		}

		return h, live, remainder
	}

	t.Run("a List", func(t *testing.T) {
		t.Parallel()

		h, _, remainder := setup(t)

		instances, err := h.p.List(t.Context())
		if err != nil {
			t.Fatalf("List: %v", err)
		}

		if !slices.ContainsFunc(instances, func(i *Instance) bool { return i.ID == theInstance }) {
			t.Fatalf("List = %v, want the live jail reported", instances)
		}

		if _, err := os.Lstat(h.p.lifecycleFile(theInstance)); err != nil {
			t.Fatalf("a live jail's lease had its lifecycle cleanup run: %v", err)
		}

		if _, err := os.Lstat(remainder); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the remainder is still there: %v", err)
		}
	})

	t.Run("a Destroy", func(t *testing.T) {
		t.Parallel()

		h, live, remainder := setup(t)

		if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
			t.Fatalf("Destroy: %v", err)
		}

		if _, err := os.Lstat(live.dir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the live jail behind the remainder was not destroyed: %v", err)
		}

		if _, err := os.Lstat(remainder); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the remainder is still there: %v", err)
		}
	})
}

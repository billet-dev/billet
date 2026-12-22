package alloc

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// storageCreate asks for a workspace named name of owner (login and GitHub id) from g.
func storageCreate(t *testing.T, a *Allocator, g workspace.Golden, name, owner string, ownerID int64) (
	workspace.Workspace, error,
) {
	t.Helper()

	ws, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
		Owner: owner, Organisation: "acme", OwnerID: ownerID, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: name, GoldenID: g.ID, CreatedBy: "test",
	})

	return ws, err
}

// readDisk records g's disk as a find read it at 8 GiB, and answers g so.
func readDisk(t *testing.T, a *Allocator, g workspace.Golden) workspace.Golden {
	t.Helper()

	if err := a.RecordGoldenDiskBytes(t.Context(), g.ID, int64(8*config.GiB)); err != nil {
		t.Fatalf("RecordGoldenDiskBytes: %v", err)
	}

	g.DiskBytes = int64(8 * config.GiB)

	return g
}

// openWorkspaces is how many workspaces the ledger holds open.
func openWorkspaces(t *testing.T, a *Allocator) int {
	t.Helper()

	open, err := a.OpenWorkspaces(t.Context())
	if err != nil {
		t.Fatalf("OpenWorkspaces: %v", err)
	}

	return len(open)
}

// refusedForStorage fails t unless err refuses a workspace for storage, saying want, and nothing was
// recorded beside the open workspaces before.
// limitedWorkspaceAllocator is newWorkspaceAllocator under limits, its host registered again at the wire
// a golden is built on under a storage limit (RootBytesGoldenWireVersion); it answers that epoch.
func limitedWorkspaceAllocator(t *testing.T, limits StorageLimits) (*Allocator, int64) {
	t.Helper()

	a, _ := newWorkspaceAllocator(t, WithStorageLimits(limits))

	return a, registerRootReader(t, a)
}

// registerRootReader registers the workspace host again at RootBytesGoldenWireVersion.
func registerRootReader(t *testing.T, a *Allocator) int64 {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = RootBytesGoldenWireVersion, RootBytesGoldenWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return epoch
}

func refusedForStorage(t *testing.T, a *Allocator, err error, want string, before int) {
	t.Helper()

	if !errors.Is(err, ErrStorageCap) || !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), want) {
		t.Fatalf("answered %v, want a storage refusal saying %q", err, want)
	}

	if got := openWorkspaces(t, a); got != before {
		t.Fatalf("a refused create recorded something: %d open workspaces, want %d", got, before)
	}
}

// WITH NO STORAGE LIMIT NOTHING IS REFUSED FOR STORAGE (#516), a node that says no checkout size
// included: absent is no bound.
func TestNoStorageLimitRefusesNothing(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	for _, name := range []string{"one", "two"} {
		if _, err := storageCreate(t, a, g, name, "octocat", 583231); err != nil {
			t.Fatalf("with no storage limit a create answered %v", err)
		}
	}
}

// UNDER A STORAGE LIMIT A WORKSPACE WHOSE NODE SAID NO CHECKOUT SIZE IS REFUSED (#516): its own
// charge cannot be told, and nothing is recorded.
func TestAStorageLimitRefusesAWorkspaceWhoseChargeCannotBeTold(t *testing.T) {
	t.Parallel()

	a, epoch := limitedWorkspaceAllocator(t, StorageLimits{Deployment: int64(1 * config.TiB)})
	g := readDisk(t, a, publishedGolden(t, a, epoch))

	_, err := storageCreate(t, a, g, "unsized", "octocat", 583231)
	refusedForStorage(t, a, err, "did not say the size it creates a workspace's checkout at", 0)
}

// A DEPLOYMENT'S STORAGE LIMIT ADMITS A CREATE ONLY WHILE WHAT EVERY OPEN WORKSPACE'S DISKS ARE
// CHARGED, ITS CHECKOUT'S RESERVATION OR READ AND ITS GOLDEN'S DISK, LEAVES ROOM FOR IT (#516): 40 read
// and 8 of root, then 32 reserved and 8, fit 96; a third 40 does not, and is refused recording nothing,
// whoever's it is.
func TestADeploymentsStorageLimitAdmitsOnlyWhatFits(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := limitedWorkspaceAllocator(t, StorageLimits{Deployment: int64(96 * config.GiB)})
	g := readDisk(t, a, publishedGolden(t, a, epoch))

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	first, c := createWorkspace(t, a, g, "first")

	// THE FIRST IS READ AT 40 GiB, which its charge is from then on, not its reservation.
	launching, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if _, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, launching, int64(40*config.GiB)); err != nil {
		t.Fatalf("MarkComputeRunningWithCheckout: %v", err)
	}

	if _, err := storageCreate(t, a, g, "second", "hubot", 99); err != nil {
		t.Fatalf("a create within the limit (48 GiB charged, 40 more, 96 allowed) answered %v", err)
	}

	_, err = storageCreate(t, a, g, "third", "octocat", 583231)
	refusedForStorage(t, a, err, "server.workspaces.max_storage", 2)

	if _, err := a.Workspace(ctx, first.ID); err != nil {
		t.Fatalf("the first workspace: %v", err)
	}
}

// A STORAGE LIMIT IS NEVER HELD TO WHILE A CHARGE IT SUMS CANNOT BE TOLD (#516): a create is refused,
// and the refusal names the workspace of unknown charge so an operator can resume it.
func TestAStorageLimitRefusesWhileAChargeItSumsCannotBeTold(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := readDisk(t, a, publishedGolden(t, a, epoch))

	// MADE BEFORE ANY LIMIT, on a node that said no size: its charge cannot be told.
	unknown, _ := createWorkspace(t, a, g, "unknown")

	a.storage = StorageLimits{Deployment: int64(1 * config.TiB)}

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	_, err := storageCreate(t, a, g, "next", "octocat", 583231)
	refusedForStorage(t, a, err, unknown.ID+" (unknown, octocat's, creating)", 1)
}

// ONE OWNER'S STORAGE LIMIT SUMS THAT OWNER'S OPEN WORKSPACES ALONE (#516), by GitHub's id: their
// next create past it is refused, and another owner's is admitted.
func TestAnOwnersStorageLimitSumsThatOwnersWorkspacesAlone(t *testing.T) {
	t.Parallel()

	a, epoch := limitedWorkspaceAllocator(t, StorageLimits{PerOwner: int64(80 * config.GiB)})
	g := readDisk(t, a, publishedGolden(t, a, epoch))

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	for _, name := range []string{"one", "two"} {
		if _, err := storageCreate(t, a, g, name, "octocat", 583231); err != nil {
			t.Fatalf("octocat's create %s within their limit answered %v", name, err)
		}
	}

	_, err := storageCreate(t, a, g, "three", "octocat", 583231)
	refusedForStorage(t, a, err, "octocat's open workspaces' disks", 2)

	if _, err := storageCreate(t, a, g, "theirs", "hubot", 99); err != nil {
		t.Fatalf("another owner's create answered %v", err)
	}
}

// A RESERVATION IS HELD TO THE NODE ITS START IS HANDED TO (#516): one that says more raises it, one
// that says none makes it a size the ledger cannot tell, and a size read is never touched.
func TestAReservationIsHeldToTheNodeItsStartIsHandedTo(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	for _, tc := range []struct {
		name         string
		nowSays      int64
		registeredAs string
		wantReserved int64
	}{
		{"its node now says more", int64(48 * config.GiB), wsHolder, int64(48 * config.GiB)},
		{"its node now says less", int64(16 * config.GiB), wsHolder, int64(32 * config.GiB)},
		{"its node now says none", 0, wsHolder, 0},
		// ANOTHER PROCESS REGISTERED SINCE: what it says is nothing of what the one handed the start creates.
		{"another process registered since", int64(48 * config.GiB), "incarnation-two", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, epoch := newWorkspaceAllocator(t)
			g := publishedGolden(t, a, epoch)

			sizedWorkspaceHost(t, a, int64(32*config.GiB))

			ws, c := createWorkspace(t, a, g, "rechecked")

			sizedWorkspaceHostAs(t, a, tc.nowSays, tc.registeredAs)

			if _, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder); err != nil {
				t.Fatalf("MarkComputeLaunching: %v", err)
			}

			if got := wsOf(t, a, ws.ID); got.ReservedVolumeBytes != tc.wantReserved || got.VolumeBytes != 0 {
				t.Errorf("handed to a node saying %d, the workspace is reserved %d and read %d; want %d reserved",
					tc.nowSays, got.ReservedVolumeBytes, got.VolumeBytes, tc.wantReserved)
			}
		})
	}
}

// A START ASKED AGAIN OF THE SAME PROCESS HOLDS ITS RESERVATION TO IT TOO (#516): one launching since
// before reservations were held to their node is held at its next ask.
func TestAStartAskedAgainHoldsItsReservationToItsNode(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	ws, c := createWorkspace(t, a, g, "asked-again")

	launching, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	sizedWorkspaceHost(t, a, int64(64*config.GiB))

	if _, err := a.MarkComputeLaunching(ctx, c.ID, launching, wsHolder); err != nil {
		t.Fatalf("MarkComputeLaunching asked again: %v", err)
	}

	if got := wsOf(t, a, ws.ID).ReservedVolumeBytes; got != int64(64*config.GiB) {
		t.Errorf("a start asked again of a process now saying 64 GiB is reserved %d, want %d", got, 64*config.GiB)
	}
}

// A MEASURED CHARGE, NOT ITS RESERVATION, IS WHAT A LIMIT SUMS (#516): a workspace reserved 32 GiB and
// read at 40, with 8 of root, leaves an 80 GiB limit no room for a second 32 and 8, which 32 and 32
// with their roots would have fitted.
func TestALimitSumsAMeasuredChargeOverItsReservation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := limitedWorkspaceAllocator(t, StorageLimits{Deployment: int64(80 * config.GiB)})
	g := readDisk(t, a, publishedGolden(t, a, epoch))

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	first, c := createWorkspace(t, a, g, "first")

	launching, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if _, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, launching, int64(40*config.GiB)); err != nil {
		t.Fatalf("MarkComputeRunningWithCheckout: %v", err)
	}

	// ITS CHARGE IS ITS CHECKOUT AS READ AND ITS GOLDEN'S DISK, each once.
	if charges, err := a.WorkspaceStorageCharges(ctx); err != nil || charges.Charged != int64(48*config.GiB) ||
		charges.Unknown != 0 {
		t.Fatalf("the workspaces are charged %+v (%v), want 48 GiB and nothing unknown", charges, err)
	}

	_, err = storageCreate(t, a, g, "second", "hubot", 99)
	refusedForStorage(t, a, err, "server.workspaces.max_storage", 1)

	if got := wsOf(t, a, first.ID); got.VolumeBytes != int64(40*config.GiB) ||
		got.State != workspace.StateCreating {
		t.Errorf("a refusal touched the workspace it summed: %d read, %s", got.VolumeBytes, got.State)
	}
}

// A START HANDED TO A PROCESS THAT NAMES NONE PROVES NOTHING OF WHO CREATES ITS CHECKOUT (#516): its
// reservation is a size the ledger cannot tell, however its node's registration matches.
func TestAnUnnamedProcessHoldsNoReservation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	ws, c := createWorkspace(t, a, g, "unnamed")

	sizedWorkspaceHostAs(t, a, int64(48*config.GiB), "")

	if _, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, ""); err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if got := wsOf(t, a, ws.ID).ReservedVolumeBytes; got != 0 {
		t.Errorf("a start handed to an unnamed process is reserved %d, want a size the ledger cannot tell", got)
	}
}

// THE ALLOCATOR HOLDS ITS STORAGE LIMITS TO CONFIG'S RULE (#516): a negative one, or one owner's past
// everyone's, is refused where it is built, never taken as no bound.
func TestTheAllocatorRefusesStorageLimitsConfigWould(t *testing.T) {
	t.Parallel()

	for _, limits := range []StorageLimits{
		{Deployment: -1},
		{PerOwner: -1},
		{Deployment: int64(64 * config.GiB), PerOwner: int64(128 * config.GiB)},
	} {
		if _, err := New(openTestLedger(t), Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil,
			WithStorageLimits(limits)); err == nil || !strings.Contains(err.Error(), "max_storage") {
			t.Errorf("an allocator holding %+v was built (%v)", limits, err)
		}
	}
}

// UNDER A STORAGE LIMIT A WORKSPACE OF A GOLDEN WHOSE DISK NO FIND HAS READ IS REFUSED (#516): one
// published before the limit was set, whose root's charge cannot be told; the refusal names the golden,
// and once read, it is admitted.
func TestAStorageLimitRefusesAWorkspaceOfAGoldenNotRead(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	a.storage = StorageLimits{Deployment: int64(1 * config.TiB)}

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	_, err := storageCreate(t, a, g, "unread", "octocat", 583231)
	refusedForStorage(t, a, err, "golden "+g.ID+"'s disk has not been read", 0)

	readDisk(t, a, g)

	if _, err := storageCreate(t, a, g, "read", "octocat", 583231); err != nil {
		t.Fatalf("a create of a golden whose disk was read answered %v", err)
	}
}

// A WORKSPACE OF A GOLDEN WHOSE DISK NO FIND HAS READ IS A CHARGE THE LEDGER CANNOT TELL (#516): it is
// named as such, its golden with it, and refuses what a limit would sum it into.
func TestAWorkspaceOfAGoldenNotReadIsNamedUnknown(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	other := readDisk(t, a, publishedGolden(t, a, epoch))

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	// MADE BEFORE ANY LIMIT: its checkout is reserved, its root is not read.
	ws, _ := createWorkspace(t, a, g, "rootless")

	charges, err := a.WorkspaceStorageCharges(t.Context())
	if err != nil {
		t.Fatalf("WorkspaceStorageCharges: %v", err)
	}

	if charges.Unknown != 1 || len(charges.Named) != 1 || !charges.Named[0].RootUnknown ||
		charges.Named[0].Golden != g.ID || charges.Charged != int64(32*config.GiB) {
		t.Fatalf("the sums are %+v; want 32 GiB charged and the workspace named unknown for its golden %s", charges,
			g.ID)
	}

	if got := charges.Named[0].String(); !strings.Contains(got, ws.ID) ||
		!strings.Contains(got, "golden "+g.ID+"'s disk not read") {
		t.Errorf("the workspace is named %q", got)
	}

	if !slices.Contains(charges.UnreadGoldens, g.ID) {
		t.Errorf("the golden whose disk is not read is not named: %v", charges.UnreadGoldens)
	}

	// UNDER A LIMIT IT REFUSES A CREATE FROM ANOTHER GOLDEN, READ, until it is read itself.
	a.storage = StorageLimits{Deployment: int64(config.TiB)}

	_, err = storageCreate(t, a, other, "second", "hubot", 99)
	refusedForStorage(t, a, err, ws.ID, 1)

	readDisk(t, a, g)

	if charges, err = a.WorkspaceStorageCharges(t.Context()); err != nil || charges.Unknown != 0 ||
		charges.Charged != int64(40*config.GiB) || slices.Contains(charges.UnreadGoldens, g.ID) {
		t.Errorf("once its golden's disk is read the sums are %+v (%v), want 40 GiB and nothing unknown", charges, err)
	}

	if _, err := storageCreate(t, a, other, "second", "hubot", 99); err != nil {
		t.Errorf("once every disk is read a create that fits was refused: %v", err)
	}
}

// A FIND'S READ OF A GOLDEN'S DISK IS RECORDED AS ONE (#516), without moving the golden, and a size that
// is no size is refused.
func TestAGoldensDiskIsRecordedAsReadAndNoSizeIsRefused(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	for _, size := range []int64{0, -1} {
		if err := a.RecordGoldenDiskBytes(t.Context(), g.ID, size); err == nil {
			t.Errorf("a golden's disk read at %d was recorded", size)
		}
	}

	if err := a.RecordGoldenDiskBytes(t.Context(), g.ID, int64(10*config.GiB)); err != nil {
		t.Fatalf("RecordGoldenDiskBytes: %v", err)
	}

	got, err := a.Golden(t.Context(), g.ID)
	if err != nil || got.DiskBytes != int64(10*config.GiB) || got.State != g.State {
		t.Errorf("the golden is %+v (%v), want its disk at 10 GiB and its state %s", got, err, g.State)
	}

	// A SMALLER READ NEVER LOWERS IT: a golden's disk never changes, so it is no truer; a larger one
	// raises it.
	for _, tc := range []struct{ read, want int64 }{
		{int64(4 * config.GiB), int64(10 * config.GiB)},
		{int64(12 * config.GiB), int64(12 * config.GiB)},
	} {
		if err := a.RecordGoldenDiskBytes(t.Context(), g.ID, tc.read); err != nil {
			t.Fatalf("RecordGoldenDiskBytes(%d): %v", tc.read, err)
		}

		if got, err := a.Golden(t.Context(), g.ID); err != nil || got.DiskBytes != tc.want {
			t.Errorf("a read at %d left the golden's disk at %d (%v), want %d", tc.read, got.DiskBytes, err, tc.want)
		}
	}
}

// UNDER A STORAGE LIMIT A GOLDEN A WORKSPACE IS CREATED FROM IS BUILT ONLY WHERE ITS CAPTURE SAYS ITS DISK
// (#516): a host below the wire would publish a golden every create from which the limit refuses, and a
// rebuild would retire the measured golden it replaced for it. A browser golden is no workspace's, and
// with no limit nothing waits.
func TestUnderAStorageLimitAGoldenIsBuiltOnlyWhereItsDiskIsRead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repo := GoldenBuildRequest{Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"}

	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))

	// JUST BELOW THE WIRE, as a host of the version before it is.
	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = RootBytesGoldenWireVersion-1, RootBytesGoldenWireVersion-1
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore

	if _, err := a.RegisterNode(ctx, reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if _, _, err := a.RequestGoldenBuild(ctx, repo); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a repository's build under a limit on a host just below the wire: %v, want ErrNoCapacity", err)
	}

	registerRootReader(t, a)

	if _, _, err := a.RequestGoldenBuild(ctx, repo); err != nil {
		t.Fatalf("a repository's build under a limit on a host at the wire: %v", err)
	}

	unlimited, _ := newWorkspaceAllocator(t)
	if _, _, err := unlimited.RequestGoldenBuild(ctx, repo); err != nil {
		t.Errorf("a repository's build with no limit on a host below the wire: %v", err)
	}
}

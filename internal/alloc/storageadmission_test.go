package alloc

import (
	"errors"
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

	a, epoch := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(1 * config.TiB)}))
	g := publishedGolden(t, a, epoch)

	_, err := storageCreate(t, a, g, "unsized", "octocat", 583231)
	refusedForStorage(t, a, err, "did not say the size it creates a workspace's checkout at", 0)
}

// A DEPLOYMENT'S STORAGE LIMIT ADMITS A CREATE ONLY WHILE WHAT EVERY OPEN WORKSPACE'S CHECKOUT IS
// CHARGED, ITS RESERVATION AND ITS READ ALIKE, LEAVES ROOM FOR IT (#516), and one past it is refused
// recording nothing, whoever's it is.
func TestADeploymentsStorageLimitAdmitsOnlyWhatFits(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(80 * config.GiB)}))
	g := publishedGolden(t, a, epoch)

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
		t.Fatalf("a create within the limit (40 GiB read, 32 reserved, 80 allowed) answered %v", err)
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
	g := publishedGolden(t, a, epoch)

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

	a, epoch := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{PerOwner: int64(64 * config.GiB)}))
	g := publishedGolden(t, a, epoch)

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	for _, name := range []string{"one", "two"} {
		if _, err := storageCreate(t, a, g, name, "octocat", 583231); err != nil {
			t.Fatalf("octocat's create %s within their limit answered %v", name, err)
		}
	}

	_, err := storageCreate(t, a, g, "three", "octocat", 583231)
	refusedForStorage(t, a, err, "octocat's open workspaces' checkouts", 2)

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
// read at 40 leaves a 64 GiB limit no room for a second 32, which 32 and 32 would have fitted.
func TestALimitSumsAMeasuredChargeOverItsReservation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(64 * config.GiB)}))
	g := publishedGolden(t, a, epoch)

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	first, c := createWorkspace(t, a, g, "first")

	launching, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if _, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, launching, int64(40*config.GiB)); err != nil {
		t.Fatalf("MarkComputeRunningWithCheckout: %v", err)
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

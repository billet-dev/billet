package workspacectl

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
)

// recordingCopier is a GoldenCopier that records each host and golden it was asked to put a copy on,
// failing for the hosts fail names.
type recordingCopier struct {
	mu    sync.Mutex
	asked [][2]string
	fail  map[string]bool
}

func (c *recordingCopier) EnsureGolden(_ context.Context, node string, g workspace.Golden) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.asked = append(c.asked, [2]string{node, g.ID})

	if c.fail[node] {
		return false, errors.New("the host did not answer")
	}

	return true, nil
}

func (c *recordingCopier) copies() [][2]string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.asked)
}

// runnerHarness is a ledger with one Firecracker host that builds goldens, a tier that starts from a
// snapshot, its loop, and one clock for both.
type runnerHarness struct {
	a      *alloc.Allocator
	tier   config.Tier
	copier *recordingCopier
	r      *RunnerGoldens

	mu  sync.Mutex
	now time.Time
}

func newRunnerHarness(t *testing.T) *runnerHarness {
	t.Helper()

	h := &runnerHarness{now: time.Now(), copier: &recordingCopier{fail: map[string]bool{}}}

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	h.tier = config.Tier{Label: "small", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 4 * config.GiB, Image: "ubuntu-2404-x64", Start: config.StartSnapshot}

	if h.a, err = alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, []config.Tier{h.tier},
		alloc.WithClock(h.clock)); err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	if _, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: netHost, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: alloc.WorkspaceWireVersion, WireVersion: alloc.WorkspaceWireVersion, RunsWorkspaces: true,
		BuildsGoldens: true, GoldenStore: netStore,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	cold := h.tier
	cold.Label, cold.Start = "cold", config.StartCold

	if h.r, err = NewRunnerGoldens(h.a, []config.Tier{h.tier, cold}, h.copier, nil,
		WithRunnerGoldenClock(h.clock)); err != nil || h.r == nil {
		t.Fatalf("NewRunnerGoldens = %v, %v", h.r, err)
	}

	return h
}

func (h *runnerHarness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.now
}

func (h *runnerHarness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.now = h.now.Add(d)
}

func (h *runnerHarness) pass(t *testing.T) {
	t.Helper()

	if err := h.r.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}
}

// runners is every runner golden the ledger records, newest first.
func (h *runnerHarness) runners(t *testing.T) []workspace.Golden {
	t.Helper()

	all, err := h.a.Goldens(t.Context(), true, 100)
	if err != nil {
		t.Fatal(err)
	}

	return slices.DeleteFunc(all, func(g workspace.Golden) bool { return g.Kind != workspace.GoldenRunner })
}

// carry takes a golden's build through every step the controller takes, published when publish,
// failed otherwise.
func (h *runnerHarness) carry(t *testing.T, id string, publish bool) {
	t.Helper()

	ctx := t.Context()

	if !publish {
		if err := h.a.FailGolden(ctx, id, workspace.GoldenBuilding, "its guest refused at its hold"); err != nil {
			t.Fatalf("FailGolden: %v", err)
		}

		return
	}

	g, err := h.a.Golden(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	b, err := h.a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	next, err := h.a.MarkComputeLaunching(ctx, b.ID, b.Epoch, netHolder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(ctx, b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(ctx, b.ID, next, netHolder, netDeployment, workspace.GoldenEvidence{
			Deployment: netDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: netFingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(ctx, b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(ctx, g.ID)
	}

	if err != nil {
		t.Fatalf("publish the runner golden: %v", err)
	}
}

// A TIER THAT STARTS FROM A SNAPSHOT IS GIVEN ITS GOLDEN (#939): asked once while it builds, copied to
// the host its tier runs on once published, and a tier that starts cold given none.
func TestATierThatForksIsGivenItsGolden(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	h.pass(t)

	runners := h.runners(t)
	if len(runners) != 1 || runners[0].Scope != "runner:small" || runners[0].State != workspace.GoldenBuilding ||
		runners[0].Image != "ubuntu-2404-x64" || runners[0].VCPU != 2 || runners[0].Memory != 4*config.GiB {
		t.Fatalf("the ledger holds %+v, want one golden of tier small building", runners)
	}

	// WHILE IT BUILDS, ASKED NO MORE, and copied nowhere.
	h.pass(t)

	if got := h.runners(t); len(got) != 1 {
		t.Fatalf("a pass while the golden builds asked another: %+v", got)
	}

	if c := h.copier.copies(); len(c) != 0 {
		t.Fatalf("a golden still building was copied: %v", c)
	}

	h.carry(t, runners[0].ID, true)
	h.pass(t)

	if c := h.copier.copies(); !slices.Equal(c, [][2]string{{netHost, runners[0].ID}}) {
		t.Errorf("the published golden was copied %v, want to %s alone", c, netHost)
	}

	if got := h.runners(t); len(got) != 1 {
		t.Errorf("a pass with the golden published asked another: %+v", got)
	}
}

// A NEWER GOLDEN OF THE TIER RETIRES THE ONE IT REPLACED (#939): the tier's image changing asks one of
// the new image, the old one is kept while it builds, and retired once it is published.
func TestATiersNewGoldenRetiresTheOneItReplaced(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	h.pass(t)
	old := h.runners(t)[0]
	h.carry(t, old.ID, true)

	// THE TIER'S IMAGE MOVES ON, later: the ledger orders goldens by when they were asked.
	h.advance(time.Minute)
	h.r.tiers[0].Image = "ubuntu-2404-x64@g2"

	h.pass(t)

	runners := h.runners(t)
	if len(runners) != 2 || runners[0].Image != "ubuntu-2404-x64@g2" || runners[0].State != workspace.GoldenBuilding {
		t.Fatalf("the ledger holds %+v, want a golden of the new image building beside the old", runners)
	}

	if g, _ := h.a.Golden(t.Context(), old.ID); g.State != workspace.GoldenPublished {
		t.Fatalf("the old golden is %s while its replacement builds, want published", g.State)
	}

	h.carry(t, runners[0].ID, true)
	h.pass(t)

	if g, _ := h.a.Golden(t.Context(), old.ID); g.State != workspace.GoldenRetired {
		t.Errorf("the old golden is %s once its replacement is published, want retired", g.State)
	}
}

// A GOLDEN THAT FAILED TO BUILD IS ASKED AGAIN ONLY ONCE ITS WAIT HAS PASSED (#939), so a build that
// cannot succeed never loops against the tier's capacity.
func TestAFailedRunnerGoldenWaitsBeforeItIsAskedAgain(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	h.pass(t)
	h.carry(t, h.runners(t)[0].ID, false)

	h.advance(time.Minute)
	h.pass(t)
	h.advance(runnerRetryAfter - time.Minute)
	h.pass(t)

	if got := h.runners(t); len(got) != 1 {
		t.Fatalf("a failed golden was asked again within its wait: %+v", got)
	}

	h.advance(2 * time.Minute)
	h.pass(t)

	if got := h.runners(t); len(got) != 2 || got[0].State != workspace.GoldenBuilding {
		t.Fatalf("a failed golden was not asked again once its wait passed: %+v", got)
	}
}

// NO ROOM FOR THE BUILD WAITS TOO, said, and the pass that met it is no failure.
func TestARunnerGoldenWithNoRoomWaits(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	// THE TIER PINNED TO ANOTHER HOST: none it could run on has room for its golden's build.
	h.r.tiers[0].Node = "elsewhere"

	h.pass(t)

	if got := h.runners(t); len(got) != 0 {
		t.Fatalf("a golden with no room was recorded: %+v", got)
	}

	if !h.clock().Before(h.r.waitUntil["small"]) {
		t.Errorf("a golden with no room is not waiting: until %v", h.r.waitUntil["small"])
	}
}

// NO TIER THAT FORKS, NO LOOP.
func TestNoTierThatForksHasNoRunnerGoldens(t *testing.T) {
	t.Parallel()

	r, err := NewRunnerGoldens(nil, []config.Tier{{Label: "cold"}}, nil, nil)
	if err != nil || r != nil {
		t.Errorf("NewRunnerGoldens with no forking tier = %v, %v, want none", r, err)
	}
}

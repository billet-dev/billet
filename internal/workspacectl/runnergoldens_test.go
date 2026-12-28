package workspacectl

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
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

// copies is every host asked a copy since the last copies, in order, and forgets them.
func (c *recordingCopier) copies() [][2]string {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := c.asked
	c.asked = nil

	return out
}

// The hosts a runner harness registers: the one that builds goldens, another the tier runs on in the
// same store that builds none, one in another store, and a Docker host no Firecracker tier runs on.
const (
	runnerPeer      = "fc-2"
	runnerElsewhere = "fc-3"
	runnerDocker    = "dk-1"
)

// runnerHarness is a ledger with the hosts above, the tiers small and other that start from a
// snapshot and cold that does not, the loop over them, and one clock for both.
type runnerHarness struct {
	db     *state.DB
	a      *alloc.Allocator
	copier *recordingCopier
	r      *RunnerGoldens
	stale  *StaleRunnerGoldens
	// epochs are each host's registration's, which a fingerprint is recorded under.
	epochs map[string]int64
	// cold are the hosts register registers as starting every runner cold (#2498).
	cold map[string]bool

	mu  sync.Mutex
	now time.Time
}

// runnerTier is a 2 vCPU Firecracker tier of the image the harness's hosts boot.
func runnerTier(label string, start config.TierStart) config.Tier {
	return config.Tier{Label: label, Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 4 * config.GiB, Image: "ubuntu-2404-x64", Start: start}
}

func defaultRunnerTiers() []config.Tier {
	return []config.Tier{runnerTier("small", config.StartSnapshot), runnerTier("other", config.StartSnapshot),
		runnerTier("cold", config.StartCold)}
}

func newRunnerHarness(t *testing.T) *runnerHarness {
	t.Helper()

	h := &runnerHarness{now: time.Now(), copier: &recordingCopier{fail: map[string]bool{}},
		epochs: map[string]int64{}, stale: NewStaleRunnerGoldens()}

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	h.db = db
	h.reconfigure(t, defaultRunnerTiers()...)

	regs := []alloc.NodeRegistration{
		{Name: netHost, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
			RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: netStore},
		{Name: runnerPeer, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
			RunsWorkspaces: true, GoldenStore: netStore},
		{Name: runnerElsewhere, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
			RunsWorkspaces: true, GoldenStore: "ceph:other/pool"},
		{Name: runnerDocker, Provider: config.ProviderDocker, VCPU: 8, Memory: 16 * config.GiB},
	}

	for i := range regs {
		reg := &regs[i]
		// SAYING ITS GUEST-DISKS RULES HOLD, which an untrusted tier needs of a host at this wire.
		reg.GuestDisks = config.GuestDisksHolds
		// AT THE WIRE THAT RESTORES A RUNNER GOLDEN, below which no launch is delivered one, and no higher: a disk's
		// is sizedRunnerHarness's.
		reg.WireMin, reg.WireMax, reg.WireVersion = 12, nodeapi.VersionRunnerGolden, nodeapi.VersionRunnerGolden

		epoch, err := h.a.RegisterNode(t.Context(), *reg)
		if err != nil {
			t.Fatalf("RegisterNode %s: %v", reg.Name, err)
		}

		h.epochs[reg.Name] = epoch
	}

	return h
}

// reconfigure is the controller restarted with tiers: the same ledger, its allocator and the loop
// built anew from them, as a deployment whose configuration changed has.
func (h *runnerHarness) reconfigure(t *testing.T, tiers ...config.Tier) {
	t.Helper()

	var err error

	if h.a, err = alloc.New(h.db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, tiers,
		alloc.WithClock(h.clock)); err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	if h.r, err = NewRunnerGoldens(h.a, tiers, h.copier, nil, WithRunnerGoldenClock(h.clock),
		WithStaleRunnerGoldens(h.stale)); err != nil {
		t.Fatalf("NewRunnerGoldens: %v", err)
	}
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

// runners is every runner golden of scope the ledger records, newest first.
func (h *runnerHarness) runners(t *testing.T, scope string) []workspace.Golden {
	t.Helper()

	all, err := h.a.Goldens(t.Context(), true, 100)
	if err != nil {
		t.Fatal(err)
	}

	return slices.DeleteFunc(all, func(g workspace.Golden) bool {
		return g.Kind != workspace.GoldenRunner || g.Scope != scope
	})
}

// state is the golden id's state, the test failing where it cannot be read.
func (h *runnerHarness) state(t *testing.T, id string) workspace.GoldenState {
	t.Helper()

	g, err := h.a.Golden(t.Context(), id)
	if err != nil {
		t.Fatalf("Golden %s: %v", id, err)
	}

	return g.State
}

// capture takes a golden's build through its capture, to publishing.
func (h *runnerHarness) capture(t *testing.T, id string) {
	t.Helper()

	ctx := t.Context()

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

	if err != nil {
		t.Fatalf("capture the golden: %v", err)
	}
}

// publish takes a golden's build through every step the controller takes until it is published.
func (h *runnerHarness) publish(t *testing.T, id string) {
	t.Helper()

	h.capture(t, id)

	if err := h.a.PublishGolden(t.Context(), id); err != nil {
		t.Fatalf("PublishGolden: %v", err)
	}
}

// register registers node again: on store, at wire, with memory, building goldens.
func (h *runnerHarness) register(t *testing.T, node, store string, wire int, memory config.ByteSize) {
	t.Helper()

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: node, Provider: config.ProviderFirecracker,
		VCPU: 8, Memory: memory, RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: store,
		GuestDisks: config.GuestDisksHolds, ColdRunners: h.cold[node], WireMin: 12, WireMax: wire, WireVersion: wire})
	if err != nil {
		t.Fatalf("RegisterNode %s: %v", node, err)
	}

	h.epochs[node] = epoch
}

// fail records a golden's build failed.
func (h *runnerHarness) fail(t *testing.T, id string) {
	t.Helper()

	if err := h.a.FailGolden(t.Context(), id, workspace.GoldenBuilding, "its guest refused at its hold"); err != nil {
		t.Fatalf("FailGolden: %v", err)
	}
}

// A TIER THAT STARTS FROM A SNAPSHOT IS GIVEN ITS GOLDEN (#939): asked once while it builds or
// publishes, never one for a tier that starts cold, and once published copied to every host the tier
// runs on that can hold it: its builder's, then, once shared, the others in its store; never one in
// another store or one the tier cannot run on. A host that fails a copy stops neither the others nor
// the pass.
func TestATierThatForksIsGivenItsGolden(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	h.pass(t)

	small := h.runners(t, "runner:small")
	if len(small) != 1 || small[0].State != workspace.GoldenBuilding || small[0].Image != "ubuntu-2404-x64" ||
		small[0].VCPU != 2 || small[0].Memory != 4*config.GiB {
		t.Fatalf("the ledger holds %+v, want one golden of tier small building", small)
	}

	if cold := h.runners(t, "runner:cold"); len(cold) != 0 {
		t.Fatalf("a tier that starts cold was given a golden: %+v", cold)
	}

	// WHILE IT BUILDS, AND WHILE IT PUBLISHES, ASKED NO MORE, and copied nowhere.
	h.advance(time.Minute)
	h.pass(t)
	h.capture(t, small[0].ID)
	h.advance(time.Minute)
	h.pass(t)

	if got := h.runners(t, "runner:small"); len(got) != 1 {
		t.Fatalf("a pass while the golden builds or publishes asked another: %+v", got)
	}

	if c := h.copier.copies(); len(c) != 0 {
		t.Fatalf("a golden not yet published was copied: %v", c)
	}

	if err := h.a.PublishGolden(t.Context(), small[0].ID); err != nil {
		t.Fatal(err)
	}

	h.copier.copies()
	h.pass(t)

	if c := h.copier.copies(); !slices.Contains(c, [2]string{netHost, small[0].ID}) ||
		slices.ContainsFunc(c, func(a [2]string) bool { return a[1] == small[0].ID && a[0] != netHost }) {
		t.Errorf("the golden, not yet shared, was copied %v, want to its builder %s alone", c, netHost)
	}

	if err := h.a.MarkGoldenShared(t.Context(), small[0].ID); err != nil {
		t.Fatal(err)
	}

	h.copier.fail[runnerPeer] = true
	h.pass(t)

	var hosts []string

	for _, c := range h.copier.copies() {
		if c[1] == small[0].ID {
			hosts = append(hosts, c[0])
		}
	}

	if !slices.Equal(hosts, []string{netHost, runnerPeer}) {
		t.Errorf("the shared golden was copied to %v, want its store's hosts %s and %s alone, the second failing",
			hosts, netHost, runnerPeer)
	}

	if got := h.runners(t, "runner:small"); len(got) != 1 {
		t.Errorf("a pass with the golden published asked another: %+v", got)
	}
}

// A NEWER GOLDEN OF THE TIER RETIRES THE ONE IT REPLACED (#939), whatever of the tier changed: the
// new one is asked, the old kept while it builds and retired once it is published, and nothing else
// is retired: not the new one, not another tier's, not a repository's.
func TestATiersNewGoldenRetiresTheOneItReplaced(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*config.Tier){
		"its image":  func(t *config.Tier) { t.Image = "ubuntu-2404-x64@g2" },
		"its vcpu":   func(t *config.Tier) { t.VCPU = 4 },
		"its memory": func(t *config.Tier) { t.Memory = 8 * config.GiB },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newRunnerHarness(t)

			h.pass(t)

			old, other := h.runners(t, "runner:small")[0], h.runners(t, "runner:other")[0]
			h.publish(t, old.ID)
			h.publish(t, other.ID)

			repository, _, err := h.a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
				Scope: netRepository, RepositoryID: netRepoID, Image: "ubuntu-2404-x64", VCPU: 2, Memory: 4 * config.GiB,
				RequestedBy: "test",
			})
			if err != nil {
				t.Fatal(err)
			}

			h.publish(t, repository.ID)

			// THE TIER CHANGES, later: the ledger orders goldens by when they were asked.
			h.advance(time.Minute)

			tiers := defaultRunnerTiers()
			change(&tiers[0])
			h.reconfigure(t, tiers...)
			h.pass(t)

			small := h.runners(t, "runner:small")
			if len(small) != 2 || small[0].State != workspace.GoldenBuilding || small[0].ID == old.ID {
				t.Fatalf("the ledger holds %+v, want a new golden building beside the old", small)
			}

			if got := h.state(t, old.ID); got != workspace.GoldenPublished {
				t.Fatalf("the old golden is %s while its replacement builds, want published", got)
			}

			h.publish(t, small[0].ID)
			h.pass(t)

			for id, want := range map[string]workspace.GoldenState{
				old.ID: workspace.GoldenRetired, small[0].ID: workspace.GoldenPublished,
				other.ID: workspace.GoldenPublished, repository.ID: workspace.GoldenPublished,
			} {
				if got := h.state(t, id); got != want {
					t.Errorf("golden %s is %s once the replacement is published, want %s", id, got, want)
				}
			}
		})
	}
}

// A RUNNER GOLDEN NO TIER STARTS FROM ANY MORE IS RETIRED (#939): its tier set back to cold, or gone,
// leaves nothing that would restore it; the others' are kept.
func TestARunnerGoldenNoTierOwnsIsRetired(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	h.pass(t)

	small, other := h.runners(t, "runner:small")[0], h.runners(t, "runner:other")[0]
	h.publish(t, small.ID)
	h.publish(t, other.ID)

	tiers := defaultRunnerTiers()
	tiers[1].Start = config.StartCold
	h.reconfigure(t, tiers...)
	h.pass(t)

	if got := h.state(t, other.ID); got != workspace.GoldenRetired {
		t.Errorf("the golden of a tier set back to cold is %s, want retired", got)
	}

	if got := h.state(t, small.ID); got != workspace.GoldenPublished {
		t.Errorf("the golden of a tier still forking is %s, want published", got)
	}
}

// A GOLDEN THAT FAILED TO BUILD IS ASKED AGAIN ONLY ONCE ITS WAIT HAS PASSED, DOUBLED WITH EACH
// FAILURE IN A ROW (#939), so a build that cannot succeed never loops against the tier's capacity.
func TestAFailedRunnerGoldenWaitsLongerEachTime(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	h.pass(t)

	for i, wait := range []time.Duration{runnerRetryAfter, 2 * runnerRetryAfter} {
		asked := h.runners(t, "runner:small")
		h.fail(t, asked[0].ID)

		h.advance(time.Minute)
		h.pass(t)
		h.advance(wait - time.Minute)
		h.pass(t)

		if got := h.runners(t, "runner:small"); len(got) != len(asked) {
			t.Fatalf("failure %d: a failed golden was asked again within its wait of %s: %+v", i+1, wait, got)
		}

		h.advance(2 * time.Minute)
		h.pass(t)

		if got := h.runners(t, "runner:small"); len(got) != len(asked)+1 || got[0].State != workspace.GoldenBuilding {
			t.Fatalf("failure %d: a failed golden was not asked again once its wait of %s passed: %+v", i+1, wait, got)
		}
	}

	// ONE PUBLISHED ENDS THE RUN OF FAILURES, so the next failure waits the first wait again.
	h.publish(t, h.runners(t, "runner:small")[0].ID)
	h.pass(t)

	if n, asked := h.r.failures["small"], h.r.asked["small"]; n != 0 || asked != "" {
		t.Errorf("once its golden is published the tier counts %d failures and follows %q, want none", n, asked)
	}
}

// NO ROOM FOR THE BUILD WAITS TOO, the pass that met it no failure: asked again only once the wait has
// passed, though room came meanwhile.
func TestARunnerGoldenWithNoRoomWaits(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	// NO HOST BUILDS GOLDENS WITH ROOM: the builder registered again too small for a 2 vCPU build.
	small := alloc.NodeRegistration{Name: netHost, Provider: config.ProviderFirecracker, VCPU: 1,
		Memory: 2 * config.GiB, RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: netStore,
		GuestDisks: config.GuestDisksHolds, WireMin: 12, WireMax: nodeapi.VersionRunnerGolden,
		WireVersion: nodeapi.VersionRunnerGolden}

	if _, err := h.a.RegisterNode(t.Context(), small); err != nil {
		t.Fatal(err)
	}

	h.pass(t)

	if got := h.runners(t, "runner:small"); len(got) != 0 {
		t.Fatalf("a golden with no room was recorded: %+v", got)
	}

	// ROOM COMES, AND THE WAIT HOLDS.
	small.VCPU, small.Memory = 8, 16*config.GiB

	if _, err := h.a.RegisterNode(t.Context(), small); err != nil {
		t.Fatal(err)
	}

	h.advance(runnerRetryAfter - time.Minute)
	h.pass(t)

	if got := h.runners(t, "runner:small"); len(got) != 0 {
		t.Fatalf("a golden was asked again within its wait: %+v", got)
	}

	h.advance(2 * time.Minute)
	h.pass(t)

	if got := h.runners(t, "runner:small"); len(got) != 1 {
		t.Fatalf("a golden was not asked again once its wait passed: %+v", got)
	}
}

// A TIER THE LEDGER REFUSES WAITS, AND THE NEXT TIER IS KEPT REGARDLESS: a tier the loop knows and the
// ledger's configuration does not.
func TestATierTheLedgerRefusesWaitsAndTheNextIsKept(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	var err error
	if h.r, err = NewRunnerGoldens(h.a, append([]config.Tier{runnerTier("ghost", config.StartSnapshot)},
		defaultRunnerTiers()...), h.copier, nil, WithRunnerGoldenClock(h.clock)); err != nil {
		t.Fatal(err)
	}

	h.pass(t)

	if got := h.runners(t, "runner:small"); len(got) != 1 {
		t.Fatalf("the tier after a refused one was not given its golden: %+v", got)
	}

	if !h.clock().Before(h.r.waitUntil["ghost"]) || h.r.failures["ghost"] != 1 {
		t.Errorf("the refused tier waits until %v after %d failures, want a wait after one",
			h.r.waitUntil["ghost"], h.r.failures["ghost"])
	}
}

// RUN PASSES ON ITS INTERVAL until its context ends: a first pass asks the golden, a later one copies
// it once published, and Run returns once cancelled.
func TestRunnerGoldensRunPassesUntilCancelled(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	r, err := NewRunnerGoldens(h.a, defaultRunnerTiers(), h.copier, nil, WithRunnerGoldenInterval(5*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		r.Run(ctx)
	}()

	await := func(what string, ok func() bool) {
		t.Helper()

		for deadline := time.Now().Add(10 * time.Second); !ok(); {
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("Run never %s", what)
			}

			time.Sleep(5 * time.Millisecond)
		}
	}

	var id string

	await("asked the golden", func() bool {
		if got := h.runners(t, "runner:small"); len(got) == 1 {
			id = got[0].ID

			return true
		}

		return false
	})

	h.publish(t, id)

	await("copied the published golden", func() bool {
		return slices.ContainsFunc(h.copier.copies(), func(c [2]string) bool { return c[1] == id })
	})

	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return once cancelled")
	}
}

// THE LOOP NEEDS THE LEDGER, A WAY TO COPY AND AN INTERVAL.
func TestRunnerGoldensNeedWhatTheyRunOn(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	for name, build := range map[string]func() (*RunnerGoldens, error){
		"no ledger": func() (*RunnerGoldens, error) { return NewRunnerGoldens(nil, nil, h.copier, nil) },
		"no copier": func() (*RunnerGoldens, error) { return NewRunnerGoldens(h.a, nil, nil, nil) },
		"no interval": func() (*RunnerGoldens, error) {
			return NewRunnerGoldens(h.a, nil, h.copier, nil, WithRunnerGoldenInterval(0))
		},
	} {
		if r, err := build(); err == nil || r != nil {
			t.Errorf("%s: NewRunnerGoldens = %v, %v, want refused", name, r, err)
		}
	}

	// AND NEEDS NO TIER THAT FORKS: it retires what none owns.
	if r, err := NewRunnerGoldens(h.a, nil, h.copier, nil); err != nil || r == nil {
		t.Errorf("NewRunnerGoldens with no forking tier = %v, %v, want a loop", r, err)
	}
}

// A LAUNCH NAMES THE NEWEST PUBLISHED RUNNER GOLDEN OF ITS TIER'S OWN (#939), only to a host the ledger
// records holding a present copy of it and a fingerprint for it that is the golden's, with the snapshot
// and evidence its builder recorded; and none for a tier that starts cold, before one is published, to a
// host without a copy or of an unknown or another fingerprint, or for a lease of another shape.
func TestALaunchNamesItsTiersGoldenOnlyWhereItsHostHoldsACopy(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)
	golden := RunnerGoldenFor(h.a)
	tier := runnerTier("small", config.StartSnapshot)

	named := func(tier config.Tier, node string) *nodeapi.RunnerGolden {
		t.Helper()

		g, store, err := golden(t.Context(), tier, node, tier.VCPU, tier.Memory)
		if err != nil {
			t.Fatalf("RunnerGoldenFor(%s, %s): %v", tier.Label, node, err)
		}

		// WITH THE STORE IT IS IN, which its launch is held to at delivery (#2397).
		if g != nil && store != netStore {
			t.Fatalf("golden %s was named in store %q, want %s", g.ID, store, netStore)
		}

		return g
	}

	h.pass(t)

	small := h.runners(t, "runner:small")
	if len(small) != 1 {
		t.Fatalf("the ledger holds %+v, want one golden of tier small", small)
	}

	if g := named(tier, netHost); g != nil {
		t.Fatalf("a golden still building was named %+v", g)
	}

	h.publish(t, small[0].ID)

	published, err := h.a.Golden(t.Context(), small[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	fingerprint := func(node, f string) {
		t.Helper()

		if err := h.a.RecordNodeFingerprint(t.Context(), node, h.epochs[node], published.FingerprintKey(),
			f); err != nil {
			t.Fatal(err)
		}
	}

	// ITS BUILDER HOLDS ITS COPY, AND IS NAMED NONE UNTIL ITS FINGERPRINT FOR IT IS KNOWN.
	if g := named(tier, netHost); g != nil {
		t.Fatalf("a host whose fingerprint for the golden is unknown was named %+v", g)
	}

	fingerprint(netHost, netFingerprint)

	g := named(tier, netHost)
	if g == nil || g.ID != small[0].ID || g.Snapshot == "" || g.Snapshot != small[0].Snapshot ||
		g.Evidence.Fingerprint != netFingerprint || g.Evidence.Disk != "golden@g1" {
		t.Fatalf("its builder was named %+v, want golden %s with its snapshot and evidence", g, small[0].ID)
	}

	fingerprint(runnerPeer, netFingerprint)

	if g := named(tier, runnerPeer); g != nil {
		t.Fatalf("a host of the golden's fingerprint with no copy was named %+v", g)
	}

	if err := h.a.MarkGoldenCopy(t.Context(), small[0].ID, runnerPeer, workspace.CopyPresent); err != nil {
		t.Fatal(err)
	}

	fingerprint(runnerPeer, "sha256:another-host")

	if g := named(tier, runnerPeer); g != nil {
		t.Fatalf("a host whose fingerprint is another's was named %+v", g)
	}

	fingerprint(runnerPeer, netFingerprint)

	if g := named(tier, runnerPeer); g == nil || g.ID != small[0].ID {
		t.Fatalf("a host holding a present copy, of the golden's fingerprint, was named %+v, want %s", g,
			small[0].ID)
	}

	// NOR TO A HOST THAT STARTS RUNNERS COLD (#2498), whose copy is from before it said so.
	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: runnerPeer,
		Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, RunsWorkspaces: true,
		GoldenStore: netStore, GuestDisks: config.GuestDisksHolds, ColdRunners: true,
		WireMin: 12, WireMax: nodeapi.VersionRunnerGolden, WireVersion: nodeapi.VersionRunnerGolden})
	if err != nil {
		t.Fatal(err)
	}

	h.epochs[runnerPeer] = epoch
	fingerprint(runnerPeer, netFingerprint)

	if g := named(tier, runnerPeer); g != nil {
		t.Fatalf("a host that starts runners cold was named %+v", g)
	}

	// AND IS READ SO WHERE ITS COPY IS JUDGED.
	_, hosts, _, err := h.a.GoldenHosts(t.Context(), tier, published.ID)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.ContainsFunc(hosts, func(o alloc.GoldenHost) bool { return o.Name == runnerPeer }) {
		t.Fatalf("the tier's hosts are %+v, want %s among them", hosts, runnerPeer)
	}

	for i := range hosts {
		if hosts[i].Cold != (hosts[i].Name == runnerPeer) {
			t.Fatalf("host %s starts runners cold %t, want it of %s alone", hosts[i].Name, hosts[i].Cold, runnerPeer)
		}
	}

	// AND ONCE CORDONED, since a launch placed on it before is still to be delivered.
	if err := h.a.CordonNode(t.Context(), runnerPeer, "test"); err != nil {
		t.Fatal(err)
	}

	if g := named(tier, runnerPeer); g != nil {
		t.Fatalf("a cordoned host that starts runners cold was named %+v", g)
	}

	h.register(t, runnerPeer, netStore, nodeapi.VersionRunnerGolden, 16*config.GiB)
	fingerprint(runnerPeer, netFingerprint)

	if g := named(tier, runnerPeer); g == nil {
		t.Fatal("a host that restores runners again was named no golden")
	}

	if err := h.a.MarkGoldenCopy(t.Context(), small[0].ID, runnerPeer, workspace.CopyRemoving); err != nil {
		t.Fatal(err)
	}

	if g := named(tier, runnerPeer); g != nil {
		t.Fatalf("a host whose copy is going was named %+v", g)
	}

	if g := named(runnerTier("small", config.StartCold), netHost); g != nil {
		t.Fatalf("a tier that starts cold was named %+v", g)
	}

	// THE LEASE'S SHAPE DECIDES, never the tier's as edited since: a lease escrowed at another shape is
	// named none, and one escrowed at the golden's is named it whatever the tier says now.
	if g, _, err := golden(t.Context(), tier, netHost, 4, tier.Memory); err != nil || g != nil {
		t.Fatalf("a lease of another vCPU count was named %+v (%v)", g, err)
	}

	if g, _, err := golden(t.Context(), tier, netHost, tier.VCPU, 2*tier.Memory); err != nil || g != nil {
		t.Fatalf("a lease of another memory was named %+v (%v)", g, err)
	}

	edited := tier
	edited.VCPU = 4

	if g, _, err := golden(t.Context(), edited, netHost, 2, tier.Memory); err != nil || g == nil ||
		g.ID != small[0].ID {
		t.Fatalf("a lease escrowed at the golden's shape, of a tier edited since, was named %+v (%v)", g, err)
	}

	// THE NEWEST OF TWO PUBLISHED IS NAMED, as it is between a stale golden's successor's publication and
	// the pass that retires the one it replaced.
	h.advance(time.Minute)

	newer, _, err := h.a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Kind: workspace.GoldenRunner, Tier: tier.Label, Image: tier.Image, VCPU: tier.VCPU, Memory: tier.Memory,
		RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	h.publish(t, newer.ID)

	newest, err := h.a.Golden(t.Context(), newer.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RecordNodeFingerprint(t.Context(), netHost, h.epochs[netHost], newest.FingerprintKey(),
		netFingerprint); err != nil {
		t.Fatal(err)
	}

	if g := named(tier, netHost); g == nil || g.ID != newer.ID {
		t.Fatalf("with two published, %+v was named, want the newer %s", g, newer.ID)
	}
}

// A SHARED RUNNER GOLDEN IS FINGERPRINTED BY EVERY HOST OF ITS STORE THAT COULD RESTORE IT (#939, #2397): those
// holding its copy, one that runs no workspaces among them, so a launch's host is known fit before its golden is
// named there, and one that holds none yet.
func TestASharedRunnerGoldenIsFingerprintedByTheHostsOfItsStore(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)

	const tierOnly = "runner-tier-only"

	epoch, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: tierOnly, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, GoldenStore: netStore,
		WireMin: 12, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
	})
	if err != nil {
		t.Fatalf("RegisterNode %s: %v", tierOnly, err)
	}

	h.pass(t)

	small := h.runners(t, "runner:small")
	if len(small) != 1 {
		t.Fatalf("the ledger holds %+v, want one golden of tier small", small)
	}

	h.publish(t, small[0].ID)

	if err := h.a.MarkGoldenShared(ctx, small[0].ID); err != nil {
		t.Fatal(err)
	}

	if err := h.a.MarkGoldenCopy(ctx, small[0].ID, tierOnly, workspace.CopyPresent); err != nil {
		t.Fatal(err)
	}

	// THE HARNESS'S HOSTS AGAIN, AT A WIRE THAT READS A GOLDEN'S RECORD, which a golden of an alias image
	// is fingerprinted by.
	for _, name := range []string{netHost, runnerPeer} {
		epoch, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{
			Name: name, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
			RunsWorkspaces: true, BuildsGoldens: name == netHost, GoldenStore: netStore,
			GuestDisks: config.GuestDisksHolds, WireMin: 12, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
		})
		if err != nil {
			t.Fatalf("RegisterNode %s: %v", name, err)
		}

		h.epochs[name] = epoch
	}

	targets := map[string]nodeplane.WorkspaceTarget{}
	for name, e := range map[string]int64{netHost: h.epochs[netHost], runnerPeer: h.epochs[runnerPeer],
		tierOnly: epoch} {
		targets[name] = nodeplane.WorkspaceTarget{Node: name, Incarnation: "one", LedgerEpoch: e, Wire: nodeapi.Version,
			Store: netStore}
	}

	wire := &fingerprintWire{targets: targets}

	c, err := New(h.a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.fingerprints(ctx); err != nil {
		t.Fatalf("the pass: %v", err)
	}

	var asked []string

	for _, a := range wire.fingerprintsAsked() {
		if a.body.Golden != nil && a.body.Snapshot == small[0].Snapshot && a.body.Store == netStore {
			asked = append(asked, a.node)
		}
	}

	slices.Sort(asked)

	if want := []string{netHost, runnerPeer, tierOnly}; !slices.Equal(asked, want) {
		t.Fatalf("the runner golden was fingerprinted by %v, want the hosts of its store %v", asked, want)
	}
}

// A TIER'S GOLDEN A NODE REPORTED STALE IS BUILT AGAIN ONCE (#939), its successor retiring it once
// published; a report of a golden no longer current asks nothing; and the successor reported stale too is
// replaced only once runnerStaleEvery has passed, since hosts on different generations would otherwise
// call each golden stale for good.
func TestAStaleRunnerGoldenIsBuiltAgainOnceAndNoOftenerThanItsBound(t *testing.T) {
	t.Parallel()

	h := newRunnerHarness(t)

	building := func(t *testing.T) []workspace.Golden {
		t.Helper()

		var out []workspace.Golden

		for _, g := range h.runners(t, "runner:small") {
			if g.State == workspace.GoldenBuilding {
				out = append(out, g)
			}
		}

		return out
	}

	h.pass(t)

	first := building(t)
	if len(first) != 1 {
		t.Fatalf("the ledger holds %+v building, want one", first)
	}

	h.publish(t, first[0].ID)
	h.pass(t)

	if got := building(t); len(got) != 0 {
		t.Fatalf("a published golden nobody reported stale was built again: %+v", got)
	}

	// REPORTED STALE: ONE NEW BUILD, and no more while it builds or on the same report. LATER THAN THE
	// FIRST, as a clock is, since the newest golden of a tier is the last created.
	h.advance(time.Minute)
	h.stale.Report(first[0].ID)
	h.pass(t)
	h.advance(time.Minute)
	h.pass(t)

	second := building(t)
	if len(second) != 1 {
		t.Fatalf("a stale golden was answered by %d builds, want one", len(second))
	}

	h.publish(t, second[0].ID)
	h.pass(t)

	if st := h.state(t, first[0].ID); st != workspace.GoldenRetired {
		t.Fatalf("the stale golden is %s once its successor was published, want retired", st)
	}

	// A REPORT OF ONE NO LONGER CURRENT ASKS NOTHING, and the set forgets it.
	h.stale.Report(first[0].ID)
	h.pass(t)

	if got := building(t); len(got) != 0 {
		t.Fatalf("a report of a retired golden asked a build: %+v", got)
	}

	if h.stale.Reported(first[0].ID) {
		t.Fatal("the set still holds a report of a golden no longer published")
	}

	// ITS SUCCESSOR REPORTED STALE TOO WAITS OUT THE TIER'S BOUND.
	h.stale.Report(second[0].ID)
	h.advance(runnerStaleEvery - 2*time.Minute)
	h.pass(t)

	if got := building(t); len(got) != 0 {
		t.Fatalf("a tier's second stale golden was built again within its bound: %+v", got)
	}

	h.advance(2 * time.Minute)
	h.pass(t)

	third := building(t)
	if len(third) != 1 {
		t.Fatalf("a tier's second stale golden, past its bound, was answered by %d builds, want one", len(third))
	}

	// A REPLACEMENT THAT FAILED IS ASKED AGAIN, the golden still current and still reported stale, once
	// the failure's wait has passed, not the tier's bound, which holds back only replacements that built.
	h.fail(t, third[0].ID)
	h.pass(t)
	h.advance(runnerRetryAfter - time.Minute)
	h.pass(t)

	if got := building(t); len(got) != 0 {
		t.Fatalf("a failed replacement was asked again within the failure's wait: %+v", got)
	}

	h.advance(2 * time.Minute)
	h.pass(t)

	if got := building(t); len(got) != 1 {
		t.Fatalf("a failed replacement, past the failure's wait, was answered by %d builds, want one", len(got))
	}
}

// sizedRunnerHarness is the runner harness with tier small naming a disk, its builder registered again
// at the wire that builds at a disk and saying the guest-disks rules an untrusted tier needs, and one
// pass made: tier small's golden is asked.
func sizedRunnerHarness(t *testing.T) (*runnerHarness, config.Tier, workspace.Golden, int64) {
	t.Helper()

	h := newRunnerHarness(t)

	sized := runnerTier("small", config.StartSnapshot)
	sized.Disk = 80 * config.GiB

	h.reconfigure(t, sized)

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: netHost, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: netStore, GuestDisks: config.GuestDisksHolds,
		WireMin: 12, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	h.epochs[netHost] = epoch

	h.pass(t)

	small := h.runners(t, "runner:small")
	if len(small) != 1 || small[0].RootDisk != sized.Disk {
		t.Fatalf("the ledger holds %+v, want one golden of tier small at its disk %s", small, sized.Disk)
	}

	return h, sized, small[0], epoch
}

// A TIER THAT NAMES A DISK HAS ITS GOLDEN BUILT AT IT (#1895): the loop asks its build at the tier's
// disk, and its builder is sent the disk only at the wire that builds at it.
func TestATierThatNamesADiskHasItsGoldenBuiltAtIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h, sized, small, epoch := sizedRunnerHarness(t)

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: epoch, Wire: nodeapi.Version},
	}}

	c, err := New(h.a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	b, err := h.a.WorkspaceCompute(ctx, small.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.launchBuild(ctx, small, b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	var sent []fingerprintAsk

	wire.mu.Lock()
	for i := range wire.asked {
		if wire.asked[i].kind == nodeapi.CommandGoldenBuild {
			sent = append(sent, wire.asked[i])
		}
	}
	wire.mu.Unlock()

	if len(sent) != 1 || sent[0].body.Disk != sized.Disk || sent[0].fence.MinWire != nodeapi.VersionGoldenDisk {
		t.Fatalf("the build was sent %+v, want one at %s fenced to wire %d", sent, sized.Disk,
			nodeapi.VersionGoldenDisk)
	}
}

// A LAUNCH OF A TIER THAT NAMES A DISK NAMES ONLY A GOLDEN BUILT AT IT (#1895), never one of the image's
// own size, which its fork would run on short.
func TestALaunchNamesOnlyAGoldenOfItsTiersDisk(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h, sized, small, epoch := sizedRunnerHarness(t)

	h.publish(t, small.ID)

	published, err := h.a.Golden(ctx, small.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RecordNodeFingerprint(ctx, netHost, epoch, published.FingerprintKey(), netFingerprint); err != nil {
		t.Fatal(err)
	}

	golden := RunnerGoldenFor(h.a)

	if g, _, err := golden(ctx, sized, netHost, sized.VCPU, sized.Memory); err != nil || g == nil || g.ID != small.ID {
		t.Fatalf("a launch of tier small at its disk named %+v (%v), want %s", g, err, small.ID)
	}

	unsized := sized
	unsized.Disk = 0

	if g, _, err := golden(ctx, unsized, netHost, sized.VCPU, sized.Memory); err != nil || g != nil {
		t.Fatalf("a launch of the tier at the image's own size named %+v (%v), want none", g, err)
	}
}

// A BUILD AT A ROOT SIZE PLACED ON A HOST WHOSE PROCESS IS NOW BELOW THE WIRE THAT BUILDS AT ONE FAILS,
// SAYING SO (#1895), and nothing is sent it: an older node would build the image's own size.
func TestABuildAtADiskOnAHostBelowItsWireFailsSayingSo(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h, _, small, epoch := sizedRunnerHarness(t)

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: epoch, Wire: nodeapi.VersionGoldenDisk - 1},
	}}

	c, err := New(h.a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	b, err := h.a.WorkspaceCompute(ctx, small.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.launchBuild(ctx, small, b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	got, err := h.a.Golden(ctx, small.ID)
	if err != nil || got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "wire") {
		t.Fatalf("the golden is %s (%q, %v), want failed saying its host's wire", got.State, got.Detail, err)
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()

	if len(wire.asked) != 0 {
		t.Fatalf("the host below the wire was sent %+v", wire.asked)
	}
}

// A GOLDEN BUILT BEFORE ITS TIER NAMED A DISK IS NEVER NAMED FOR IT, AND IS REPLACED (#1895): the golden
// of the image's own size, published while tier small named none, is no longer the tier's once it names
// 80 GiB, though its host holds its copy under its fingerprint, and the next pass asks one at the disk.
func TestAGoldenBuiltBeforeItsTierNamedADiskIsReplaced(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)

	h.pass(t)

	before := h.runners(t, "runner:small")
	if len(before) != 1 || before[0].RootDisk != 0 {
		t.Fatalf("the ledger holds %+v, want one golden of tier small at the image's own size", before)
	}

	h.publish(t, before[0].ID)

	sized := runnerTier("small", config.StartSnapshot)
	sized.Disk = 80 * config.GiB

	h.advance(time.Minute)
	h.reconfigure(t, sized)

	epoch, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: netHost, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: netStore, GuestDisks: config.GuestDisksHolds,
		WireMin: 12, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	published, err := h.a.Golden(ctx, before[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RecordNodeFingerprint(ctx, netHost, epoch, published.FingerprintKey(), netFingerprint); err != nil {
		t.Fatal(err)
	}

	if g, _, err := RunnerGoldenFor(h.a)(ctx, sized, netHost, sized.VCPU, sized.Memory); err != nil || g != nil {
		t.Fatalf("a launch of the tier at its disk named %+v (%v), the golden of the image's own size", g, err)
	}

	h.pass(t)

	var asked []workspace.Golden

	for _, g := range h.runners(t, "runner:small") {
		if g.State == workspace.GoldenBuilding {
			asked = append(asked, g)
		}
	}

	if len(asked) != 1 || asked[0].RootDisk != sized.Disk {
		t.Fatalf("the pass asked %+v, want one golden of tier small at its disk %s", asked, sized.Disk)
	}
}

// A BUILD OF A TIER NAMING NO DISK IS SENT AT NONE AND NOT FENCED TO THE DISK'S WIRE (#1895), so an unsized tier's
// golden is still built on a host below the wire that builds at a disk, where it is restored (#2397).
func TestABuildAtNoDiskIsNotFencedToTheDisksWire(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)

	h.pass(t)

	small := h.runners(t, "runner:small")
	if len(small) != 1 {
		t.Fatalf("the ledger holds %+v, want one golden of tier small", small)
	}

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: h.epochs[netHost], Wire: nodeapi.Version},
	}}

	c, err := New(h.a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	b, err := h.a.WorkspaceCompute(ctx, small[0].BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.launchBuild(ctx, small[0], b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()

	if len(wire.asked) != 1 || wire.asked[0].kind != nodeapi.CommandGoldenBuild || wire.asked[0].body.Disk != 0 ||
		wire.asked[0].fence.MinWire != nodeapi.VersionRunnerGolden {
		t.Fatalf("the build was sent %+v, want one at no disk fenced to wire %d", wire.asked,
			nodeapi.VersionRunnerGolden)
	}
}

// A RUNNER GOLDEN NO HOST OF ITS TIER CAN RESTORE ANY MORE IS BUILT AGAIN (#939), as when its builder's
// host booted another kernel since its capture: judged on the tier's hosts holding its copy, once every one
// of them has a fingerprint for it recorded under its current registration, another than its own. A holder
// whose fingerprint is not recorded yet is could-not-tell and keeps it, as one holder whose fingerprint is
// the golden's does, and a matching fingerprint of a host holding no copy counts for nothing.
func TestARunnerGoldenNoHostCanRestoreIsBuiltAgain(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)

	building := func(t *testing.T) []workspace.Golden {
		t.Helper()

		var out []workspace.Golden

		for _, g := range h.runners(t, "runner:small") {
			if g.State == workspace.GoldenBuilding {
				out = append(out, g)
			}
		}

		return out
	}

	h.pass(t)

	first := building(t)
	if len(first) != 1 {
		t.Fatalf("the ledger holds %+v building, want one", first)
	}

	h.publish(t, first[0].ID)

	// ITS BUILDER HOLDS ITS COPY ONCE PUBLISHED, AND A PEER OF ITS STORE IS GIVEN ONE.
	if err := h.a.MarkGoldenCopy(ctx, first[0].ID, runnerPeer, workspace.CopyPresent); err != nil {
		t.Fatal(err)
	}

	published, err := h.a.Golden(ctx, first[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	fingerprint := func(node, f string) {
		t.Helper()

		if err := h.a.RecordNodeFingerprint(ctx, node, h.epochs[node], published.FingerprintKey(), f); err != nil {
			t.Fatal(err)
		}
	}

	kept := func(why string) {
		t.Helper()

		h.pass(t)

		if got := building(t); len(got) != 0 {
			t.Fatalf("%s, and the golden was built again: %+v", why, got)
		}
	}

	kept("no holder's fingerprint is known")

	fingerprint(netHost, "sha256:another-kernel")
	kept("its builder's fingerprint is another, and its peer's is not known yet")

	fingerprint(runnerPeer, netFingerprint)
	kept("its peer still restores it")

	// EVERY HOLDER'S FINGERPRINT IS ANOTHER: built again, a non-holder's matching fingerprint counting for
	// nothing.
	fingerprint(runnerPeer, "sha256:another-kernel")
	fingerprint(runnerElsewhere, netFingerprint)
	h.pass(t)

	if got := building(t); len(got) != 1 {
		t.Fatalf("a golden no holder can restore any more was answered by %d builds, want one", len(got))
	}
}

// A RUNNER GOLDEN IS REPLACED ONLY WHERE NO HOST RESTORES IT AND ONE WOULD RESTORE WHAT REPLACES IT (#2397): a holder
// on another store or kernel is mended by one; a holder below the wire neither keeps a golden nor asks for another,
// unless a host at the wire that the golden never reaches could build it; could-not-tell keeps it.
func TestARunnerGoldenIsReplacedOnlyWhereThatMendsIt(t *testing.T) {
	t.Parallel()

	const (
		elsewhere = "ceph:b/pool"
		restores  = nodeapi.VersionRunnerGolden
		below     = nodeapi.VersionRunnerGolden - 1
		belowDisk = nodeapi.VersionGoldenDisk - 1
	)

	host := func(store string, wire int, fingerprint string) alloc.GoldenHost {
		return alloc.GoldenHost{Store: store, Wire: wire, Fingerprint: fingerprint, Builds: true, Fits: true}
	}
	holder := func(store string, wire int, fingerprint string) alloc.GoldenHost {
		h := host(store, wire, fingerprint)
		h.Copy = workspace.CopyPresent

		return h
	}
	tooSmall := func(h alloc.GoldenHost) alloc.GoldenHost {
		h.Fits = false

		return h
	}
	cold := func(h alloc.GoldenHost) alloc.GoldenHost {
		h.Cold = true

		return h
	}
	cannotBuild := func(h alloc.GoldenHost) alloc.GoldenHost {
		h.Builds = false

		return h
	}

	g := workspace.Golden{StoreID: netStore, Shared: true, Evidence: workspace.GoldenEvidence{Fingerprint: netFingerprint}}
	unshared, sized := g, g
	unshared.Shared, sized.RootDisk = false, 80*config.GiB

	for name, tc := range map[string]struct {
		golden workspace.Golden
		hosts  []alloc.GoldenHost
		want   bool
	}{
		"no host":                            {g, nil, false},
		"no holder, and a builder elsewhere": {g, []alloc.GoldenHost{host(elsewhere, restores, "")}, false},
		"every holder moved": {g, []alloc.GoldenHost{holder(elsewhere, restores, netFingerprint),
			holder(elsewhere, restores, "")}, true},
		"every holder on another kernel": {g, []alloc.GoldenHost{holder(netStore, restores, "sha256:other")}, true},
		"one holder restores it": {g, []alloc.GoldenHost{holder(elsewhere, restores, ""),
			holder(netStore, restores, netFingerprint)}, false},
		"one holder's fingerprint is unknown": {g, []alloc.GoldenHost{holder(elsewhere, restores, ""),
			holder(netStore, restores, "")}, false},
		"one holder names no store": {g, []alloc.GoldenHost{holder(elsewhere, restores, ""),
			holder("", restores, netFingerprint)}, false},
		"one moved, one below": {g, []alloc.GoldenHost{holder(elsewhere, restores, ""),
			holder(netStore, below, netFingerprint)}, true},
		"one moved, one below a disk's wire": {sized, []alloc.GoldenHost{
			holder(elsewhere, nodeapi.VersionGoldenDisk, ""), holder(netStore, belowDisk, netFingerprint)}, true},
		"one moved, one at a disk's wire": {sized, []alloc.GoldenHost{
			holder(elsewhere, nodeapi.VersionGoldenDisk, ""),
			holder(netStore, nodeapi.VersionGoldenDisk, netFingerprint)}, false},
		"below alone, wherever and whatever its kernel": {g, []alloc.GoldenHost{holder(elsewhere, below, ""),
			holder(netStore, below, "sha256:other"), holder(netStore, below, netFingerprint)}, false},
		"below alone, a builder elsewhere": {g, []alloc.GoldenHost{holder(elsewhere, below, ""),
			host(elsewhere, restores, "")}, true},
		"below alone, a host elsewhere that builds none": {g, []alloc.GoldenHost{holder(netStore, below, ""),
			cannotBuild(host(elsewhere, restores, ""))}, false},
		"too small alone, a builder of another kernel": {g, []alloc.GoldenHost{
			tooSmall(holder(netStore, restores, netFingerprint)), host(netStore, restores, "sha256:other")}, true},
		"on a host that starts runners cold, a builder elsewhere": {g, []alloc.GoldenHost{
			cold(holder(netStore, restores, netFingerprint)), host(elsewhere, restores, "")}, true},
		"on a host that starts runners cold alone": {g, []alloc.GoldenHost{
			cold(holder(netStore, restores, netFingerprint))}, false},
		"on a host that starts runners cold, the builder another": {g, []alloc.GoldenHost{
			cold(holder(netStore, restores, netFingerprint)), cold(host(elsewhere, restores, ""))}, false},
		"on a host that starts runners cold, one still to be copied to": {g, []alloc.GoldenHost{
			cold(holder(netStore, restores, netFingerprint)), host(netStore, restores, netFingerprint)}, false},
		"below alone, a builder elsewhere too small": {g, []alloc.GoldenHost{holder(netStore, below, ""),
			tooSmall(host(elsewhere, restores, ""))}, false},
		"below alone, a builder elsewhere below too": {g, []alloc.GoldenHost{holder(netStore, below, ""),
			host(elsewhere, below, "")}, false},
		"below alone, a builder naming no store": {unshared, []alloc.GoldenHost{holder(netStore, below, ""),
			host("", restores, "")}, false},
		"below alone, one still to be copied to": {g, []alloc.GoldenHost{holder(netStore, below, ""),
			host(elsewhere, restores, ""), host(netStore, restores, "")}, false},
		"below alone, unshared, a builder in its store": {unshared, []alloc.GoldenHost{
			holder(netStore, below, netFingerprint), host(netStore, restores, "")}, true},
		"below alone, a builder in its store on another kernel": {g, []alloc.GoldenHost{
			holder(netStore, below, netFingerprint), host(netStore, restores, "sha256:other")}, true},
	} {
		if got := replacementMends(&tc.golden, tc.hosts, alloc.GoldenHoldersOff{}); got != tc.want {
			t.Errorf("%s: a replacement mends it %t, want %t", name, got, tc.want)
		}
	}
}

// A HOST IS JUDGED BY ITS CURRENT REGISTRATION ALONE (#2397): one that registered at the wire since, on its golden's
// store, has no fingerprint recorded under it yet, which keeps the golden though the other holder moved.
func TestAHolderThatUpgradedKeepsItsRunnerGolden(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)
	h.pass(t)

	first := h.runners(t, "runner:small")
	if len(first) != 1 {
		t.Fatalf("the ledger holds %+v, want one golden", first)
	}

	h.publish(t, first[0].ID)

	if err := h.a.MarkGoldenCopy(ctx, first[0].ID, runnerPeer, workspace.CopyPresent); err != nil {
		t.Fatal(err)
	}

	g, err := h.a.Golden(ctx, first[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	tier := runnerTier("small", config.StartSnapshot)

	h.register(t, netHost, "ceph:b/pool", nodeapi.VersionRunnerGolden, 16*config.GiB)
	h.register(t, runnerPeer, netStore, nodeapi.VersionRunnerGolden-1, 16*config.GiB)

	if err := h.a.RecordNodeFingerprint(ctx, runnerPeer, h.epochs[runnerPeer], g.FingerprintKey(),
		"sha256:another-kernel"); err != nil {
		t.Fatal(err)
	}

	if !h.r.unrestorable(ctx, &tier, &g) {
		t.Fatal("one holder moved and one is below the wire, and the golden was kept")
	}

	h.register(t, runnerPeer, netStore, nodeapi.VersionRunnerGolden, 16*config.GiB)

	if h.r.unrestorable(ctx, &tier, &g) {
		t.Error("a holder at the wire whose fingerprint is not recorded under its registration did not keep the golden")
	}

	// READ WITH THE GOLDEN AS IT IS NOW, shared since the caller read it.
	if err := h.a.MarkGoldenShared(ctx, g.ID); err != nil {
		t.Fatal(err)
	}

	now, hosts, _, err := h.a.GoldenHosts(ctx, tier, g.ID)
	if err != nil || now.ID != g.ID || !now.Shared {
		t.Fatalf("the golden reads %+v (%v), want it shared", now, err)
	}

	i := slices.IndexFunc(hosts, func(o alloc.GoldenHost) bool { return o.Name == runnerPeer })
	if i < 0 {
		t.Fatalf("the tier's hosts are %+v, want %s among them", hosts, runnerPeer)
	}

	if want := (alloc.GoldenHost{Name: runnerPeer, Store: netStore, Wire: nodeapi.VersionRunnerGolden, Builds: true,
		Fits: true, Copy: workspace.CopyPresent}); hosts[i] != want {
		t.Errorf("the upgraded holder reads %+v, want %+v", hosts[i], want)
	}
}

// A RUNNER GOLDEN'S REPLACEMENT IS NEVER BUILT WHERE NONE IS RESTORED (#2397): with its builder moved to another
// store and full, its peer below the wire is not given the build, which would publish a golden no host of the tier
// starts from and nothing would then replace; once the builder has room the build is its, and is kept.
func TestARunnerGoldensReplacementIsBuiltOnlyWhereItIsRestored(t *testing.T) {
	t.Parallel()

	const elsewhere = "ceph:b/pool"

	ctx := t.Context()
	h := newRunnerHarness(t)
	h.reconfigure(t, runnerTier("small", config.StartSnapshot))
	h.pass(t)

	first := h.runners(t, "runner:small")
	if len(first) != 1 || first[0].Node != netHost {
		t.Fatalf("the ledger holds %+v, want one golden on %s", first, netHost)
	}

	h.publish(t, first[0].ID)

	if err := h.a.MarkGoldenCopy(ctx, first[0].ID, runnerPeer, workspace.CopyPresent); err != nil {
		t.Fatal(err)
	}

	building := func() []workspace.Golden {
		var out []workspace.Golden

		for _, g := range h.runners(t, "runner:small") {
			if g.State == workspace.GoldenBuilding {
				out = append(out, g)
			}
		}

		return out
	}

	// THE PEER COULD BUILD, but for its wire; the builder has moved and has no room.
	h.register(t, runnerPeer, netStore, nodeapi.VersionRunnerGolden-1, 16*config.GiB)
	h.register(t, netHost, elsewhere, nodeapi.VersionRunnerGolden, config.GiB)
	h.pass(t)

	if got := building(); len(got) != 0 {
		t.Fatalf("a replacement was placed on %s, want none until a host that restores it has room", got[0].Node)
	}

	h.register(t, netHost, elsewhere, nodeapi.VersionRunnerGolden, 16*config.GiB)
	h.now = h.now.Add(runnerRetryMost)
	h.pass(t)

	next := building()
	if len(next) != 1 || next[0].Node != netHost || next[0].StoreID != elsewhere {
		t.Fatalf("the replacement is %+v, want one on %s in %s", next, netHost, elsewhere)
	}

	h.publish(t, next[0].ID)

	if err := h.a.RecordNodeFingerprint(ctx, netHost, h.epochs[netHost], next[0].FingerprintKey(),
		netFingerprint); err != nil {
		t.Fatal(err)
	}

	// A LAUNCH THERE IS NAMED IT, IN ITS STORE.
	tier := runnerTier("small", config.StartSnapshot)
	if given, in, err := RunnerGoldenFor(h.a)(ctx, tier, netHost, tier.VCPU, tier.Memory); err != nil ||
		given == nil || given.ID != next[0].ID || in != elsewhere {
		t.Fatalf("a launch on %s is named %+v in %q (%v), want the replacement %s", netHost, given, in, err, next[0].ID)
	}

	h.now = h.now.Add(2 * runnerStaleEvery)
	h.pass(t)

	if got := building(); len(got) != 0 {
		t.Errorf("a replacement its builder restores was built again: %+v", got)
	}
}

// A RUNNER GOLDEN'S BUILD PLACED ON A HOST WHOSE PROCESS IS NOW BELOW THE WIRE THAT RESTORES ONE FAILS (#2397),
// nothing sent, whatever its root's size.
func TestARunnerGoldensBuildIsSentOnlyToAHostThatRestoresIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)
	h.pass(t)

	g := h.runners(t, "runner:small")[0]

	b, err := h.a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{netHost: {Node: netHost, Incarnation: "one",
		LedgerEpoch: h.epochs[netHost], Wire: nodeapi.VersionRunnerGolden - 1, Store: netStore}}}

	c, err := New(h.a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.launchBuild(ctx, g, b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	if got, err := h.a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenFailed || len(wire.asked) != 0 {
		t.Errorf("the golden is %s (%v) and its host was asked %d commands, want failed and none", got.State, err,
			len(wire.asked))
	}
}

// A HOST TOO SMALL FOR ONE OF THE TIER'S RUNNERS NEITHER KEEPS ITS GOLDEN NOR BUILDS ANOTHER (#2397): no lease is ever
// placed there, whatever it holds.
func TestAHostTooSmallForItsTierKeepsNoRunnerGolden(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)
	h.pass(t)

	first := h.runners(t, "runner:small")
	if len(first) != 1 {
		t.Fatalf("the ledger holds %+v, want one golden", first)
	}

	h.publish(t, first[0].ID)

	if err := h.a.MarkGoldenCopy(ctx, first[0].ID, runnerPeer, workspace.CopyPresent); err != nil {
		t.Fatal(err)
	}

	g, err := h.a.Golden(ctx, first[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	tier := runnerTier("small", config.StartSnapshot)

	h.register(t, netHost, "ceph:b/pool", nodeapi.VersionRunnerGolden, 16*config.GiB)

	for memory, kept := range map[config.ByteSize]bool{tier.Memory: true, config.GiB: false} {
		h.register(t, runnerPeer, netStore, nodeapi.VersionRunnerGolden, memory)

		if err := h.a.RecordNodeFingerprint(ctx, runnerPeer, h.epochs[runnerPeer], g.FingerprintKey(),
			netFingerprint); err != nil {
			t.Fatal(err)
		}

		if got := h.r.unrestorable(ctx, &tier, &g); got == kept {
			t.Errorf("a holder of %s that restores it: unrestorable %t, want %t", memory, got, !kept)
		}
	}

	// THE SOLE HOLDER TOO SMALL, SEEN AS ONE, and the other host, which holds none, able to build another in its store.
	if err := h.a.MarkGoldenCopy(ctx, g.ID, netHost, workspace.CopyRemoved); err != nil {
		t.Fatal(err)
	}

	h.register(t, runnerPeer, netStore, nodeapi.VersionRunnerGolden, config.GiB)

	_, hosts, _, err := h.a.GoldenHosts(ctx, tier, g.ID)
	if err != nil {
		t.Fatal(err)
	}

	i := slices.IndexFunc(hosts, func(o alloc.GoldenHost) bool { return o.Name == runnerPeer })
	if i < 0 || hosts[i].Fits || hosts[i].Copy != workspace.CopyPresent {
		t.Fatalf("the tier's hosts are %+v, want %s among them, holding a copy and too small", hosts, runnerPeer)
	}

	if !h.r.unrestorable(ctx, &tier, &g) {
		t.Error("a golden whose sole holder is too small was kept, though another host could build one")
	}
}

// A HOST OF A SHARED RUNNER GOLDEN'S STORE THAT HOLDS NO COPY IS ASKED ITS FINGERPRINT (#2397), since one of another
// kernel refuses the copy: recorded, it is a host the golden never reaches, and a tier whose one holder is below the
// wire is built another there. Until the golden is shared, and below the wire, it is asked nothing.
func TestAHostTheRunnerGoldenNeverReachesIsFingerprinted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRunnerHarness(t)
	h.pass(t)

	first := h.runners(t, "runner:small")
	if len(first) != 1 {
		t.Fatalf("the ledger holds %+v, want one golden", first)
	}

	h.publish(t, first[0].ID)
	h.register(t, netHost, netStore, nodeapi.VersionRunnerGolden-1, 16*config.GiB)

	tier := runnerTier("small", config.StartSnapshot)

	asked := func(peerWire int, share bool) bool {
		t.Helper()

		h.register(t, runnerPeer, netStore, peerWire, 16*config.GiB)

		// THE BUILDER IS NOT REACHED, so nothing but share shares the golden.
		wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{runnerPeer: {Node: runnerPeer,
			Incarnation: "one", LedgerEpoch: h.epochs[runnerPeer], Wire: peerWire, Store: netStore}}}

		c, err := New(h.a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
			slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}

		if share {
			if err := h.a.MarkGoldenShared(ctx, first[0].ID); err != nil {
				t.Fatal(err)
			}
		}

		if err := c.fingerprints(ctx); err != nil {
			t.Fatalf("fingerprints: %v", err)
		}

		return slices.ContainsFunc(wire.fingerprintsAsked(), func(a fingerprintAsk) bool { return a.node == runnerPeer })
	}

	if asked(nodeapi.VersionRunnerGolden, false) {
		t.Error("a host without a copy was asked of a golden not shared, whose record it cannot read")
	}

	if asked(nodeapi.VersionRunnerGolden-1, true) {
		t.Error("a host below the wire that restores a runner golden was asked its fingerprint")
	}

	// SHARED SINCE ITS CALLER READ IT, it may still be copied to a host at the wire not fingerprinted yet, which keeps it.
	h.register(t, runnerPeer, netStore, nodeapi.VersionRunnerGolden, 16*config.GiB)

	if g := first[0]; g.Shared || h.r.unrestorable(ctx, &tier, &g) {
		t.Errorf("a golden read before it was shared (%t) is replaced, though it may still be copied", !g.Shared)
	}

	// NOR IS A HOST ITS TIER IS NEVER PLACED ON, which may hold no such image and would be asked again every pass.
	pinned := runnerTier("small", config.StartSnapshot)
	pinned.Node = netHost
	h.reconfigure(t, pinned)

	if asked(nodeapi.VersionRunnerGolden, true) {
		t.Error("a host the tier is pinned away from was asked its fingerprint for the tier's golden")
	}

	// NOR IS ANY OF THE TIER'S FOR A GOLDEN OF ITS IMAGE BEFORE, published until its replacement is.
	moved := runnerTier("small", config.StartSnapshot)
	moved.Image = "ubuntu-2204-x64"
	h.reconfigure(t, moved)

	if asked(nodeapi.VersionRunnerGolden, true) {
		t.Error("a host was asked its fingerprint for a golden of the image its tier has left")
	}

	h.reconfigure(t, defaultRunnerTiers()...)

	if !asked(nodeapi.VersionRunnerGolden, true) {
		t.Fatal("a host the shared golden could be copied to was not asked its fingerprint")
	}

	g := first[0]

	// NOR IS ONE THAT STARTS EVERY RUNNER COLD (#2498), though it holds a copy from before it said so.
	if err := h.a.MarkGoldenCopy(ctx, g.ID, runnerPeer, workspace.CopyPresent); err != nil {
		t.Fatal(err)
	}

	h.cold = map[string]bool{runnerPeer: true}

	if asked(nodeapi.VersionRunnerGolden, true) {
		t.Error("a holder that starts every runner cold was asked its fingerprint")
	}

	h.cold = nil

	if !asked(nodeapi.VersionRunnerGolden, true) {
		t.Error("a holder that restores runners again was not asked its fingerprint")
	}

	if err := h.a.MarkGoldenCopy(ctx, g.ID, runnerPeer, workspace.CopyRemoved); err != nil {
		t.Fatal(err)
	}

	// THE FAKE'S FINGERPRINT IS ANOTHER THAN THE GOLDEN'S.
	if !h.r.unrestorable(ctx, &tier, &g) {
		t.Error("a tier whose one holder is below the wire, and whose other host is of another kernel, keeps its golden")
	}
}

// A TIER MOVED TO ANOTHER STORE IS BUILT A GOLDEN THERE, AND ONE WHOSE HOLDER IS ONLY AWAY IS NOT (#2426): replacing
// the golden of a holder that restarts would swap a tier of two stores between them for good.
func TestATierMovedToAnotherStoreIsBuiltAGoldenThere(t *testing.T) {
	t.Parallel()

	const elsewhere = "ceph:b/pool"

	small := runnerTier("small", config.StartSnapshot)

	pinned := small
	pinned.Node = runnerElsewhere

	sited := small
	sited.Site = "b"

	for name, tc := range map[string]struct {
		tier         config.Tier
		decommission bool
		offline      bool
		cold         bool
		rebuiltAs    config.ProviderKind
		peer         workspace.CopyState
		builds       bool
		want         bool
	}{
		"pinned to a host elsewhere":    {tier: pinned, builds: true, want: true},
		"moved to a site elsewhere":     {tier: sited, builds: true, want: true},
		"its holder decommissioned":     {tier: small, decommission: true, builds: true, want: true},
		"its holder offline":            {tier: small, offline: true, builds: true},
		"its holder cold, then offline": {tier: small, offline: true, cold: true, builds: true, want: true},
		"moved, its holder offline too": {tier: sited, offline: true, builds: true, want: true},
		"one holder gone, one away":     {tier: small, decommission: true, peer: workspace.CopyPresent, builds: true},
		"one holder gone, one's copy removed": {tier: small, decommission: true, peer: workspace.CopyRemoved,
			builds: true, want: true},
		"its holder on another provider now": {tier: small, rebuiltAs: config.ProviderDocker, builds: true, want: true},
		"moved, and no host there can build": {tier: pinned},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			h := newRunnerHarness(t)
			h.reconfigure(t, small)
			h.pass(t)

			first := h.runners(t, "runner:small")
			if len(first) != 1 || first[0].Node != netHost {
				t.Fatalf("the ledger holds %+v, want one golden on %s", first, netHost)
			}

			h.publish(t, first[0].ID)

			if tc.peer != "" {
				if err := h.a.MarkGoldenCopy(ctx, first[0].ID, runnerPeer, tc.peer); err != nil {
					t.Fatal(err)
				}
			}

			// THE OTHER STORE'S HOST, at a site of its own.
			epoch, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{Name: runnerElsewhere, Site: "b",
				Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, RunsWorkspaces: true,
				BuildsGoldens: tc.builds, GoldenStore: elsewhere, GuestDisks: config.GuestDisksHolds, WireMin: 12,
				WireMax: nodeapi.VersionRunnerGolden, WireVersion: nodeapi.VersionRunnerGolden})
			if err != nil {
				t.Fatal(err)
			}

			h.offline(t, runnerPeer)

			if tc.cold {
				h.cold = map[string]bool{netHost: true}
				h.register(t, netHost, netStore, nodeapi.VersionRunnerGolden, 16*config.GiB)
			}

			if tc.offline || tc.decommission {
				h.offline(t, netHost)
			}

			if tc.decommission {
				h.decommission(t, netHost)
			}

			if tc.rebuiltAs != "" {
				if _, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{Name: netHost, Provider: tc.rebuiltAs, VCPU: 8,
					Memory: 16 * config.GiB, WireMin: 12, WireMax: nodeapi.VersionRunnerGolden,
					WireVersion: nodeapi.VersionRunnerGolden}); err != nil {
					t.Fatal(err)
				}
			}

			h.reconfigure(t, tc.tier)
			h.now = h.now.Add(2 * runnerStaleEvery)

			g, err := h.a.Golden(ctx, first[0].ID)
			if err != nil {
				t.Fatal(err)
			}

			if got := h.r.unrestorable(ctx, &tc.tier, &g); got != tc.want {
				t.Fatalf("unrestorable %t, want %t", got, tc.want)
			}

			if !tc.want {
				return
			}

			h.pass(t)

			next := h.runners(t, "runner:small")
			if len(next) != 2 || next[0].State != workspace.GoldenBuilding || next[0].StoreID != elsewhere {
				t.Fatalf("the ledger holds %+v, want one more building in %s", next, elsewhere)
			}

			h.publish(t, next[0].ID)

			if err := h.a.RecordNodeFingerprint(ctx, runnerElsewhere, epoch, next[0].FingerprintKey(),
				netFingerprint); err != nil {
				t.Fatal(err)
			}

			// A LAUNCH THERE IS NAMED IT, IN ITS STORE.
			if given, in, err := RunnerGoldenFor(h.a)(ctx, tc.tier, runnerElsewhere, tc.tier.VCPU, tc.tier.Memory); err != nil ||
				given == nil || given.ID != next[0].ID || in != elsewhere {
				t.Fatalf("a launch is named %+v in %q (%v), want the replacement %s", given, in, err, next[0].ID)
			}

			h.now = h.now.Add(2 * runnerStaleEvery)
			h.pass(t)

			if got := h.runners(t, "runner:small"); len(got) != 2 {
				t.Errorf("a later pass built another: %+v", got)
			}
		})
	}
}

// A HOLDER ONLY AWAY KEEPS A GOLDEN ONE BELOW THE WIRE HOLDS TOO (#2426), and not one whose present holder moved.
func TestARunnerGoldensAwayHolderKeepsIt(t *testing.T) {
	t.Parallel()

	const elsewhere = "ceph:b/pool"

	g := workspace.Golden{StoreID: netStore, Shared: true, Evidence: workspace.GoldenEvidence{Fingerprint: netFingerprint}}
	builder := alloc.GoldenHost{Store: elsewhere, Wire: nodeapi.VersionRunnerGolden, Builds: true, Fits: true}
	below := alloc.GoldenHost{Store: netStore, Wire: nodeapi.VersionRunnerGolden - 1, Fits: true, Copy: workspace.CopyPresent}
	moved := builder
	moved.Copy = workspace.CopyPresent

	reachable := builder
	reachable.Store = netStore

	away, gone := alloc.GoldenHoldersOff{Away: true}, alloc.GoldenHoldersOff{Gone: true}

	for name, tc := range map[string]struct {
		hosts []alloc.GoldenHost
		off   alloc.GoldenHoldersOff
		want  bool
	}{
		"one below, none off":                 {[]alloc.GoldenHost{below, builder}, alloc.GoldenHoldersOff{}, true},
		"one below, one away":                 {[]alloc.GoldenHost{below, builder}, away, false},
		"one below, one gone":                 {[]alloc.GoldenHost{below, builder}, gone, true},
		"one moved, one away":                 {[]alloc.GoldenHost{moved}, away, true},
		"all gone, one still to be copied to": {[]alloc.GoldenHost{reachable, builder}, gone, false},
		"all gone, no host":                   {nil, gone, false},
	} {
		if got := replacementMends(&g, tc.hosts, tc.off); got != tc.want {
			t.Errorf("%s: a replacement mends it %t, want %t", name, got, tc.want)
		}
	}
}

// offline is node no longer in contact.
func (h *runnerHarness) offline(t *testing.T, node string) {
	t.Helper()

	if err := h.a.NodeGone(t.Context(), node, h.epochs[node]); err != nil {
		t.Fatalf("NodeGone %s: %v", node, err)
	}
}

// decommission takes node, which is offline, out of the fleet, unproved.
func (h *runnerHarness) decommission(t *testing.T, node string) {
	t.Helper()

	if _, err := h.a.Decommission(t.Context(), alloc.DecommissionRequest{Node: node, Actor: "test", Force: true}); err != nil {
		t.Fatalf("Decommission %s: %v", node, err)
	}
}

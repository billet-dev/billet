package alloc

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// newLambdaMicroVMAllocator is newBrowserAllocator with its workspace host a lambda-microvm
// node at BrowserHostsWireVersion, so the browser golden it builds is a lambda-microvm one.
func newLambdaMicroVMAllocator(t *testing.T) (*Allocator, int64) {
	t.Helper()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)})

	reg := testRegistration(wsHost, config.ProviderLambdaMicroVM)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = BrowserHostsWireVersion, BrowserHostsWireVersion
	reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, wsStore, true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode of a lambda-microvm node: %v", err)
	}

	return a, epoch
}

// A LAMBDA-MICROVM NODE HOLDS BROWSER SESSIONS against what it declares (#1031): it registers
// with no shape catalogue, refuses one, and is placed a session of its own golden, charged to it.
func TestALambdaMicroVMNodeHoldsBrowserSessions(t *testing.T) {
	t.Parallel()

	a, epoch := newLambdaMicroVMAllocator(t)
	g := publishedBrowserGolden(t, a, epoch)

	if g.Provider != config.ProviderLambdaMicroVM {
		t.Fatalf("the golden built on a lambda-microvm node is %s's", g.Provider)
	}

	_, cmp, err := a.CreateBrowserSession(t.Context(), aSessionRequest(newApp(t, a), g))
	if err != nil {
		t.Fatalf("a session on a lambda-microvm node answered %v", err)
	}

	if cmp.Node != wsHost || cmp.Provider != config.ProviderLambdaMicroVM || cmp.VCPU != g.VCPU ||
		cmp.Memory != g.Memory {
		t.Errorf("the session's compute is %+v, want it charged to %s at the golden's size", cmp, wsHost)
	}

	shaped := testRegistration("shaped", config.ProviderLambdaMicroVM)
	shaped.EC2Shapes = testRegistration("ec2", config.ProviderEC2).EC2Shapes

	if _, err := a.RegisterNode(t.Context(), shaped); err == nil || !strings.Contains(err.Error(), "runs no job and so buys no shape") {
		t.Errorf("a lambda-microvm node with a shape catalogue registered: %v", err)
	}
}

// A LAMBDA-MICROVM NODE HOLDS NOTHING OF A WORKSPACE (ADR-057): it registers saying it runs,
// suspends or forks none, and builds no golden but a browser one, so no workspace, fork, resume or
// golden of a repository, an application or the base is ever placed on it.
func TestALambdaMicroVMNodeHoldsNothingOfAWorkspace(t *testing.T) {
	t.Parallel()

	a, _ := newLambdaMicroVMAllocator(t)

	for name, set := range map[string]func(*NodeRegistration){
		"runs":      func(r *NodeRegistration) { r.RunsWorkspaces = true },
		"said runs": func(r *NodeRegistration) { r.SaidRunsWorkspaces = true },
		"suspends":  func(r *NodeRegistration) { r.SuspendsWorkspaces = true },
		"forks":     func(r *NodeRegistration) { r.ForksWorkspaces = true },
	} {
		reg := testRegistration("saying", config.ProviderLambdaMicroVM)
		reg.WireMax, reg.WireVersion = BrowserHostsWireVersion, BrowserHostsWireVersion
		set(&reg)

		if _, err := a.RegisterNode(t.Context(), reg); !errors.Is(err, ErrRegistrationContradicts) ||
			!strings.Contains(err.Error(), "said it runs, suspends or forks workspaces") {
			t.Errorf("a lambda-microvm node that %s workspaces registered: %v", name, err)
		}
	}

	guarded := testRegistration("guarded", config.ProviderLambdaMicroVM)
	guarded.MemoryGuard = NodeMemoryGuard{MinAvailable: config.GiB}

	if _, err := a.RegisterNode(t.Context(), guarded); !errors.Is(err, ErrRegistrationContradicts) {
		t.Errorf("a lambda-microvm node with a memory guard registered: %v", err)
	}

	for _, req := range []GoldenBuildRequest{
		{Kind: workspace.GoldenBase},
		{Kind: workspace.GoldenRepository, Scope: "billet-dev/app", RepositoryID: 7},
	} {
		req.Image, req.VCPU, req.Memory, req.RequestedBy = browserImage, 2, 4*config.GiB, "test"

		if _, _, err := a.RequestGoldenBuild(t.Context(), req); !errors.Is(err, ErrNoCapacity) {
			t.Errorf("a %q golden's build with only a lambda-microvm node answered %v, want ErrNoCapacity", req.Kind,
				err)
		}
	}
}

// A LISTED SESSION IS PLACED ON A LAMBDA-MICROVM NODE (ADR-057, #1031): its node registers it
// with its list at the deployment's gateway, which carries nothing else of it, so the list is
// enforced there as a Firecracker node's rules enforce it.
func TestAListedSessionIsPlacedOnALambdaMicroVMNode(t *testing.T) {
	t.Parallel()

	a, epoch := newLambdaMicroVMAllocator(t)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com"}

	if err := a.JudgeSessionAllowedHosts(t.Context(), listed); err != nil {
		t.Errorf("the read's judgement with only a lambda-microvm node answered %v", err)
	}

	_, cmp, err := a.CreateBrowserSession(t.Context(), listed)
	if err != nil || cmp.Node != wsHost || cmp.Provider != config.ProviderLambdaMicroVM {
		t.Fatalf("a listed session with only a lambda-microvm node answered %v on %q", err, cmp.Node)
	}

	if got, err := a.BrowserSessionsOf(t.Context(), app.ID, true, 10); err != nil || len(got) != 1 {
		t.Errorf("the listed session was not recorded: %d sessions, %v", len(got), err)
	}
}

// A SESSION LIVES WITHIN ITS MICROVM'S EIGHT HOURS (ADR-057): its lifetime, its start bound
// and, when it persists, its save bound, together, are refused past them with a refusal that
// says so; at them, placed.
func TestASessionPastAMicroVMsLifeIsRefused(t *testing.T) {
	t.Parallel()

	a, epoch := newLambdaMicroVMAllocator(t)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	at := aSessionRequest(app, g)
	at.StartWithin = 2 * time.Minute
	at.Lifetime = LambdaMicroVMSessionLife - at.StartWithin

	if LambdaMicroVMSessionLife >= config.LambdaMicroVMMaxLifetime {
		t.Fatalf("a session's life %s keeps no margin of a MicroVM's %s", LambdaMicroVMSessionLife,
			config.LambdaMicroVMMaxLifetime)
	}

	if _, _, err := a.CreateBrowserSession(t.Context(), at); err != nil {
		t.Errorf("a session of exactly a MicroVM's life answered %v", err)
	}

	past := at
	past.Lifetime += time.Second

	before, err := a.BrowserSessionsOf(t.Context(), app.ID, true, 10)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = a.CreateBrowserSession(t.Context(), past)
	if !errors.Is(err, ErrNoCapacity) || !errors.Is(err, ErrPastBackendLife) ||
		!strings.Contains(err.Error(), "is past the 7h55m0s a session on lambda-microvm lives") {
		t.Errorf("a session a second past a MicroVM's life answered %v", err)
	}

	if after, err := a.BrowserSessionsOf(t.Context(), app.ID, true, 10); err != nil || len(after) != len(before) {
		t.Errorf("a session past a MicroVM's life was recorded: %d sessions, then %d, %v", len(before), len(after), err)
	}

	// A PERSISTING SESSION'S SAVE COUNTS, and only a persisting one's.
	saving := BrowserSessionRequest{StartWithin: 2 * time.Minute, Persist: true, SaveTimeout: time.Minute,
		Lifetime: LambdaMicroVMSessionLife - 3*time.Minute}
	if !fitsBackendLife(config.ProviderLambdaMicroVM, saving) {
		t.Error("a persisting session of exactly a MicroVM's life with its save was refused")
	}

	saving.Lifetime += time.Second
	if fitsBackendLife(config.ProviderLambdaMicroVM, saving) {
		t.Error("a persisting session a second past a MicroVM's life with its save was taken")
	}

	saving.Persist = false
	if !fitsBackendLife(config.ProviderLambdaMicroVM, saving) {
		t.Error("a session that does not persist was held to a save it never makes")
	}

	// A FIRECRACKER HOST TAKES A SESSION PAST IT, so the life is the backend's alone.
	if !fitsBackendLife(config.ProviderFirecracker, BrowserSessionRequest{Lifetime: 24 * time.Hour}) {
		t.Error("a firecracker host is held to a MicroVM's life")
	}
}

// A LISTED SESSION WAITS ON A LAMBDA-MICROVM GOLDEN'S HOST AS IT STARTS (#2279), whatever else the
// fleet holds: with a ready host of another kind enforcing lists (so the session's list is enforced
// somewhere), the golden's own host registered again not yet running sessions is a wait, and so is
// that host running them again before its fingerprint for the golden is asked; once it is, the
// session is placed there.
func TestAListedSessionWaitsOnItsGoldensHostAsItStarts(t *testing.T) {
	t.Parallel()

	a, epoch := newLambdaMicroVMAllocator(t)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"example.com"}

	// A READY HOST OF ANOTHER KIND enforces lists, and runs no lambda-microvm golden.
	registerBrowserHost(t, a, "ready", BrowserHostsWireVersion, 8, true)

	again := func(browsers bool) int64 {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderLambdaMicroVM)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = BrowserHostsWireVersion, BrowserHostsWireVersion
		reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, wsStore, browsers

		next, err := a.RegisterNode(ctx, reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		return next
	}

	waits := func(what string) {
		t.Helper()

		_, _, err := a.CreateBrowserSession(ctx, listed)
		if !errors.Is(err, ErrBrowserHostStarting) || !errors.Is(err, ErrNoCapacity) ||
			errors.Is(err, ErrNoEnforcingHost) || errors.Is(err, ErrAllowedHostsNotEnforced) {
			t.Errorf("%s: a listed session answered %v, want ErrBrowserHostStarting as no room", what, err)
		}
	}

	again(false)
	waits("its host registered again, not yet running sessions")

	next := again(true)
	waits("its host running sessions again, its fingerprint not yet asked")

	// AWAY, it is waited for (#2256), but not for a session its backend would never let live so long.
	execRawNodes(t, a, `UPDATE nodes SET live = 0 WHERE name = '`+wsHost+`'`)
	waits("its host away")

	long := listed
	long.Lifetime = LambdaMicroVMSessionLife

	if _, _, err := a.CreateBrowserSession(ctx, long); !errors.Is(err, ErrPastBackendLife) ||
		errors.Is(err, ErrBrowserHostStarting) {
		t.Errorf("a session past its away host's life: %v, want ErrPastBackendLife", err)
	}

	execRawNodes(t, a, `UPDATE nodes SET live = 1 WHERE name = '`+wsHost+`'`)

	if err := a.RecordNodeFingerprint(ctx, wsHost, next, g.FingerprintKey(), g.Evidence.Fingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	if _, cmp, err := a.CreateBrowserSession(ctx, listed); err != nil || cmp.Node != wsHost {
		t.Errorf("once its fingerprint is asked, a listed session answered %v on %q, want it placed on %s", err,
			cmp.Node, wsHost)
	}
}

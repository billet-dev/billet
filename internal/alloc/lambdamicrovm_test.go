package alloc

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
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
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, true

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

	if _, err := a.RegisterNode(t.Context(), shaped); err == nil || !strings.Contains(err.Error(), "buys no shape") {
		t.Errorf("a lambda-microvm node with a shape catalogue registered: %v", err)
	}
}

// A LISTED SESSION IS NEVER PLACED ON A LAMBDA-MICROVM NODE until the deployment's gateway
// carries its sessions' egress (ADR-057, #1031): at the wire, running browser sessions, it
// enforces no list, so a listed session is refused as not enforced and records nothing.
func TestAListedSessionIsNeverPlacedOnALambdaMicroVMNode(t *testing.T) {
	t.Parallel()

	a, epoch := newLambdaMicroVMAllocator(t)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com"}

	if err := a.JudgeSessionAllowedHosts(t.Context(), listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("the read's judgement with only a lambda-microvm node answered %v, want ErrAllowedHostsNotEnforced",
			err)
	}

	if _, _, err := a.CreateBrowserSession(t.Context(), listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("a listed session with only a lambda-microvm node answered %v, want ErrAllowedHostsNotEnforced", err)
	}

	// WITH A HOST THAT ENFORCES LISTS, which could never run this golden, the session is no room
	// for its golden: the lambda-microvm node that could run it is refused it for its list.
	registerBrowserHost(t, a, "enforcing", BrowserHostsWireVersion, 8, true)

	if err := a.JudgeSessionAllowedHosts(t.Context(), listed); err != nil {
		t.Fatalf("the read's judgement with an enforcing host answered %v", err)
	}

	if _, _, err := a.CreateBrowserSession(t.Context(), listed); !errors.Is(err, ErrNoCapacity) ||
		!errors.Is(err, ErrNoEnforcingHost) {
		t.Errorf("a listed session of a lambda-microvm golden answered %v, want ErrNoCapacity for want of a "+
			"host that enforces its list", err)
	}

	if got, err := a.BrowserSessionsOf(t.Context(), app.ID, true, 10); err != nil || len(got) != 0 {
		t.Errorf("a refused listed session was recorded: %d sessions, %v", len(got), err)
	}

	// THE SAME SESSION WITHOUT ITS LIST IS PLACED THERE, so it was the list that refused it.
	if _, cmp, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); err != nil || cmp.Node != wsHost {
		t.Errorf("the session without its list answered %v on %q", err, cmp.Node)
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
	at.Lifetime = config.LambdaMicroVMMaxLifetime - at.StartWithin

	if _, _, err := a.CreateBrowserSession(t.Context(), at); err != nil {
		t.Errorf("a session of exactly a MicroVM's life answered %v", err)
	}

	past := at
	past.Lifetime += time.Second

	_, _, err := a.CreateBrowserSession(t.Context(), past)
	if !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "is past the 8h0m0s a session on lambda-microvm lives") {
		t.Errorf("a session a second past a MicroVM's life answered %v", err)
	}

	// A PERSISTING SESSION'S SAVE COUNTS, and only a persisting one's.
	saving := BrowserSessionRequest{StartWithin: 2 * time.Minute, Persist: true, SaveTimeout: time.Minute,
		Lifetime: config.LambdaMicroVMMaxLifetime - 3*time.Minute}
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

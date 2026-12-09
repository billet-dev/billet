package nodeclient_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeclient"
)

// disksRegistration is a Firecracker node's registration saying its guest-disks rules hold.
func disksRegistration() nodeclient.Registration {
	reg := contractRegistration()
	reg.GuestDisks = config.GuestDisksHolds

	return reg
}

// saidDisks reports whether a registration's body carried guest disks.
func saidDisks(raw string) bool { return strings.Contains(raw, `"guest_disks"`) }

// A NODE'S FIRST REGISTRATION NEVER SAYS ITS GUEST DISKS, AND THE NEXT ONE DOES (#1761): an older
// plane decodes strictly and would refuse the node, so only a registration after one that
// settled at nodeapi.VersionGuestDisks says them. What it found since is owed until said.
func TestAFirstRegistrationNeverSaysItsGuestDisks(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)

	// NOT YET REGISTERED: nothing is owed to a plane whose wire is unknown.
	if r.c.GuestDisksUnsaid(config.GuestDisksHolds) {
		t.Fatal("a node that has never registered owes its guest disks")
	}

	for range 2 {
		if err := r.c.Register(t.Context(), disksRegistration()); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	regs := r.registered()
	if len(regs) != 2 || saidDisks(regs[0].raw) || !strings.Contains(regs[1].raw, `"guest_disks":"holds"`) {
		t.Fatalf("registrations %+v; want the first saying nothing and the second holds", regs)
	}
	if r.c.GuestDisksUnsaid(config.GuestDisksHolds) {
		t.Fatal("a node whose registration said its guest disks still owes them")
	}
	// WHAT IT FINDS NOW, NOT WHAT IT SAID: a rule that stopped holding is owed.
	if !r.c.GuestDisksUnsaid(config.GuestDisksDiffers) {
		t.Fatal("a node whose rules changed since it said them does not owe the change")
	}
	if r.c.GuestDisksUnsaid("") {
		t.Fatal("a node that judges nothing owes something")
	}
}

// A NODE OF A PLANE BELOW THE WIRE NEVER SAYS ITS GUEST DISKS, and owes nothing (#1761): a strict
// decoder never sees them, and the loop is not asked to register again for them.
func TestANodeOfAnOlderPlaneNeverSaysItsGuestDisks(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	r.disksOlder.Store(true)
	r.strictDisks.Store(true)

	for range 2 {
		if err := r.c.Register(t.Context(), disksRegistration()); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	if got := r.refused.Load(); got != 0 {
		t.Fatalf("a plane below the wire was sent the guest disks and refused them %d times", got)
	}
	regs := r.registered()
	for _, s := range regs {
		if saidDisks(s.raw) {
			t.Fatalf("a registration with a plane below the wire said the guest disks: %s", s.raw)
		}
	}
	// AND THE CONTRACT STILL, which that plane's wire carries.
	if !saidContract(regs[1].raw) {
		t.Fatalf("a plane at the contract's wire was not told the contract: %s", regs[1].raw)
	}
	if r.c.GuestDisksUnsaid(config.GuestDisksDiffers) {
		t.Fatal("a node of a plane below the wire owes its guest disks, which would register it again forever")
	}
}

// A PLANE THAT REFUSES THE GUEST DISKS IS ASKED AGAIN WITHOUT THEM, AND KEEPS THE CONTRACT AND THE
// IMAGES (#1761): one rolled back under a node that has not heard decodes strictly, and its
// refusal would stop the node undrained; the node does not owe them again until an ordinary
// registration, or its loop would register twice on every turn and never poll.
func TestARegistrationRefusedForItsGuestDisksIsSentAgainWithoutThem(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	reg := imagesRegistration()
	reg.GuestContract, reg.GuestDisks = "10", config.GuestDisksHolds

	for range 2 {
		if err := r.c.Register(t.Context(), reg); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	r.strictDisks.Store(true)

	if err := r.c.Register(t.Context(), reg); err != nil {
		t.Fatalf("a registration refused for its guest disks was not accepted without them: %v", err)
	}

	regs := r.registered()
	if r.refused.Load() != 1 || len(regs) != 4 {
		t.Fatalf("%d refusals and %d registrations, want one refusal and the registration again",
			r.refused.Load(), len(regs))
	}
	if last := regs[3]; saidDisks(last.raw) || !saidContract(last.raw) || !last.known {
		t.Fatalf("the registration sent again kept the guest disks or dropped the contract or the images: %s",
			last.raw)
	}
	if r.c.GuestDisksUnsaid(config.GuestDisksHolds) {
		t.Fatal("guest disks the plane refused are owed again at once, which would register the node on every turn")
	}

	// AND ONCE THE PLANE TAKES THEM, the next ordinary registration says them again.
	r.strictDisks.Store(false)

	if err := r.c.Register(t.Context(), reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if regs := r.registered(); len(regs) != 5 || !saidDisks(regs[4].raw) {
		t.Fatalf("a registration after the plane took the guest disks again did not say them: %+v", regs)
	}
	if r.c.GuestDisksUnsaid(config.GuestDisksHolds) {
		t.Fatal("guest disks the plane took are still owed")
	}
}

// THE LOOP SAYS ITS GUEST DISKS ONCE ITS PLANE'S WIRE IS KNOWN, REGISTERS NO MORE FOR THEM WHILE THEY
// STAND, AND REGISTERS AGAIN WHEN WHAT IT FINDS CHANGES (#1761): a rule a converge installs while
// the node runs reaches placement by the node's next turn, not its next restart.
func TestTheLoopSaysItsGuestDisksAndWhatChanges(t *testing.T) {
	t.Parallel()

	// A TIER PINNING ITS IMAGE BY DATE, so the plane asks about no image and only the guest disks
	// can make the node register again.
	r := newImagesRigOf(t, false, "ubuntu-2404-x64@20261106")

	var (
		foundMu sync.Mutex
		found   = config.GuestDisksDiffers
	)
	setFound := func(g config.GuestDisks) {
		foundMu.Lock()
		defer foundMu.Unlock()
		found = g
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	var once sync.Once

	go func() {
		done <- nodeclient.Run(ctx, r.c, &fakeCompute{}, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderFirecracker,
			Architectures: []config.Arch{config.ArchX64}, GuestOS: []config.GuestOS{config.GuestLinux},
			Deployment: deployment, Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond,
			ReadGuestDisks: func() config.GuestDisks {
				foundMu.Lock()
				defer foundMu.Unlock()

				return found
			},
		})
	}()

	stop := func() {
		once.Do(func() {
			cancel()

			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("the loop did not stop within 10s of its cancellation")
			}
		})
	}
	t.Cleanup(stop)

	saying := func(state string) func() bool {
		return func() bool {
			regs := r.registered()

			return len(regs) >= 2 && strings.Contains(regs[len(regs)-1].raw, `"guest_disks":"`+state+`"`)
		}
	}

	waitUntil(t, "a registration saying the rules differ", saying("differs"))

	if regs := r.registered(); saidDisks(regs[0].raw) {
		t.Fatalf("the loop's first registration said its guest disks: %s", regs[0].raw)
	}

	said := len(r.registered())
	r.afterPolls(t, 3)
	if got := len(r.registered()); got != said {
		t.Fatalf("a node whose guest disks stand registered %d more times for nothing new", got-said)
	}

	// A CONVERGE INSTALLS THE RULES.
	setFound(config.GuestDisksHolds)
	waitUntil(t, "a registration saying the rules hold", saying("holds"))
}

// A CONTROLLER FAILED OVER TO IS NOT SENT THE GUEST DISKS (#1761): the wire the node knows is the
// other controller's, and this one may be older, its strict decoder refusing the node.
func TestAControllerFailedOverToIsNotSentTheGuestDisks(t *testing.T) {
	t.Parallel()

	first, second := newImagesRig(t, false), newImagesRig(t, false)
	second.strictDisks.Store(true)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Targets: []nodeclient.Target{
		{Base: first.srv.URL}, {Base: second.srv.URL},
	}})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	for range 2 {
		if err := c.Register(t.Context(), disksRegistration()); err != nil {
			t.Fatalf("Register with the first controller: %v", err)
		}
	}
	if regs := first.registered(); len(regs) != 2 || !saidDisks(regs[1].raw) {
		t.Fatalf("the first controller saw %+v, want the guest disks said at the second registration", regs)
	}

	first.srv.Close()

	if err := c.Register(t.Context(), disksRegistration()); err != nil {
		t.Fatalf("Register with the controller failed over to: %v", err)
	}
	if got := second.refused.Load(); got != 0 {
		t.Fatalf("the controller failed over to was sent the guest disks and refused them %d times", got)
	}
	if regs := second.registered(); len(regs) != 1 || saidDisks(regs[0].raw) {
		t.Fatalf("the controller failed over to saw %+v, want one registration saying nothing", regs)
	}
}

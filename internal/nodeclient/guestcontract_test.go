package nodeclient_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeclient"
)

// contractRegistration is a Firecracker node's registration saying guest contract 10.
func contractRegistration() nodeclient.Registration {
	return nodeclient.Registration{
		Provider: config.ProviderFirecracker, GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
		VCPU: testNodeVCPU, Memory: testNodeMemory, Architectures: []config.Arch{config.ArchX64},
		GuestContract: "10",
	}
}

// saidContract reports whether a registration's body carried a guest contract.
func saidContract(raw string) bool { return strings.Contains(raw, `"guest_contract"`) }

// A NODE'S FIRST REGISTRATION NEVER SAYS ITS GUEST CONTRACT, AND THE NEXT ONE DOES (#1555): an
// older plane decodes strictly and would refuse the node, so only a registration after one
// that settled at nodeapi.VersionGuestContract says it.
func TestAFirstRegistrationNeverSaysItsGuestContract(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)

	for range 2 {
		if err := r.c.Register(t.Context(), contractRegistration()); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	regs := r.registered()
	if len(regs) != 2 {
		t.Fatalf("%d registrations reached the plane, want 2", len(regs))
	}
	if saidContract(regs[0].raw) {
		t.Fatalf("the first registration said the guest contract: %s", regs[0].raw)
	}
	if !strings.Contains(regs[1].raw, `"guest_contract":"10"`) {
		t.Fatalf("a registration after one settled at the wire did not say it: %s", regs[1].raw)
	}
	if r.c.GuestContractUnsaid() {
		t.Fatal("a node whose registration said its contract still reports it unsaid")
	}
}

// A NODE OF AN OLDER PLANE NEVER SAYS ITS GUEST CONTRACT, and has nothing left unsaid (#1555):
// the wire it settled on is below it, so a strict decoder never sees it, and the loop is
// not asked to register again for it.
func TestANodeOfAnOlderPlaneNeverSaysItsGuestContract(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, true)
	r.strictContract.Store(true)

	for range 2 {
		if err := r.c.Register(t.Context(), contractRegistration()); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	if got := r.refused.Load(); got != 0 {
		t.Fatalf("an older plane was sent the guest contract and refused it %d times", got)
	}
	for _, s := range r.registered() {
		if saidContract(s.raw) {
			t.Fatalf("a registration with an older plane said the guest contract: %s", s.raw)
		}
	}
	if r.c.GuestContractUnsaid() {
		t.Fatal("a node of an older plane reports its contract unsaid, which would register it again forever")
	}
}

// A PLANE THAT REFUSES THE GUEST CONTRACT IS ASKED AGAIN WITHOUT IT, AND KEEPS THE IMAGES (#1555):
// one rolled back under a node that has not heard decodes strictly, and its refusal would stop
// the node undrained; one rolled back below the contract alone still takes the images; and the
// node does not ask it again until an ordinary registration, or its loop would register twice
// on every turn and never poll.
func TestARegistrationRefusedForItsGuestContractIsSentAgainWithoutIt(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	reg := imagesRegistration()
	reg.GuestContract = "10"

	for range 2 {
		if err := r.c.Register(t.Context(), reg); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	r.strictContract.Store(true)

	if err := r.c.Register(t.Context(), reg); err != nil {
		t.Fatalf("a registration refused for its guest contract was not accepted without it: %v", err)
	}

	regs := r.registered()
	if r.refused.Load() != 1 || len(regs) != 4 {
		t.Fatalf("%d refusals and %d registrations, want one refusal and the registration again", r.refused.Load(),
			len(regs))
	}
	if saidContract(regs[3].raw) {
		t.Fatalf("the registration sent again still said the guest contract: %s", regs[3].raw)
	}
	if !regs[3].known || !strings.Contains(regs[3].raw, `"images":["ubuntu-2404-x64"]`) {
		t.Fatalf("the registration sent again without the contract dropped the images too: %s", regs[3].raw)
	}
	if r.c.GuestContractUnsaid() {
		t.Fatal("a contract the plane refused is still unsaid, which would register the node again on every turn")
	}

	// AND ONCE THE PLANE TAKES IT, the next ordinary registration says it again.
	r.strictContract.Store(false)

	if err := r.c.Register(t.Context(), reg); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if regs := r.registered(); len(regs) != 5 || !saidContract(regs[4].raw) {
		t.Fatalf("a registration after the plane took the contract again did not say it: %+v", regs)
	}
	if r.c.GuestContractUnsaid() {
		t.Fatal("a contract the plane took is still owed")
	}
}

// A PLANE THAT REFUSES BOTH THE CONTRACT AND THE IMAGES IS ASKED A THIRD TIME WITH NEITHER (#1555),
// and the contract is held back for that registration too, or the loop would register on
// every turn and never poll.
func TestARegistrationRefusedForTheContractAndTheImagesHoldsTheContractBack(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	reg := imagesRegistration()
	reg.GuestContract = "10"

	for range 2 {
		if err := r.c.Register(t.Context(), reg); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	r.strict.Store(true)
	r.strictContract.Store(true)

	if err := r.c.Register(t.Context(), reg); err != nil {
		t.Fatalf("a registration refused for its contract and its images was not accepted without both: %v", err)
	}

	regs := r.registered()
	if r.refused.Load() != 2 || len(regs) != 5 {
		t.Fatalf("%d refusals and %d registrations, want two refusals and a third attempt", r.refused.Load(), len(regs))
	}
	if last := regs[4]; saidContract(last.raw) || last.known {
		t.Fatalf("the third attempt still carried the contract or the images: %s", last.raw)
	}
	if r.c.GuestContractUnsaid() {
		t.Fatal("a contract the plane refused is owed again at once, which would register the node on every turn")
	}
}

// A CONTROLLER FAILED OVER TO IS NOT SENT THE GUEST CONTRACT (#1555): the wire the node knows is the
// other controller's, and this one may be older, its strict decoder refusing the node.
func TestAControllerFailedOverToIsNotSentTheGuestContract(t *testing.T) {
	t.Parallel()

	first, second := newImagesRig(t, false), newImagesRig(t, false)
	second.strictContract.Store(true)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Targets: []nodeclient.Target{
		{Base: first.srv.URL}, {Base: second.srv.URL},
	}})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	for range 2 {
		if err := c.Register(t.Context(), contractRegistration()); err != nil {
			t.Fatalf("Register with the first controller: %v", err)
		}
	}
	if regs := first.registered(); len(regs) != 2 || !saidContract(regs[1].raw) {
		t.Fatalf("the first controller saw %+v, want the contract said at the second registration", regs)
	}

	first.srv.Close()

	if err := c.Register(t.Context(), contractRegistration()); err != nil {
		t.Fatalf("Register with the controller failed over to: %v", err)
	}
	if got := second.refused.Load(); got != 0 {
		t.Fatalf("the controller failed over to was sent the guest contract and refused it %d times", got)
	}
	if regs := second.registered(); len(regs) != 1 || saidContract(regs[0].raw) {
		t.Fatalf("the controller failed over to saw %+v, want one registration saying nothing", regs)
	}
}

// A NODE WITH NO GUEST CONTRACT SAYS NONE AND HAS NONE UNSAID (#1555): a node of another backend
// boots no guest image of the store.
func TestANodeWithNoGuestContractHasNoneUnsaid(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	reg := contractRegistration()
	reg.GuestContract = ""

	for range 2 {
		if err := r.c.Register(t.Context(), reg); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	for _, s := range r.registered() {
		if saidContract(s.raw) {
			t.Fatalf("a node with no contract said one: %s", s.raw)
		}
	}
	if r.c.GuestContractUnsaid() {
		t.Fatal("a node with no contract reports one unsaid")
	}
}

// THE LOOP SAYS THE GUEST CONTRACT ONCE ITS PLANE'S WIRE IS KNOWN, AND THEN REGISTERS NO MORE
// FOR IT (#1555): its first registration says none, the next says it, and the reap reads a node
// that has not said as could-not-tell.
func TestTheLoopSaysItsGuestContractOnceItsPlaneIsKnown(t *testing.T) {
	t.Parallel()

	// A TIER PINNING ITS IMAGE BY DATE, so the plane asks about no image and only the contract
	// can make the node register again.
	r := newImagesRigOf(t, false, "ubuntu-2404-x64@20261106")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	var once sync.Once

	go func() {
		done <- nodeclient.Run(ctx, r.c, &fakeCompute{}, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderFirecracker,
			Architectures: []config.Arch{config.ArchX64}, GuestOS: []config.GuestOS{config.GuestLinux},
			Deployment: deployment, Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond,
			GuestContract: "10",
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

	waitUntil(t, "a registration saying the guest contract", func() bool {
		regs := r.registered()

		return len(regs) >= 2 && saidContract(regs[len(regs)-1].raw)
	})

	if regs := r.registered(); saidContract(regs[0].raw) {
		t.Fatalf("the loop's first registration said the guest contract: %s", regs[0].raw)
	}

	said := len(r.registered())

	r.afterPolls(t, 3)

	if got := len(r.registered()); got != said {
		t.Fatalf("a node that said its guest contract registered %d more times for nothing new", got-said)
	}
}

// A REFUSED CONTRACT IS HELD BACK FOR ITS OWN REGISTRATION ALONE (#1555): a later registration that
// says nothing, here with a controller failed over to, leaves the contract owed again, so the
// loop says it once that controller's wire is known.
func TestARefusedContractIsHeldBackForItsOwnRegistrationAlone(t *testing.T) {
	t.Parallel()

	first, second := newImagesRig(t, false), newImagesRig(t, false)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Targets: []nodeclient.Target{
		{Base: first.srv.URL}, {Base: second.srv.URL},
	}})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	for range 2 {
		if err := c.Register(t.Context(), contractRegistration()); err != nil {
			t.Fatalf("Register with the first controller: %v", err)
		}
	}

	first.strictContract.Store(true)

	if err := c.Register(t.Context(), contractRegistration()); err != nil {
		t.Fatalf("Register refused for the contract: %v", err)
	}
	if c.GuestContractUnsaid() {
		t.Fatal("a contract the first controller refused is owed again at once")
	}

	first.srv.Close()

	if err := c.Register(t.Context(), contractRegistration()); err != nil {
		t.Fatalf("Register with the controller failed over to: %v", err)
	}
	if regs := second.registered(); len(regs) != 1 || saidContract(regs[0].raw) {
		t.Fatalf("the controller failed over to saw %+v, want one registration saying nothing", regs)
	}
	if !c.GuestContractUnsaid() {
		t.Fatal("after a registration that said nothing, the contract is not owed: the first controller's " +
			"refusal outlived the registration it held back")
	}
}

package firecracker

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

// A RUN'S PUBLISH ASKS THE ONE REQUEST ITS OPEN NAMES (#1321), a head read or a push, the push
// naming the repository this jail recorded and never one the open could; the guest's answer is
// handed back unread, and nothing is frozen. A fork whose golden cannot publish, or a branch no
// request takes, is refused before anything is dialled.
func TestAPublishStreamAsksForTheJailsRepository(t *testing.T) {
	t.Parallel()

	for push, want := range map[bool]string{false: "head billet/fix", true: "push billet/fix acme/widgets"} {
		h, g, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

		stream, err := h.p.OpenPublish(t.Context(), theInstance, "billet/fix", push)
		if err != nil {
			t.Fatalf("OpenPublish: %v", err)
		}

		// A GUEST GIVEN NO PUBLISHER refuses the request, which is what this stream hands back.
		got, err := guestcheckout.ReadPublish(stream)
		if err != nil || got.State != guestcheckout.PublishRefused || got.Why != guestcheckout.PublishRequest {
			t.Fatalf("the publish's answer read %+v, %v", got, err)
		}

		_ = stream.Close()

		if requests, frozen := g.asked(); len(requests) != 1 || requests[0] != want || frozen != 0 {
			t.Fatalf("the guest was asked %q and froze %d times, want %q once", requests, frozen, want)
		}

		stillRunning(t, h)
	}

	h, _, launch := secretsHarness(t)

	h.hold.mu.Lock()
	h.hold.revision = guesthold.PublishRevision - 1
	h.hold.mu.Unlock()

	if _, err := launch(aCheckoutSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	g := &fakeCheckoutGuest{report: guestcheckout.Report{State: guestcheckout.Saved}, thawed: make(chan bool, 4),
		jailDir: h.p.jailFor(theInstance).dir()}
	h.p.checkoutDialer = g.dial

	if _, err := h.p.OpenPublish(t.Context(), theInstance, "billet/fix", true); !errors.Is(err,
		provider.ErrGuestCannotPublish) {
		t.Errorf("a fork below the publish's revision was asked to push: %v", err)
	}

	if requests, _ := g.asked(); len(requests) != 0 {
		t.Errorf("a fork that cannot publish was asked %q", requests)
	}

	h, g, _ = checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
	if _, err := h.p.OpenPublish(t.Context(), theInstance, "-x", true); err == nil {
		t.Error("a branch no request takes was asked")
	}

	if requests, _ := g.asked(); len(requests) != 0 {
		t.Errorf("a branch no request takes asked the guest %q", requests)
	}
}

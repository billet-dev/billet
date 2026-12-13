package firecracker

import (
	"bufio"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/provider"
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

// AN OWNER'S START NAMING A NEW CONVERSATION ASKS ITS LINE (#1526), the start's word and the id, of a
// fork whose golden begins one; a fork below the revision that does, or an id no start takes, is
// refused before anything is dialled.
func TestAnAgentStartNamingAConversationAsksItsLine(t *testing.T) {
	t.Parallel()

	const id = "0c9e6a52-4b1f-4e8d-9a3c-7f2d1e5b8a60"

	for restart, want := range map[bool]string{false: "start-agent " + id, true: "restart-agent " + id} {
		h, g, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

		stream, err := h.p.OpenAgentStart(t.Context(), theInstance, restart, id)
		if err != nil {
			t.Fatalf("OpenAgentStart: %v", err)
		}

		// A GUEST GIVEN NO STARTER answers no agent, handed back unread.
		if rep, err := guestcheckout.ReadReport(bufio.NewReader(stream)); err != nil || rep.Why != guestcheckout.WhyNoAgent {
			t.Fatalf("the start's answer read %+v, %v", rep, err)
		}

		_ = stream.Close()

		if requests, frozen := g.asked(); len(requests) != 1 || requests[0] != want || frozen != 0 {
			t.Fatalf("the guest was asked %q and froze %d times, want %q once", requests, frozen, want)
		}
	}

	h, _, launch := secretsHarness(t)

	h.hold.mu.Lock()
	h.hold.revision = guesthold.ConversationRevision - 1
	h.hold.mu.Unlock()

	if _, err := launch(aCheckoutSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	g := &fakeCheckoutGuest{report: guestcheckout.Report{State: guestcheckout.Saved}, thawed: make(chan bool, 4),
		jailDir: h.p.jailFor(theInstance).dir()}
	h.p.checkoutDialer = g.dial

	if _, err := h.p.OpenAgentStart(t.Context(), theInstance, false, id); !errors.Is(err,
		provider.ErrGuestCannotBeginConversation) {
		t.Errorf("a fork below the conversation's revision was asked to begin one: %v", err)
	}

	// THE SAME FORK IS STILL ASKED A START ON ITS OWN CONVERSATION.
	stream, err := h.p.OpenAgentStart(t.Context(), theInstance, false, "")
	if err != nil {
		t.Fatalf("a fork below the conversation's revision was not asked a plain start: %v", err)
	}

	if _, err := guestcheckout.ReadReport(bufio.NewReader(stream)); err != nil {
		t.Fatalf("the plain start's answer: %v", err)
	}

	_ = stream.Close()

	if requests, _ := g.asked(); len(requests) != 1 || requests[0] != guestcheckout.RequestStartAgent {
		t.Errorf("a fork that cannot begin a conversation was asked %q, want the plain start alone", requests)
	}

	h, g, _ = checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
	if _, err := h.p.OpenAgentStart(t.Context(), theInstance, false, "NOT-A-UUID"); err == nil || errors.Is(err, provider.ErrGuestCannotBeginConversation) {
		t.Error("a conversation no start takes was asked")
	}

	if requests, _ := g.asked(); len(requests) != 0 {
		t.Errorf("a conversation no start takes asked the guest %q", requests)
	}
}

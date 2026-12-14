package egress

import (
	"errors"
	"testing"
)

// ANY GUEST WHOSE OWN RULES MAY STILL BE MAIN'S KEEPS BILLET'S RULES AND THE REFUSAL OF A TUNNEL (#2088):
// one an earlier process left that this one has not taken up, and every guest before this host has read
// its tables; and a guest whose drop went in is none, whatever it was written as.
func TestAnyGuestWhoseRulesMayBeMainsIsCounted(t *testing.T) {
	t.Parallel()

	// BEFORE THE TABLES ARE READ, any guest may be.
	if h := aHost(t, newFakeNft()); !h.AnyRoutedByMain() {
		t.Error("a host that has not read its tables says no guest's rules may be main's")
	}

	// ONE AN EARLIER PROCESS LEFT, not yet taken up.
	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	h.mu.Lock()
	h.foundOnStart["billet-found"] = &attached{Attachment: Attachment{Key: "billet-found", Kind: Routed}}
	h.mu.Unlock()

	if !h.AnyRoutedByMain() {
		t.Error("a routed guest an earlier process left is not counted")
	}

	h.mu.Lock()
	delete(h.foundOnStart, "billet-found")
	h.foundOnStart["billet-bridge"] = &attached{Attachment: Attachment{Key: "billet-bridge", Kind: BridgePort}}
	h.mu.Unlock()

	if h.AnyRoutedByMain() {
		t.Error("a bridge guest an earlier process left is counted")
	}

	// ONE WRITTEN NARROWED, then closed by its drop.
	h.SetRoutedByMain(true)

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	if !h.AnyRoutedByMain() {
		t.Fatal("a guest written narrowed is not counted")
	}

	h.mu.Lock()
	a := h.live[guestKey]
	h.mu.Unlock()

	h.closeLive(t.Context(), a, errors.New("a test's close"), false)

	if !a.closedByUs {
		t.Fatal("the close's drop did not go in")
	}

	if h.AnyRoutedByMain() {
		t.Error("a guest whose drop went in is still counted")
	}
}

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

	// ONE FIRST FOUND ON A BRIDGE, ALSO DISPATCHED FROM A ROUTED INTERFACE: counted by what it holds, not
	// its first kind.
	h.mu.Lock()
	delete(h.foundOnStart, "billet-bridge")
	h.bookFoundLocked(&attached{
		Attachment: Attachment{Key: "billet-both", Kind: BridgePort},
		dispatches: []closeTarget{{"tap7", BridgePort}, {"bw-9", Routed}},
	})
	h.mu.Unlock()

	if !h.AnyRoutedByMain() {
		t.Error("a guest an earlier process left on a routed interface beside a bridge's is not counted")
	}

	h.mu.Lock()
	delete(h.foundOnStart, "billet-both")
	h.mu.Unlock()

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

// A LOST GUEST CARRIES WHAT THE ENTRY IT REPLACES MAY HAVE LEFT MAIN'S (#2088), and lets go of it only
// once its drop went in on every interface it is closed on.
func TestALostGuestCarriesWhatItReplacesMayHaveLeftMains(t *testing.T) {
	t.Parallel()

	for _, dropsGoIn := range []bool{false, true} {
		f := newFakeNft()
		h := vpnHost(t, f, provedRules)

		h.mu.Lock()
		h.bookFoundLocked(&attached{Attachment: Attachment{Key: guestKey, Interface: "bw-7", Kind: Routed}})
		h.mu.Unlock()

		if !dropsGoIn {
			f.mu.Lock()
			f.refuse = func(string, []string) error { return errors.New("nft: exit status 1") }
			f.mu.Unlock()
		}

		h.lifecycle.Lock()
		h.lose(t.Context(), &attached{Attachment: Attachment{Key: guestKey, Interface: "bw-7", Kind: Routed}},
			loss{why: errors.New("a test's loss")})
		h.lifecycle.Unlock()

		if got := h.AnyRoutedByMain(); got == dropsGoIn {
			t.Errorf("its drops in %v: AnyRoutedByMain says %v", dropsGoIn, got)
		}
	}
}

// A GUEST SERVED AGAIN AS A BRIDGE PORT THAT KEPT WHAT ITS ROUTED DISPATCH MAY HAVE LEFT IS COUNTED
// (#2088): once a mixed entry is taken up, its first kind is a bridge port's, and only the bit says that a
// routed chain of its may still be main's.
func TestAServedGuestThatMayHaveLeftMainsIsCountedWhateverItsFirstKind(t *testing.T) {
	t.Parallel()

	h := aHost(t, newFakeNft())
	h.Prepare(t.Context())

	if h.AnyRoutedByMain() || h.AnyRouted() {
		t.Fatal("an empty host counts a guest")
	}

	h.mu.Lock()
	h.live["billet-both"] = &attached{Attachment: Attachment{Key: "billet-both", Kind: BridgePort}, mayByMain: true}
	h.mu.Unlock()

	if !h.AnyRoutedByMain() || !h.AnyRouted() {
		t.Errorf("a served bridge port that may have left a routed chain main's is counted %v, %v",
			h.AnyRoutedByMain(), h.AnyRouted())
	}

	h.mu.Lock()
	delete(h.live, "billet-both")
	h.mu.Unlock()
}

package egress

import (
	"errors"
	"strings"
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

// AN OPEN ROUTED GUEST (A RUNNER'S FORK) ROUTED BY MAIN MARKS ALL BUT ITS DNS ITSELF (#2088), so its way by
// main needs nothing of the host's table; routed by the host it marks nothing.
func TestAnOpenRoutedGuestRoutedByMainMarksItself(t *testing.T) {
	t.Parallel()

	for _, routed := range []bool{true, false} {
		f := newFakeNft()
		h := vpnHost(t, f, provedRules)
		h.SetRoutedByMain(routed)

		if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
			t.Fatal(err)
		}

		script := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)

		dns := strings.Index(script, "th dport 53 meta mark set 0xb1e7")
		mark := strings.Index(script, "meta mark 0 meta mark set 0xb1e90000")

		if routed && (dns < 0 || mark < dns) {
			t.Errorf("an open guest routed by main does not mark all but its DNS after it:\n%s", script)
		}

		if !routed && mark >= 0 {
			t.Errorf("an open guest routed by the host marks:\n%s", script)
		}

		if got := h.AnyRoutedByMain(); got != routed {
			t.Errorf("routed by main %v: AnyRoutedByMain says %v", routed, got)
		}
	}
}

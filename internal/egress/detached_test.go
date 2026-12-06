package egress

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A GUEST DETACHED WHILE NOTHING OF IT WAS BOOKED HAS ENDED, WHATEVER AN INVENTORY TAKEN BEFORE ITS DETACH
// SAYS (#1483): a sweep whose List showed it running, on an interface a launch has since been given, closes
// nothing for it there and restores nothing; its record, which cannot be read, is settled as a gone guest's,
// taken away once the kernel's marks can be read and none is held for it, and kept while one is.
func TestADetachedGuestIsNeverClosedOnAStaleInventorysWord(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name    string
		orphan  bool
		removed bool
	}{
		{"nothing held for it", false, true},
		{"a mark the kernel holds for it", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := preparedHost(t, f)

			if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(h.stateDir, guestKey+recordSuffix)
			if err := os.WriteFile(path, []byte("not a record"), 0o600); err != nil {
				t.Fatal(err)
			}

			if c.orphan {
				h.mu.Lock()
				h.orphanMarks[guestKey] = 0xb1e70007
				h.mu.Unlock()
			}

			h.Detach(t.Context(), guestKey)

			before := len(f.allScripts())

			// THE INVENTORY WAS TAKEN BEFORE THE DETACH: it shows the guest running, on its tap, which an
			// unwatched launch has since been given and booked nothing on.
			h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true},
				map[string]Running{guestKey: {Interface: guestTap, Kind: BridgePort}})

			if got := f.allScripts()[before:]; len(got) != 0 {
				t.Fatalf("a stale inventory's word wrote %q for a guest that was detached", got)
			}

			if _, held := h.live[guestKey]; held {
				t.Fatal("a detached guest was booked again on a stale inventory's word")
			}

			_, err := os.Stat(path)
			if removed := errors.Is(err, os.ErrNotExist); removed != c.removed {
				t.Fatalf("its record removed %t, want %t (%v)", removed, c.removed, err)
			}

			if _, marked := h.detachedKeys[guestKey]; marked == c.removed {
				t.Fatalf("still marked detached: %t, want %t", marked, !c.removed)
			}

			// ATTACHED AGAIN, IT IS NO GUEST THAT HAS GONE.
			if err := h.Attach(t.Context(), aGuest(), nil); err != nil {
				t.Fatal(err)
			}

			if _, marked := h.detachedKeys[guestKey]; marked {
				t.Fatal("a guest attached again is still marked detached")
			}
		})
	}
}

// A DETACHED GUEST'S RECORD STAYS WHILE THE MARKS ARE UNKNOWN (#1488): what the kernel holds of it under a mark
// an unread map keeps is named by nothing else.
func TestADetachedGuestsRecordStaysWhileTheMarksAreUnknown(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	refuseListing(f, "list map bridge billet_egress replies")

	h := aHost(t, f)
	h.Prepare(t.Context())

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(h.stateDir, guestKey+recordSuffix)
	if err := os.WriteFile(path, []byte("not a record"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Detach(t.Context(), guestKey)
	h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true},
		map[string]Running{guestKey: {Interface: guestTap, Kind: BridgePort}})

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a detached guest's record went while the marks were unknown: %v", err)
	}

	if _, held := h.live[guestKey]; held {
		t.Fatal("a detached guest was booked on a stale inventory's word")
	}
}

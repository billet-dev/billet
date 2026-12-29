package egress

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// deviceGone has the kernel say from now on that no device holds any interface, as once a guest's was removed.
func deviceGone(h *Host) {
	h.linkPresent = func(string) (bool, error) { return false, nil }
}

// leftOfAGuest stages each thing that an earlier process can leave of a guest, on guestTap.
var leftOfAGuest = map[string]func(*testing.T, *fakeNft, *Host){
	"its rules": func(t *testing.T, f *fakeNft, h *Host) {
		t.Helper()
		aFoundGuest(f, 0xb1e70009)
		keepFile(t, h, aGuest(), listed(t, "first.example", "198.51.100.0/24"))
		h.Prepare(t.Context())
		f.denyHeld = true
	},
	"its drop, for it is lost": func(t *testing.T, f *fakeNft, h *Host) {
		t.Helper()
		h.Prepare(t.Context())
		keepFile(t, h, aGuest(), listed(t, "first.example", "198.51.100.0/24"))
		failInstalls(f)
		closedTables(t, f, guestTap)
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if a := h.live[guestKey]; a == nil || !a.lost {
			t.Fatalf("not lost: %+v", a)
		}
	},
	"its record alone": func(t *testing.T, _ *fakeNft, h *Host) {
		t.Helper()
		h.Prepare(t.Context())
		keepFile(t, h, aGuest(), listed(t, "first.example", "198.51.100.0/24"))
	},
}

// WHAT AN EARLIER PROCESS LEFT OF A GUEST STAYS WHILE A DEVICE HOLDS ITS INTERFACE, or may, whatever the inventory says:
// found with its rules, lost, or with its record alone.
func TestWhatIsLeftOfAGuestStaysWhileADeviceHoldsItsInterface(t *testing.T) {
	t.Parallel()

	device := map[string]struct {
		present bool
		err     error
		stays   bool
	}{
		"there":          {present: true, stays: true},
		"could not tell": {err: errors.New("netlink: device or resource busy"), stays: true},
		"gone":           {},
	}

	for left, leave := range leftOfAGuest {
		for of, tc := range device {
			t.Run(left+", its device "+of, func(t *testing.T) {
				t.Parallel()

				f := newFakeNft()
				h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return tc.present, tc.err }))
				leave(t, f, h)

				before := len(f.allScripts())

				h.Reconcile(t.Context(), map[string]bool{})

				for _, s := range f.allScripts()[before:] {
					if tc.stays && strings.Contains(s, "delete chain bridge billet_egress job_"+guestKey) {
						t.Errorf("its rules were taken off:\n%s", s)
					}
				}

				_, err := h.readFile(guestKey)
				if tc.stays && err != nil {
					t.Errorf("its record is gone: %v", err)
				}

				if !tc.stays && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("its record is still there: %v", err)
				}
			})
		}
	}
}

// AN INTERFACE THAT ANOTHER GUEST HERE HOLDS BY NOW keeps nothing of the one that had it before.
func TestAnInterfaceGivenToAnotherGuestKeepsNothingOfTheFirst(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	other := aGuest()
	other.Key = "billet-another"

	if err := h.Attach(t.Context(), other, listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	keepFile(t, h, aGuest(), listed(t, "example.com"))

	h.Reconcile(t.Context(), map[string]bool{other.Key: true})

	if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record of the guest that had it is still there: %v", err)
	}
}

// allowInstalls ends failInstalls.
func allowInstalls(f *fakeNft) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.refuse = nil
}

// WHAT STAYS FOR ITS DEVICE IS NOT IN A LATER GUEST'S WAY: one given the interface has its own list there and nothing of
// the first one's, and the next sweep leaves the later one's alone.
func TestAGuestGivenAKeptInterfaceHasItsOwnListAlone(t *testing.T) {
	t.Parallel()

	for left, leave := range leftOfAGuest {
		t.Run(left, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)
			leave(t, f, h)
			allowInstalls(f)
			h.Reconcile(t.Context(), map[string]bool{})

			if _, err := h.readFile(guestKey); err != nil {
				t.Fatalf("nothing of the first guest stayed, so this proves nothing: %v", err)
			}

			before := len(f.allScripts())

			later := aGuest()
			later.Key, later.Made = "billet-fedcba9876543210", true

			if err := h.Attach(t.Context(), later, listed(t, "later.example", "203.0.113.0/24")); err != nil {
				t.Fatalf("a guest given the interface was refused: %v", err)
			}

			written := strings.Join(f.allScripts()[before:], "\n")

			if !strings.Contains(written, "203.0.113.0/24") || strings.Contains(written, "198.51.100.0/24") {
				t.Errorf("its list is not its own alone:\n%s", written)
			}

			if left != "its record alone" && !strings.Contains(written, "delete chain bridge billet_egress job_"+guestKey) {
				t.Errorf("the first guest's rules stayed beside it:\n%s", written)
			}

			before = len(f.allScripts())

			h.Reconcile(t.Context(), map[string]bool{later.Key: true})

			for _, s := range f.allScripts()[before:] {
				if strings.Contains(s, "delete chain bridge billet_egress job_"+later.Key) {
					t.Errorf("the sweep took the later guest's rules off:\n%s", s)
				}
			}

			if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the first guest's record is still there: %v", err)
			}

			if h.live[later.Key] == nil || h.byIface[guestTap] != later.Key || len(h.foundOnStart) != 0 {
				t.Errorf("the interface is booked to %q, with %d found", h.byIface[guestTap], len(h.foundOnStart))
			}
		})
	}
}

// A DEVICE THAT NEVER GOES FILLS NOTHING UP, however many sweeps find it, and the first sweep after it went takes all of
// it off.
func TestADeviceThatNeverGoesFillsNothingUp(t *testing.T) {
	t.Parallel()

	for left, leave := range leftOfAGuest {
		t.Run(left, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)
			leave(t, f, h)
			h.Reconcile(t.Context(), map[string]bool{})

			kept := func() [8]int {
				h.mu.Lock()
				defer h.mu.Unlock()

				files, err := os.ReadDir(h.stateDir)
				if err != nil {
					t.Fatal(err)
				}

				return [8]int{len(h.live), len(h.foundOnStart), len(h.byIface), len(h.slots), len(h.unrestored),
					len(h.detachedKeys), len(h.orphanMarks), len(files)}
			}

			first, scripts := kept(), len(f.allScripts())

			for range 50 {
				h.Reconcile(t.Context(), map[string]bool{})
			}

			if again := kept(); again != first {
				t.Errorf("50 sweeps on, this node holds %v, and held %v after the first", again, first)
			}

			if n := len(f.allScripts()) - scripts; n != 0 {
				t.Errorf("50 sweeps wrote to the kernel's tables %d times", n)
			}

			deviceGone(h)
			h.Reconcile(t.Context(), map[string]bool{})

			if held := kept(); held != [8]int{} {
				t.Errorf("once its device had gone, this node still holds %v", held)
			}

			if left != "its record alone" {
				scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)
			}
		})
	}
}

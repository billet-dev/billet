package egress

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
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

			if _, err := h.readFile(guestKey); err != nil || (left != "its record alone" && first[2] == 0) {
				t.Fatalf("nothing of it stayed, so this proves nothing: %v, %v", first, err)
			}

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

			if after := strings.Join(f.allScripts()[scripts:], "\n"); left != "its record alone" &&
				!strings.Contains(after, "delete chain bridge billet_egress job_"+guestKey) {
				t.Errorf("its rules did not come off once its device had gone:\n%s", after)
			}
		})
	}
}

// AN INTERFACE THE INVENTORY NAMES FOR ANOTHER GUEST IS THAT GUEST'S, though nothing here is booked on it: a device there
// keeps nothing of the one that had it before.
func TestAnInterfaceTheInventoryNamesForAnotherKeepsNothingOfTheFirst(t *testing.T) {
	t.Parallel()

	for left, leave := range leftOfAGuest {
		t.Run(left, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)
			leave(t, f, h)

			const other = "billet-another"

			h.ReconcileNamed(t.Context(), map[string]bool{other: true},
				map[string]Running{other: {Interface: guestTap, Kind: BridgePort}})

			if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record of the guest that had it is still there: %v", err)
			}

			// AND ITS OWN NAME THERE IS NO OTHER'S.
			h = aHost(t, newFakeNft())
			h.Prepare(t.Context())
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.ReconcileNamed(t.Context(), map[string]bool{},
				map[string]Running{guestKey: {Interface: guestTap, Kind: BridgePort}})

			if _, err := h.readFile(guestKey); err != nil {
				t.Errorf("the record of a guest whose device is there is gone: %v", err)
			}
		})
	}
}

// A LOST GUEST THIS NODE HAS NO RECORD OF IS NOT KEPT CLOSED BY WRITING ITS DROP AGAIN once no inventory shows it: its
// interface may be another node's guest's by now. What the kernel holds of it stays as found.
func TestALostGuestWithNoRecordIsNotClosedAgainOnAnothersDevice(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	leftOfAGuest["its drop, for it is lost"](t, f, h)
	allowInstalls(f)

	if err := os.Remove(filepath.Join(h.stateDir, guestKey+recordSuffix)); err != nil {
		t.Fatal(err)
	}

	// ITS DROP IS GONE FROM THE KERNEL, so whoever tends it would write it again.
	f.mu.Lock()
	f.tableListing = nil
	f.mu.Unlock()

	before := len(f.allScripts())
	h.Reconcile(t.Context(), map[string]bool{})

	for _, s := range f.allScripts()[before:] {
		if strings.Contains(s, guestTap) {
			t.Errorf("the sweep wrote to the interface of a guest it has no record of:\n%s", s)
		}
	}

	if h.live[guestKey] != nil || h.foundOnStart[guestKey] == nil {
		t.Errorf("it is not back among what was found: live %v", h.live[guestKey])
	}
}

// A LOST GUEST KEPT FOR ONE INTERFACE IS NOT CLOSED AGAIN ON ANOTHER of its, once the inventory names that for a guest
// that runs.
func TestALostGuestIsNotClosedAgainWhereAnotherRuns(t *testing.T) {
	t.Parallel()

	const (
		other  = "billet-another"
		second = "bt-another"
	)

	for name, named := range map[string]map[string]Running{
		"another runs there": {other: {Interface: second, Kind: BridgePort}},
		"none is named":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)
			leftOfAGuest["its drop, for it is lost"](t, f, h)

			h.mu.Lock()
			a := h.live[guestKey]
			a.also = append(a.also, second)
			a.closeOn = append(a.closeOn, closeTarget{second, BridgePort})
			h.byIface[second] = guestKey
			h.mu.Unlock()

			// NOTHING OF ITS DROP IS IN THE KERNEL, so all of it is written again.
			f.mu.Lock()
			f.tableListing = nil
			f.mu.Unlock()

			before := len(f.allScripts())
			h.ReconcileNamed(t.Context(), map[string]bool{other: named != nil}, named)

			written := strings.Join(f.allScripts()[before:], "\n")
			if !strings.Contains(written, `"`+guestTap+`"`) {
				t.Errorf("it is not closed again on its own interface:\n%s", written)
			}

			if there := strings.Contains(written, `"`+second+`"`); there != (named == nil) {
				t.Errorf("its drop was written on the second interface %v:\n%s", there, written)
			}
		})
	}
}

// AN END OWED GOES ONCE NOTHING KEEPS ITS GUEST FOR A DEVICE, though a record that cannot be read stays.
func TestAnOwedEndDoesNotStayForARecordAlone(t *testing.T) {
	t.Parallel()

	h := preparedHost(t, newFakeNft())
	record, marker := filepath.Join(h.stateDir, guestKey+recordSuffix), filepath.Join(h.stateDir, guestKey+endSuffix)

	for _, file := range []string{record, marker} {
		if err := os.WriteFile(file, []byte("not a record"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	h.mu.Lock()
	h.orphanMarks[guestKey] = 0xb1e70009
	h.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{})

	if _, err := os.Stat(record); err != nil {
		t.Fatalf("its record went, so this proves nothing: %v", err)
	}

	if got := h.Ending(); len(got) != 0 {
		t.Errorf("Ending() = %v for a guest that has gone", got)
	}
}

// WHAT IS KEPT FOR ITS DEVICE CHANGES NO REPORT AND KEEPS THE END ITS JOB IS OWED.
func TestARecordKeptForItsDeviceKeepsItsReportAndItsOwedEnd(t *testing.T) {
	t.Parallel()

	h := preparedHost(t, newFakeNft())
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.keep(guestKey, Record{Listed: true})

	marker := filepath.Join(h.stateDir, guestKey+endSuffix)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	h.Reconcile(t.Context(), map[string]bool{})
	h.Detach(t.Context(), guestKey)

	if rec, ok := h.Take(guestKey); !ok || !rec.Listed || rec.Incomplete {
		t.Errorf("its report was replaced: %+v, %t", rec, ok)
	}

	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the end its job is owed went while its record stayed: %v", err)
	}

	deviceGone(h)
	h.Reconcile(t.Context(), map[string]bool{})

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the end it was owed outlived it: %v", err)
	}
}

// IT IS SAID ONCE, not at every sweep.
func TestAGuestKeptForItsDeviceIsSaidOnce(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	h := preparedHost(t, newFakeNft())
	h.log = slog.New(slog.NewTextHandler(&out, nil))
	keepFile(t, h, aGuest(), listed(t, "example.com"))

	for range 5 {
		h.Reconcile(t.Context(), map[string]bool{})
	}

	if n := strings.Count(out.String(), "whose interface a device still holds"); n != 1 {
		t.Errorf("said %d times in 5 sweeps", n)
	}
}

// RULES THAT WOULD NOT COME OFF ON A DEVICE'S ABSENCE COME OFF LATER ONLY ON THE SAME PROOF, for the device can be back by
// then: of a guest this process served for an earlier one, of one it only found, and of one it lost.
func TestAFailedRemovalLooksForTheDeviceAgain(t *testing.T) {
	t.Parallel()

	const removal = "delete chain bridge billet_egress job_" + guestKey

	for name, leave := range map[string]func(t *testing.T, f *fakeNft, h *Host){
		"served": func(t *testing.T, f *fakeNft, h *Host) {
			t.Helper()

			aFoundGuest(f, 0xb1e70009)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())
			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			if a := h.live[guestKey]; a == nil || a.lost {
				t.Fatalf("live = %+v, want it served, so this proves nothing", a)
			}
		},
		"found": func(t *testing.T, f *fakeNft, h *Host) {
			t.Helper()

			aFoundGuest(f, 0xb1e70009)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())
		},
		"lost": leftOfAGuest["its drop, for it is lost"],
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			present := true
			h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return present, nil }))
			leave(t, f, h)

			before, tried, fails := f.refuse, 0, true
			refuse := func(script string, args []string) error {
				if strings.Contains(script, removal) {
					tried++

					if fails {
						return errors.New("signal: killed")
					}
				}

				if before != nil {
					return before(script, args)
				}

				return nil
			}

			// asked is how many removals a sweep that does not show it asks for.
			asked := func() int {
				tried = 0
				h.Reconcile(t.Context(), map[string]bool{})

				return tried
			}

			f.mu.Lock()
			f.refuse = refuse
			f.mu.Unlock()

			present = false

			if asked() == 0 || h.foundOnStart[guestKey] == nil {
				t.Fatalf("its removal was not tried and kept for later, so this proves nothing: %+v", h.foundOnStart)
			}

			// IT FAILS A SECOND TIME, and is still for later.
			if asked() == 0 {
				t.Error("its removal was not tried again")
			}

			present = true

			if n := asked(); n != 0 {
				t.Errorf("%d removals were asked for though its device is back", n)
			}

			if own, err := h.recordOf(guestKey); err != nil || !own {
				t.Errorf("its record went though its device is back: %v, %v", own, err)
			}

			present, fails = false, false

			if asked() == 0 || h.foundOnStart[guestKey] != nil {
				t.Error("its rules stayed once no device held its interface")
			}
		})
	}
}

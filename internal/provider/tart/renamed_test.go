package tart

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// leased plants a VM of this deployment as a launch leaves one, with its lease's file, or none where lease is empty.
func (s *stub) leased(t *testing.T, name, state, lease string) {
	t.Helper()

	s.vm(t, name, state, testOwner)

	if lease == "" {
		return
	}

	if err := os.WriteFile(filepath.Join(s.home, "vms", name, leaseMarker), []byte(lease+"\n"), 0o600); err != nil {
		t.Fatalf("lease file of %s: %v", name, err)
	}
}

func TestLaunchWritesTheLeaseBesideTheOwner(t *testing.T) {
	s := newStub(t)
	p := newProvider(t, s)

	if _, err := p.Launch(t.Context(), validSpec("billet-lease1")); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if lease, err := p.leaseIn("billet-lease1"); err != nil || lease != "lease1" {
		t.Errorf("leaseIn = %q, %v, want lease1", lease, err)
	}

	if started, err := p.startedVMs(); err != nil || !started["billet-lease1"] {
		t.Errorf("startedVMs = %v, %v, want the VM that the launch saw running", started, err)
	}

	// AN OLDER BILLET READS THE OWNER'S FILE WHOLE, so it holds the deployment's id and nothing else.
	raw, err := os.ReadFile(filepath.Join(s.home, "vms", "billet-lease1", ownerMarker))
	if err != nil || string(raw) != testOwner+"\n" {
		t.Errorf("the owner's file = %q, %v, want the deployment id alone", raw, err)
	}
}

// A VM SOMEBODY RENAMED WHILE IT RUNS IS STILL ITS LEASE'S: named by the list as one that may run, and no lookup or
// destroy of it says that it is gone.
func TestARenamedVMThatMayRunIsNeverGone(t *testing.T) {
	for name, tc := range map[string]struct{ now, state string }{
		"running":                   {"mine", "running"},
		"suspended":                 {"mine", "suspended"},
		"in a state unknown here":   {"mine", "hibernating"},
		"under a staging name":      {"mine" + stagingSuffix, "running"},
		"under a probe's name":      {probePrefix + testOwner + "-abc", "running"},
		"under another lease's own": {"billet-lease2", "running"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t)
			s.leased(t, tc.now, tc.state, "lease1")
			s.leased(t, "billet-other", "running", "other")

			p := newProvider(t, s)

			listed, err := p.List(t.Context())

			unproved, err := provider.SplitUnproved(err)
			if err != nil {
				t.Fatalf("List: %v", err)
			}

			if len(listed) != 1 || listed[0].Name != "billet-other" {
				t.Errorf("List = %+v, want billet-other alone", listed)
			}

			why := unproved["billet-lease1"]
			if len(unproved) != 1 || !errors.Is(why, provider.ErrMayRun) || !strings.Contains(why.Error(), tc.now) {
				t.Errorf("unproved = %v, want billet-lease1 as one that may run, called %s", unproved, tc.now)
			}

			if _, ok, err := p.Find(t.Context(), "billet-lease1"); ok || !errors.Is(err, provider.ErrMayRun) {
				t.Errorf("Find = %v, %v, want an error saying that it may run", ok, err)
			}

			got, err := p.Destroy(t.Context(), "billet-lease1")
			if got != provider.TeardownRequested || !errors.Is(err, provider.ErrMayRun) {
				t.Errorf("Destroy = %v, %v, want no proof and an error saying that it may run", got, err)
			}

			if _, err := p.Launch(t.Context(), validSpec("billet-lease1")); !errors.Is(err, provider.ErrMayRun) {
				t.Errorf("Launch = %v, want a refusal of a second VM for the lease", err)
			}

			// THE OTHERS ARE ANSWERED FOR as before.
			if _, ok, err := p.Find(t.Context(), "billet-other"); !ok || err != nil {
				t.Errorf("Find of another = %v, %v, want it found", ok, err)
			}

			if _, ok, err := p.Find(t.Context(), "billet-nothing"); ok || err != nil {
				t.Errorf("Find of nothing = %v, %v, want none", ok, err)
			}

			if !s.dirExists(tc.now) {
				t.Error("the renamed VM is gone")
			}
		})
	}
}

// A RENAMED VM THAT IS STOPPED RUNS NOTHING, the same proof a destroy takes, so its lease's room is let go. The VM is
// left to whoever renamed it.
func TestARenamedVMThatIsStoppedHoldsNothing(t *testing.T) {
	for name, lease := range map[string]string{"with its lease": "lease1", "of an older billet": ""} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t)
			s.leased(t, "kept", "stopped", lease)

			p := newProvider(t, s)

			if listed, err := p.List(t.Context()); err != nil || len(listed) != 0 {
				t.Errorf("List = %+v, %v, want nothing", listed, err)
			}

			if _, ok, err := p.Find(t.Context(), "billet-lease1"); ok || err != nil {
				t.Errorf("Find = %v, %v, want none", ok, err)
			}

			if got, err := p.Destroy(t.Context(), "billet-lease1"); err != nil || got != provider.TeardownStopped {
				t.Errorf("Destroy = %v, %v, want stopped", got, err)
			}

			if !s.dirExists("kept") {
				t.Error("the VM somebody kept was deleted")
			}
		})
	}
}

// A VM AN OLDER BILLET MADE HAS NO LEASE'S FILE. Renamed, it may be any lease's, so none is said to be gone while it is
// there; a new launch is no such question.
func TestARenamedVMWithNoLeaseIsCannotTell(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, s *stub){
		"no lease's file": func(t *testing.T, s *stub) {
			t.Helper()
			s.leased(t, "mine", "running", "")
		},
		"an empty one": func(t *testing.T, s *stub) {
			t.Helper()
			s.leased(t, "mine", "running", "")
			if err := os.WriteFile(filepath.Join(s.home, "vms", "mine", leaseMarker), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"an owner's file that cannot be read": func(t *testing.T, s *stub) {
			t.Helper()
			s.vm(t, "mine", "running", "not an id")
		},
		"that beside a lease's file": func(t *testing.T, s *stub) {
			t.Helper()
			s.leased(t, "mine", "running", "lease1")
			s.vm(t, "mine", "running", "not an id")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t)
			plant(t, s)
			s.leased(t, "billet-old", "running", "")

			p := newProvider(t, s)

			listed, err := p.List(t.Context())
			if err != nil || len(listed) != 1 || listed[0].Name != "billet-old" {
				t.Errorf("List = %+v, %v, want the older VM under its own name", listed, err)
			}

			if _, ok, err := p.Find(t.Context(), "billet-old"); !ok || err != nil {
				t.Errorf("Find of the older VM = %v, %v, want it found", ok, err)
			}

			_, ok, err := p.Find(t.Context(), "billet-lease1")
			if ok || !errors.Is(err, errUnknownLease) || errors.Is(err, provider.ErrMayRun) {
				t.Errorf("Find = %v, %v, want that it cannot be told", ok, err)
			}

			if got, err := p.Destroy(t.Context(), "billet-lease1"); got != provider.TeardownRequested ||
				!errors.Is(err, errUnknownLease) {
				t.Errorf("Destroy = %v, %v, want that it cannot be told", got, err)
			}

			if _, err := p.Launch(t.Context(), validSpec("billet-lease1")); err != nil {
				t.Errorf("Launch = %v, want a new lease's VM started", err)
			}
		})
	}
}

// WHAT IS NOT A RENAMED VM OF THIS DEPLOYMENT'S LEAVES EVERY ANSWER AS IT WAS.
func TestOtherVMsLeaveALookupAlone(t *testing.T) {
	s := newStub(t)
	s.vm(t, "operators-own", "running", "")
	s.vm(t, "theirs", "running", foreignOwner)
	s.leased(t, probePrefix+testOwner+"-abc", "running", "")
	s.leased(t, basePrefix+testOwner+"-abc-1", "stopped", "")
	s.leased(t, "billet-lease9"+stagingSuffix, "stopped", "lease9")

	p := newProvider(t, s)

	if listed, err := p.List(t.Context()); err != nil || len(listed) != 0 {
		t.Errorf("List = %+v, %v, want nothing", listed, err)
	}

	if _, ok, err := p.Find(t.Context(), "billet-lease1"); ok || err != nil {
		t.Errorf("Find = %v, %v, want none", ok, err)
	}
}

// A RENAMED VM THAT TART'S LIST LEAVES OUT may run all the same: one renamed while the list was read is in it under
// neither name.
func TestARenamedVMTheListLeavesOutIsNotGone(t *testing.T) {
	s := newStub(t)
	s.leased(t, "mine", "running", "lease1")

	if err := os.WriteFile(s.listLies, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := newProvider(t, s)

	if _, ok, err := p.Find(t.Context(), "billet-lease1"); ok || !errors.Is(err, provider.ErrMayRun) {
		t.Errorf("Find = %v, %v, want that it may run", ok, err)
	}
}

// ANOTHER LEASE'S VM UNDER THIS LEASE'S NAME is never ended for it.
func TestDestroyLeavesAnotherLeasesVMUnderItsName(t *testing.T) {
	s := newStub(t)
	s.leased(t, "billet-lease2", "running", "lease1")

	p := newProvider(t, s)

	if _, ok, err := p.Find(t.Context(), "billet-lease2"); ok || err == nil || !strings.Contains(err.Error(), "lease1") {
		t.Errorf("Find = %v, %v, want an error naming whose VM it is", ok, err)
	}

	got, err := p.Destroy(t.Context(), "billet-lease2")
	if got != provider.TeardownRequested || err == nil || !strings.Contains(err.Error(), "lease1") {
		t.Errorf("Destroy = %v, %v, want a refusal naming whose VM it is", got, err)
	}

	if argv := s.argv(t); strings.Contains(argv, "stop ") || strings.Contains(argv, "delete ") {
		t.Errorf("a refused destroy still ran commands:\n%s", argv)
	}
}

// ENDED IS SAID ONLY OF A VM THAT WAS STARTED AND THAT TART SAYS IS STOPPED.
func TestAStoppedVMHasEndedOnceItWasStarted(t *testing.T) {
	for name, tc := range map[string]struct {
		state   string
		started bool
		want    bool
	}{
		"stopped after a start": {"stopped", true, true},
		"never started":         {"stopped", false, false},
		"running":               {"running", true, false},
		"suspended":             {"suspended", true, false},
		"unknown":               {"hibernating", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t)
			s.leased(t, "billet-lease1", tc.state, "lease1")

			p := newProvider(t, s)

			if tc.started {
				if err := p.writeMarker("billet-lease1", startedMarker, "started"); err != nil {
					t.Fatal(err)
				}
			}

			inst, ok, err := p.Find(t.Context(), "billet-lease1")
			if err != nil || !ok {
				t.Fatalf("Find = %v, %v", ok, err)
			}

			if inst.Ended != tc.want {
				t.Errorf("Ended = %v, want %v", inst.Ended, tc.want)
			}
		})
	}
}

// A VM THAT STARTED AFTER TART LISTED IT is stopped in that list and has not ended.
func TestAVMStartedSinceTheListHasNotEnded(t *testing.T) {
	s := newStub(t)
	s.leased(t, "billet-lease1", "stopped", "lease1")

	p := newProvider(t, s)

	late := filepath.Join(t.TempDir(), "tart")
	writeExecutable(t, late, "#!/bin/sh\n'"+p.tart+"' \"$@\"\nr=$?\nif [ \"$1\" = list ]; then echo started > '"+
		filepath.Join(s.home, "vms", "billet-lease1", startedMarker)+"'; fi\nexit $r\n")
	p.tart = late

	for i, want := range []bool{false, true} {
		if inst, ok, err := p.Find(t.Context(), "billet-lease1"); err != nil || !ok || inst.Ended != want {
			t.Fatalf("lookup %d = %+v, %v, %v, want Ended %v", i, inst, ok, err, want)
		}
	}
}

// A LEASE'S FILE THAT CANNOT BE READ UNDER BILLET'S OWN NAME stops the list, as an owner's file does.
func TestListRefusesALeaseNamedVMWhoseLeaseCannotBeRead(t *testing.T) {
	for name, holds := range map[string]string{"no lease": "not a lease\n", "nothing": "", "a path": "../x\n"} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t)
			s.vm(t, "billet-lease1", "running", testOwner)

			if err := os.WriteFile(filepath.Join(s.home, "vms", "billet-lease1", leaseMarker), []byte(holds), 0o600); err != nil {
				t.Fatal(err)
			}

			p := newProvider(t, s)

			_, err := p.List(t.Context())
			if err == nil || !strings.Contains(err.Error(), "which lease it was launched for") {
				t.Errorf("List = %v, want a refusal naming the lease's file", err)
			}

			got, err := p.Destroy(t.Context(), "billet-lease1")
			if got != provider.TeardownRequested || err == nil || !strings.Contains(err.Error(), "does not hold a lease") {
				t.Errorf("Destroy = %v, %v, want a refusal", got, err)
			}
		})
	}
}

// A CLONE OF A SUSPENDED IMAGE that a killed launch left has the image's saved state, and was never launched either.
func TestASuspendedStagingCloneHoldsNoLease(t *testing.T) {
	s := newStub(t)
	s.leased(t, "billet-lease1"+stagingSuffix, "suspended", "lease1")

	p := newProvider(t, s)

	if listed, err := p.List(t.Context()); err != nil || len(listed) != 0 {
		t.Errorf("List = %+v, %v, want nothing", listed, err)
	}

	if _, err := p.Launch(t.Context(), validSpec("billet-lease1")); err != nil {
		t.Errorf("Launch = %v, want the clone cleared and the lease's VM started", err)
	}
}

// moved plants what a rename between tart's list and the reading of the directories leaves: the list names was, which is
// gone, and the VM is under now.
func moved(t *testing.T, was, now string) (*Provider, []listedVM) {
	t.Helper()

	s := newStub(t)
	s.leased(t, now, "running", "lease1")

	return newProvider(t, s), []listedVM{{Name: was, Running: true, State: "running"}}
}

// A VM GIVEN BACK ITS NAME AFTER THE LIST WAS READ is in that list only under the other one.
func TestAVMRenamedBackSinceTheListIsNotGone(t *testing.T) {
	p, vms := moved(t, "kept", "billet-lease1")

	// THE LIST MAY HAVE SAID THAT IT IS STOPPED: tart says so of one that went away as it looked.
	vms[0].Running, vms[0].State = false, "stopped"

	away, err := p.straysOf(vms)
	if err != nil {
		t.Fatalf("straysOf: %v", err)
	}

	if err := away.about("billet-lease1"); !errors.Is(err, provider.ErrMayRun) {
		t.Errorf("about = %v, want that it may run", err)
	}
}

// ONE THAT THE LIST SHOWS RUNNING AND NO DIRECTORY HAS NOW leaves nothing to be said of any.
func TestAVMThatWentAwaySinceTheListFailsTheReading(t *testing.T) {
	s := newStub(t)
	p := newProvider(t, s)

	_, err := p.straysOf([]listedVM{{Name: "kept", Running: true, State: "running"}})
	if err == nil || !strings.Contains(err.Error(), "went away") {
		t.Errorf("straysOf = %v, want an error", err)
	}

	if _, err := p.straysOf([]listedVM{{Name: "kept", State: "stopped"}}); err != nil {
		t.Errorf("straysOf of a stopped one = %v, want none", err)
	}
}

// A STOPPED VM SOMEBODY RENAMED IS LOGGED ONCE while it is there, since only its disk is in use and nothing else says so.
func TestAKeptVMIsLoggedOnce(t *testing.T) {
	s := newStub(t)
	s.leased(t, "kept", "stopped", "lease1")
	s.leased(t, "billet-lease2", "stopped", "lease3")
	s.vm(t, "theirs", "stopped", foreignOwner)
	s.vm(t, "operators", "stopped", "")
	s.leased(t, basePrefix+testOwner+"-abc-1", "stopped", "")
	s.leased(t, "billet-lease9"+stagingSuffix, "stopped", "lease9")

	p := newProvider(t, s)

	var out bytes.Buffer
	p.log = slog.New(slog.NewTextHandler(&out, nil))

	count := func() (kept, all int) {
		return strings.Count(out.String(), "vm=kept"), strings.Count(out.String(), "its disk is still in use")
	}

	for range 3 {
		if _, err := p.List(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	if kept, all := count(); kept != 1 || all != 2 {
		t.Fatalf("logged %d times of %d, want once each for kept and billet-lease2:\n%s", kept, all, out.String())
	}

	// GONE AND BACK, it is said again.
	if err := os.Rename(filepath.Join(s.home, "vms", "kept"), filepath.Join(s.home, "aside")); err != nil {
		t.Fatal(err)
	}

	if _, err := p.List(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(filepath.Join(s.home, "aside"), filepath.Join(s.home, "vms", "kept")); err != nil {
		t.Fatal(err)
	}

	if _, err := p.List(t.Context()); err != nil {
		t.Fatal(err)
	}

	if kept, _ := count(); kept != 2 {
		t.Errorf("logged %d times, want again once it is back", kept)
	}
}

// A RUNNING VM UNDER ANY OTHER NAME is found, whichever of billet's names it is.
func TestARunningVMIsFoundUnderEachOfBilletsNames(t *testing.T) {
	for name, tc := range map[string]struct {
		called, lease string
		want          error
	}{
		"another lease's":               {"billet-lease2", "lease1", provider.ErrMayRun},
		"a staging clone's":             {"billet-lease2" + stagingSuffix, "lease1", provider.ErrMayRun},
		"another deployment's base's":   {basePrefix + "other-abc-1", "", errUnknownLease},
		"another deployment's probe's":  {probePrefix + "other-abc", "", errUnknownLease},
		"this deployment's base's":      {basePrefix + testOwner + "-abc-1", "lease1", provider.ErrMayRun},
		"a base of this deployment, no": {basePrefix + testOwner + "-abc-1", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t)
			s.leased(t, tc.called, "running", tc.lease)

			// ITS OWN NAME IS TAKEN by another's as well, which must not hide it.
			if tc.want != nil && tc.lease != "" {
				s.leased(t, "billet-lease1", "stopped", "lease3")
			}

			if _, ok, err := newProvider(t, s).Find(t.Context(), "billet-lease1"); ok || !errors.Is(err, tc.want) {
				t.Errorf("Find = %v, %v, want %v", ok, err, tc.want)
			}
		})
	}
}

// BILLET'S OWN CLEANING UP leaves a job's VM that somebody gave one of its names.
func TestCleaningUpLeavesARenamedVM(t *testing.T) {
	s := newStub(t)
	staging, base := "billet-lease2"+stagingSuffix, basePrefix+testOwner+"-abc-1"
	s.leased(t, staging, "stopped", "lease1")
	s.leased(t, base, "stopped", "lease1")

	p := newProvider(t, s)

	if err := p.prepareStaging(t.Context(), staging); err == nil || !strings.Contains(err.Error(), "lease1") {
		t.Errorf("prepareStaging = %v, want a refusal naming whose VM it is", err)
	}

	if err := p.deleteOwnedVM(t.Context(), base); !errors.Is(err, errRenamedGuest) {
		t.Errorf("deleteOwnedVM = %v, want a refusal", err)
	}

	// ONE WHOSE LEASE CANNOT BE READ may be a job's too.
	if err := os.WriteFile(filepath.Join(s.home, "vms", base, leaseMarker), []byte("not a lease\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.deleteOwnedVM(t.Context(), base); !errors.Is(err, errRenamedGuest) {
		t.Errorf("deleteOwnedVM of one whose lease cannot be read = %v, want a refusal", err)
	}

	if !s.dirExists(staging) || !s.dirExists(base) {
		t.Error("a job's VM was deleted")
	}
}

// A NODE THAT STARTS AFTER A RUNNING VM WAS RENAMED finds its process under the name it was started with, which the
// store holds by the lease's file alone.
func TestARenamedVMsProcessIsProvedThisStores(t *testing.T) {
	for name, tc := range map[string]struct {
		lease string
		here  bool
	}{"by its lease": {"lease1", true}, "of an older billet": {"", false}, "of another lease": {"lease2", false}} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t)
			s.leased(t, "kept", "running", tc.lease)

			p := newProvider(t, s)
			WithProcessTable(fakePS(t, " 42 tart run billet-lease1 --no-graphics\n", false), asTart)(p)

			if err := p.proveRunningHere(t.Context(), false); (err == nil) != tc.here {
				t.Errorf("proveRunningHere = %v, want it proved: %v", err, tc.here)
			}
		})
	}
}

// A CLONE A KILLED LAUNCH LEFT HALF MADE was never launched, so it holds nothing though it says its lease.
func TestAnUnfinishedCloneHoldsNoLease(t *testing.T) {
	s := newStub(t)
	left := "billet-lease1" + stagingSuffix
	s.leased(t, left, "stopped", "lease1")

	// WHAT TART CANNOT READ it does not list.
	if err := os.Remove(filepath.Join(s.home, "vms", left, ".state")); err != nil {
		t.Fatal(err)
	}

	p := newProvider(t, s)

	if _, ok, err := p.Find(t.Context(), "billet-lease1"); ok || err != nil {
		t.Errorf("Find = %v, %v, want none", ok, err)
	}
}

// A VM RENAMED WHILE A DESTROY WAITS for it to stop is not what the delete then finds under the name.
func TestTheDeleteReadsTheLeaseAgain(t *testing.T) {
	s := newStub(t)
	s.leased(t, "billet-lease1", "stopped", "lease2")

	p := newProvider(t, s)

	if err := p.deleteProvenOurs(t.Context(), "billet-lease1"); err == nil || !strings.Contains(err.Error(), "lease2") {
		t.Errorf("deleteProvenOurs = %v, want a refusal naming whose VM it is", err)
	}

	if !s.dirExists("billet-lease1") {
		t.Error("another lease's VM was deleted")
	}
}

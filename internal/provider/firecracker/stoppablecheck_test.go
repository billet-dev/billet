package firecracker

import (
	"cmp"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A HOST WHERE NO MICROVM COULD BE STOPPED FAILS THE CHECK, NOT EVERY LAUNCH (#1403): each launch asks
// whether a microVM started now could be stopped through its cgroup (stoppable), so a host where that
// fails registered, advertised capacity and refused everything, while `billet check` said it was fine.
// The check now asks the same: a kernel without cgroup.kill is refused, and the harness's host passes.
func TestAHostWhereNoMicroVMCouldBeStoppedFailsTheCheck(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.p.RequireStoppable(); err != nil {
		t.Fatalf("RequireStoppable on a host every launch passes = %v", err)
	}

	h.p.kernelRelease = func() (string, error) { return "5.10.0-1234-generic", nil }

	if err := h.p.RequireStoppable(); err == nil || !strings.Contains(err.Error(), "cgroup.kill") {
		t.Fatalf("RequireStoppable on kernel 5.10 = %v, want it refused for cgroup.kill", err)
	}
}

// THE CHECK REFUSES IT, run whole: a host whose kernel offers no cgroup.kill fails CheckHost with why,
// and one every launch passes does not fail it there, the machine's own KVM answered by a test.
func TestTheHostCheckRefusesAHostWhereNoMicroVMCouldBeStopped(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.checkKVM = func() error { return nil }
	h.p.lookPath = func(bin string) (string, error) { return "/usr/sbin/" + bin, nil }

	if _, err := h.p.CheckHost(t.Context(), false); err != nil {
		t.Fatalf("CheckHost on a host every launch passes = %v", err)
	}

	h.p.kernelRelease = func() (string, error) { return "5.10.0-1234-generic", nil }

	if _, err := h.p.CheckHost(t.Context(), false); err == nil || !strings.Contains(err.Error(), "cgroup.kill") {
		t.Fatalf("CheckHost on kernel 5.10 = %v, want it refused for cgroup.kill", err)
	}
}

// A CGROUP THAT CANNOT BE READ IS SAID, AT MOST EVERY TEN MINUTES (#1403): the listing answers it as a
// microVM that may run, which is right, and the log says why, once a window, never at every read.
func TestACgroupThatCannotBeReadIsSaidOnceAWindow(t *testing.T) {
	t.Parallel()

	var logs syncBuffer

	h := newHarness(t, WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	h.p.cgroupStateFn = func(jail) (cgroupState, error) { return cgroupAbsent, errors.New("permission denied") }

	j := h.p.jailFor(theInstance)

	for range 3 {
		if state := h.p.cgroupKnown(j); state != cgroupPopulated {
			t.Fatalf("a cgroup that cannot be read = %v, want one that may run", state)
		}
	}

	said := func() int { return strings.Count(logs.String(), "could not read a microVM's cgroup") }

	if n := said(); n != 1 {
		t.Fatalf("said %d times in one window, want once:\n%s", n, logs.String())
	}

	// THE WINDOW OVER.
	h.p.cgroupUnreadSaid.Store(time.Now().Add(-cgroupUnreadEvery - time.Second).UnixNano())
	h.p.cgroupKnown(j)

	if n := said(); n != 2 {
		t.Fatalf("said %d times once the window was over, want twice:\n%s", n, logs.String())
	}
}

// A UID A CLEANUP STILL OWES IS NOT REAPED (#1403): a teardown whose jail went but whose cgroup would not
// stops before its claims, and its lifecycle record stands for the cleanup that finishes it. A launch's
// reaper took the uid on the jail's absence alone, though that record said it was owed. It now keeps
// every claim while its holder's lifecycle record stands, and reaps it once the cleanup has finished.
func TestAUIDACleanupStillOwesIsNotReaped(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.UID == 0 {
		t.Fatalf("the launch's resources = %+v, %v; want a uid", res, err)
	}

	uid := res.UID

	if err := h.p.jailFor(theInstance).remove(); err != nil {
		t.Fatalf("remove the jail as a teardown stopped after it leaves it: %v", err)
	}

	claim := filepath.Join(h.p.claimsDir("uids"), strconv.Itoa(uid))

	if h.p.reapClaim(claim) {
		t.Fatal("a launch's reaper took a uid whose holder's lifecycle record still stands")
	}

	if err := os.Remove(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatal(err)
	}

	if !h.p.reapClaim(claim) {
		t.Fatal("a uid was not reaped once its holder's lifecycle record had gone")
	}
}

// A VMM STATE BILLET DOES NOT KNOW IS NEITHER RUNNING NOR STOPPED (#1403): the listing read every answer
// but Running as stopped, and a recovery destroys what is not running, so a state a later Firecracker adds
// would have its jobs destroyed. Running is running, Paused and Not started are what they were, and any
// other answer is could-not-tell.
func TestAVMMStateBilletDoesNotKnowIsNeitherRunningNorStopped(t *testing.T) {
	t.Parallel()

	for state, want := range map[string]struct{ running, known bool }{
		stateRunning:    {running: true, known: true},
		statePaused:     {known: true},
		stateNotStarted: {known: true},
		"Hibernating":   {},
		"":              {},
	} {
		t.Run(cmp.Or(state, "no state"), func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launch(t)

			vmm.mu.Lock()
			vmm.state = state
			vmm.mu.Unlock()

			running, ended, err := h.p.runState(t.Context(), h.p.jailFor(theInstance))

			switch {
			case want.known && (err != nil || running != want.running || ended):
				t.Fatalf("runState of %q = %v, %v, %v; want running %v", state, running, ended, err, want.running)
			case !want.known && (err == nil || !strings.Contains(err.Error(), "not one billet knows")):
				t.Fatalf("runState of %q = %v, %v, %v; want could-not-tell", state, running, ended, err)
			}
		})
	}
}

// A PAUSED VMM WHOSE GUEST WAS STARTED IS SAID TO BE PAUSED (#2655), so its job is not ended because it was found, and
// one a start left behind is not: a cold start is never paused by billet, and a fork with no proof on record was
// never given its job. A record that cannot be read answers nothing at all.
func TestOnlyAStartedGuestIsPaused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		state  string
		change func(*resources)
		paused bool
	}{
		"a cold start paused":           {state: statePaused, paused: true},
		"a cold start never started":    {state: stateNotStarted},
		"a cold start running":          {state: stateRunning},
		"a fork its load left":          {state: statePaused, change: func(r *resources) { r.Workspace = &workspaceRecord{} }},
		"a fork proved and then paused": {state: statePaused, paused: true, change: func(r *resources) { r.Workspace, r.Unique = &workspaceRecord{}, &uniqueRecord{} }},
		"a fork released and then paused": {state: statePaused, paused: true, change: func(r *resources) {
			r.Workspace, r.Released = &workspaceRecord{}, true
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launch(t)
			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			if c.change != nil {
				c.change(&res)

				if err := h.p.writeResources(j, res); err != nil {
					t.Fatal(err)
				}
			}

			vmm.mu.Lock()
			vmm.state = c.state
			vmm.mu.Unlock()

			inst, found, err := h.p.Find(t.Context(), theInstance)
			if err != nil || !found || inst.Paused != c.paused || inst.Running != (c.state == stateRunning) || inst.Ended {
				t.Errorf("Find = %+v, %v, %v; want paused %v", inst, found, err, c.paused)
			}

			listed, err := h.p.List(t.Context())
			if err != nil || len(listed) != 1 || listed[0].Paused != c.paused {
				t.Errorf("List = %v, %v; want it alone, paused %v", listed, err, c.paused)
			}

			if err := os.WriteFile(j.resourceFile(), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}

			if listed, err := h.p.List(t.Context()); err == nil {
				t.Errorf("List = %v with a record that cannot be read, want could-not-tell", listed)
			}
		})
	}
}

// A LAUNCH WHOSE TAP COULD NOT BE CLAIMED KEEPS NO UID (#1403): the launch removes its jail and its
// lifecycle record keeps the reaper away, so the uid it had claimed is released where the tap failed.
func TestALaunchWhoseTapCouldNotBeClaimedKeepsNoUID(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := os.WriteFile(h.p.claimsDir("taps"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "tap claims directory") {
		t.Fatalf("Launch with no tap claims directory = %v, want it refused for that", err)
	}

	entries, err := os.ReadDir(h.p.claimsDir("uids"))
	if err != nil {
		t.Fatalf("read the uid claims: %v", err)
	}

	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".staging-") {
			t.Fatalf("the uid claim %s outlived a launch that failed at its tap", e.Name())
		}
	}
}

// RUNNING IS OBSERVED ON THE VMM'S OWN ANSWER OR ITS CGROUP READ HOLDING A PROCESS (#1403): a VMM
// that answers Running is, and so is one wedged or gone from its socket whose cgroup, read, holds a
// process, which was started. One whose cgroup cannot be read is running as could-not-tell, so a
// listing keeps it, and never observed, so a build asked again is not answered started on it.
func TestRunningIsObservedOnTheVMMsAnswerOrItsCgroup(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answers string // "running", "nothing" (a socket whose answer is cut off) or "gone"
		cgroup  error  // the cgroup's read: nil holds a process
		// absent is a cgroup read absent that a mark of this boot has cgroupKnown answer
		// populated; another is the jail's records naming another boot beside its cgroup.
		absent, another bool
		observed        bool
	}{
		"answering Running":                             {answers: "running", observed: true},
		"not answering, its cgroup holding one":         {answers: "nothing", observed: true},
		"not answering, its cgroup unread":              {answers: "nothing", cgroup: errors.New("permission denied")},
		"its socket gone, its cgroup holding one":       {answers: "gone", observed: true},
		"its socket gone, its cgroup unread":            {answers: "gone", cgroup: errors.New("permission denied")},
		"its socket gone, its cgroup marked and absent": {answers: "gone", absent: true},
		"its socket gone, its cgroup another jail's":    {answers: "gone", another: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launch(t)

			read := cgroupPopulated
			if c.absent {
				read = cgroupAbsent

				if err := h.p.markCgroup(h.p.jailFor(theInstance)); err != nil {
					t.Fatalf("mark the cgroup found in this boot: %v", err)
				}
			}

			if c.another {
				if err := os.WriteFile(h.p.bootIDPath, []byte(anotherBoot+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			h.p.cgroupStateFn = func(jail) (cgroupState, error) { return read, c.cgroup }

			switch c.answers {
			case "nothing":
				vmm.mu.Lock()
				vmm.beforeInfo = func() { panic(http.ErrAbortHandler) }
				vmm.mu.Unlock()
			case "gone":
				vmm.stop()
			}

			inst, found, err := h.p.Find(t.Context(), theInstance)
			if err != nil || !found || !inst.Running || inst.RunningObserved != c.observed {
				t.Fatalf("Find = %+v, %v, %v; want it running, observed %v", inst, found, err, c.observed)
			}

			listed, err := h.p.List(t.Context())
			if err != nil || len(listed) != 1 || !listed[0].Running || listed[0].RunningObserved != c.observed {
				t.Fatalf("List = %v, %v; want it alone, running, observed %v", listed, err, c.observed)
			}
		})
	}
}

package firecracker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/guestsecrets"
	"github.com/billet-dev/billet/internal/provider"
)

// theResumeLease is the compute a test's resume starts, and theResumed its instance.
const theResumeLease = "7e5e7e5e7e5e7e5e7e5e7e5e7e5e7e5e"

var theResumed = provider.InstanceName(theResumeLease)

// resumeHarness is a workspace suspended as theNextGeneration in a suspension's harness, and
// what a resume of it needs: a VMM served for the resume's jail, the guest's barrier answering
// its wake, and the host's privileged calls recorded rather than made.
type resumeHarness struct {
	*harness
	guest *barrierGuest
	ev    provider.GenerationEvidence

	mounts *mountsInVMM

	mu              sync.Mutex
	vmm             *fakeVMM
	refuse          map[string]string
	mountedAtJailer bool
	mounted         map[string]string
	chowned         map[string]int
}

func newResumeHarness(t *testing.T, marks ...func(res *resources)) *resumeHarness {
	t.Helper()

	h, guest, _, _, mounts := suspendTestHarness(t)

	// WHAT THE SUSPENDED VMM'S JAIL RECORDS beyond the harness's launch.
	if len(marks) > 0 {
		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		for _, mark := range marks {
			mark(&res)
		}

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}
	}

	ev, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("the suspension a resume is made of = %v, %v", teardown, err)
	}

	r := &resumeHarness{harness: h, guest: guest, ev: ev, mounts: mounts, mounted: map[string]string{},
		chowned: map[string]int{}}

	// THE GUEST IS THE RESUMED VMM'S NOW, reached only while that one runs.
	guest.paused = func() bool {
		r.mu.Lock()
		v := r.vmm
		r.mu.Unlock()

		return v == nil || v.currentState() != "Running"
	}

	h.mu.Lock()
	h.onJailer = func(id string) {
		v := h.serveVMM(t, id)

		r.mu.Lock()
		_, r.mountedAtJailer = r.mounted[filepath.Join(h.p.jailFor(id).root(), resumeMount)]
		r.vmm = v
		refuse := r.refuse
		r.mu.Unlock()

		v.mu.Lock()
		v.refuse = refuse
		v.mu.Unlock()
	}
	h.mu.Unlock()

	// MOUNTED AND UNMOUNTED BY THE NODE'S RECORD OF IT: the files written there are the fake
	// scratch's, and an unmount takes them away.
	h.p.mountResume = func(device, target string, uid, _ int) error {
		r.mu.Lock()
		defer r.mu.Unlock()

		r.mounted[target] = device
		r.chowned[target] = uid

		return nil
	}
	h.p.unmountHost = func(path string) error {
		r.mu.Lock()
		defer r.mu.Unlock()

		if _, ok := r.mounted[path]; ok {
			delete(r.mounted, path)

			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}

		return nil
	}
	h.p.chownOne = func(path string, uid, _ int) error {
		r.mu.Lock()
		defer r.mu.Unlock()

		r.chowned[path] = uid

		return nil
	}

	return r
}

// aResumeSpec is the suspended workspace's next VMM.
func aResumeSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)
	spec.Name = theResumed

	return spec
}

// A RESUME RUNS ITS GENERATION IN A NEW VMM, WAKES ITS GUEST, AND SPENDS IT (#514): its disk is its
// suspension's renamed back, its checkout in slot 0 before the VMM starts, its state and memory
// decrypted into a scratch of its own that the load reads, its guest woken at its barrier, and
// only then is it recorded released, its suspension's snapshots and sealed files let go of, its
// record and claim kept.
func TestAResumeRunsItsGenerationAndWakesItsGuest(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	inst, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{})
	if err != nil || inst == nil || !inst.Running || inst.ID != theResumed {
		t.Fatalf("ResumeWorkspace = %+v, %v; want %s running", inst, err, theResumed)
	}

	j := r.p.jailFor(theResumed)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	switch {
	case !res.Released || res.ResumedFrom != nil:
		t.Errorf("the resumed jail records released %t and its resume %+v; want released, the resume let go of",
			res.Released, res.ResumedFrom)
	case res.Unique == nil || !res.Unique.proved():
		t.Error("the resumed jail does not carry its source's proof that it is unique")
	case res.Checkout != theCheckout || res.CheckoutDevice == "" || !res.CheckoutMarked:
		t.Errorf("the resumed jail records the checkout %q at %q, marked %t; want its own, held", res.Checkout,
			res.CheckoutDevice, res.CheckoutMarked)
	case res.ResumeScratch == nil || res.ResumeScratch.checkResume(theResumed, j) != nil:
		t.Errorf("the resumed jail records the scratch %+v, want its resume's", res.ResumeScratch)
	}

	// ITS CHECKOUT IS IN SLOT 0 BEFORE THE VMM STARTED, a device node where a fork has a placeholder.
	if raw, err := os.ReadFile(j.volumePath(checkoutSlot)); err != nil || string(raw) != "device node" {
		t.Errorf("the resumed jail's slot 0 holds %q (%v), want the checkout's device node", raw, err)
	}

	// THE LOAD READ THE SCRATCH'S FILES, WHICH HOLD WHAT THE GENERATION OPENS TO, the VMM's to read.
	r.mu.Lock()
	vmm := r.vmm
	r.mu.Unlock()

	body, ok := vmm.bodyPut("/snapshot/load")
	memory, isMap := body["mem_backend"].(map[string]any)

	if !ok || !isMap || body["snapshot_path"] != "/"+resumeMount+"/"+resumeStateFile ||
		memory["backend_path"] != "/"+resumeMount+"/"+resumeMemoryFile {
		t.Errorf("the VMM was asked to load %v, want the resume's scratch", body)
	}

	// MOUNTED BEFORE THE JAILER COPIED THE HOST'S MOUNTS, THE SCRATCH'S DEVICE, THE VMM'S ACCOUNT'S.
	mount := filepath.Join(j.root(), resumeMount)

	r.mu.Lock()
	device, mounted := r.mounted[mount]
	owner, atJailer := r.chowned[mount], r.mountedAtJailer
	r.mu.Unlock()

	if !mounted || device != r.p.scratchDevice(*res.ResumeScratch) || owner != res.UID || !atJailer {
		t.Errorf("the resume's scratch was mounted %t at the jailer %t, of %q for %d; want its own device, for %d, "+
			"before the jailer", mounted, atJailer, device, owner, res.UID)
	}

	dir, err := r.p.generationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{resumeStateFile, resumeMemoryFile} {
		path := filepath.Join(j.root(), resumeMount, name)

		r.mu.Lock()
		owner := r.chowned[path]
		r.mu.Unlock()

		if _, err := os.Stat(path); err != nil || owner != res.UID {
			t.Errorf("the resume's %s is %v, owned by %d; want it there, the VMM's (%d)", name, err, owner, res.UID)
		}
	}

	for name, captured := range map[string]string{resumeStateFile: suspendStateFile, resumeMemoryFile: suspendMemoryFile} {
		raw, err := os.ReadFile(filepath.Join(j.root(), resumeMount, name))
		if want := "written by the VMM at /" + scratchMount + "/" + captured; err != nil || string(raw) != want {
			t.Errorf("the resume's %s holds %q (%v), want %q decrypted", name, raw, err, want)
		}
	}

	// THE GUEST WAS WOKEN, AS ITS SUSPENSION'S ATTEMPT.
	if asked := r.guest.asked(); !slices.ContainsFunc(asked, func(a string) bool {
		return strings.HasPrefix(a, guestcheckout.RequestWake+" "+theNextGeneration+" ")
	}) {
		t.Errorf("the guest was asked %q, want its wake", asked)
	}

	// SPENT: its claim woken, its record kept, its sealed files and snapshots gone.
	claim, claimed, err := r.p.readGenerationClaim(theWorkspaceID, theNextGeneration)
	if err != nil || !claimed || claim.Instance != theResumed || claim.Phase != claimWoken {
		t.Errorf("the generation's claim is %+v (%t, %v); want woken by %s", claim, claimed, err, theResumed)
	}

	if _, _, found, err := r.p.readGenerationRecord(theWorkspaceID, theNextGeneration); !found || err != nil {
		t.Errorf("the generation's record after its resume: %t, %v; want it kept", found, err)
	}

	for _, name := range []string{generationStateFile, generationMemoryFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the generation's %s after its guest woke: %v; want it gone", name, err)
		}
	}

	calls := r.disk.calledSuspensions()
	for _, want := range []string{
		"clean " + theCheckout, "resume " + theNextGeneration + " " + testDeployment + " " + theWorkspaceID + " " +
			theResumed, "unresume " + theResumed,
		"unsnapshot-volume " + theCheckout,
	} {
		if !slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, want) }) {
			t.Errorf("the store was asked %q, want %q among it", calls, want)
		}
	}

	// ASKED AGAIN, IT IS ANSWERED, NOTHING DONE TWICE.
	before := len(r.disk.calledSuspensions())

	if again, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil ||
		!again.Running {
		t.Errorf("the resume asked again = %+v, %v", again, err)
	}

	if after := r.disk.calledSuspensions(); len(after) != before {
		t.Errorf("the resume asked again asked the store %q", after[before:])
	}

	if released, err := r.p.RestoredReleased(t.Context(), theResumed); err != nil || !released {
		t.Errorf("RestoredReleased = %t, %v; want released", released, err)
	}
}

// A GENERATION RUNS AT MOST ONCE (#514): a resume of it into another VMM is refused before anything
// is made, whatever became of the first.
func TestAGenerationResumedIsNeverResumedAgain(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatal(err)
	}

	other := aResumeSpec(t)
	other.Name = provider.InstanceName("6e6e6e6e6e6e6e6e6e6e6e6e6e6e6e6e")

	before := len(r.disk.calledSuspensions())

	if _, err := r.p.ResumeWorkspace(t.Context(), other, r.ev, hexSealer{}); err == nil ||
		!strings.Contains(err.Error(), "is claimed by "+theResumed) {
		t.Fatalf("a second resume of a generation = %v, want it refused", err)
	}

	if after := r.disk.calledSuspensions(); len(after) != before {
		t.Errorf("a refused resume asked the store %q", after[before:])
	}

	if _, err := os.Stat(r.p.jailFor(other.Name).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused resume made a jail: %v", err)
	}
}

// A RESUME THAT CANNOT BE THIS GENERATION IS REFUSED BEFORE ITS GENERATION IS CLAIMED (#514): other
// evidence, a key its state does not open under, a sealed file not the one recorded, or another
// shape, each leaves the generation unclaimed and nothing made.
func TestAResumeThatCannotBeItsGenerationIsRefusedUnclaimed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(r *resumeHarness, spec *provider.Spec, ev *provider.GenerationEvidence, sealer *provider.GenerationSealer)
		says   string
	}{
		"other evidence": {func(_ *resumeHarness, _ *provider.Spec, ev *provider.GenerationEvidence, _ *provider.GenerationSealer) {
			ev.Memory = "sha256:" + strings.Repeat("0", 64)
		}, "not the evidence"},
		"a key its state does not open under": {func(_ *resumeHarness, _ *provider.Spec, _ *provider.GenerationEvidence, s *provider.GenerationSealer) {
			*s = refusingSealer{}
		}, "does not open"},
		"a sealed file not the one recorded": {func(r *resumeHarness, _ *provider.Spec, _ *provider.GenerationEvidence, _ *provider.GenerationSealer) {
			dir, err := r.p.generationDir(theWorkspaceID, theNextGeneration)
			if err != nil {
				panic(err)
			}

			if err := os.WriteFile(filepath.Join(dir, generationMemoryFile), []byte("other bytes"), 0o600); err != nil {
				panic(err)
			}
		}, "not the one its record names"},
		"another shape": {func(_ *resumeHarness, spec *provider.Spec, _ *provider.GenerationEvidence, _ *provider.GenerationSealer) {
			spec.VCPU++
		}, "vCPUs"},
		"no sealer": {func(_ *resumeHarness, _ *provider.Spec, _ *provider.GenerationEvidence, s *provider.GenerationSealer) {
			*s = nil
		}, "given no sealer"},
		"another memory": {func(_ *resumeHarness, spec *provider.Spec, _ *provider.GenerationEvidence, _ *provider.GenerationSealer) {
			spec.Memory *= 2
		}, "bytes"},
		"its memory gone": {func(r *resumeHarness, _ *provider.Spec, _ *provider.GenerationEvidence, _ *provider.GenerationSealer) {
			dir, err := r.p.generationDir(theWorkspaceID, theNextGeneration)
			if err != nil {
				panic(err)
			}

			if err := os.Remove(filepath.Join(dir, generationMemoryFile)); err != nil {
				panic(err)
			}
		}, "has no memory.sealed"},
		"a state that is not whole": {func(_ *resumeHarness, _ *provider.Spec, _ *provider.GenerationEvidence, s *provider.GenerationSealer) {
			*s = truncatingSealer{}
		}, "does not open"},
		"another host": {func(r *resumeHarness, _ *provider.Spec, _ *provider.GenerationEvidence, _ *provider.GenerationSealer) {
			r.p.hostKernel = func() (string, error) { return "6.8.0 #2 SMP PREEMPT_DYNAMIC", nil }
		}, "differs from this host"},
		"another store": {func(r *resumeHarness, _ *provider.Spec, _ *provider.GenerationEvidence, _ *provider.GenerationSealer) {
			r.disk.mu.Lock()
			r.disk.rootStore = "ceph:other/billet-cache"
			r.disk.mu.Unlock()
		}, "its suspension was made in the store"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newResumeHarness(t)
			spec, ev := aResumeSpec(t), r.ev

			var sealer provider.GenerationSealer = hexSealer{}

			tc.change(r, &spec, &ev, &sealer)

			before := len(r.disk.calledSuspensions())

			if _, err := r.p.ResumeWorkspace(t.Context(), spec, ev, sealer); err == nil ||
				!strings.Contains(err.Error(), tc.says) {
				t.Fatalf("a resume with %s = %v, want it refused saying %q", name, err, tc.says)
			}

			if _, claimed, err := r.p.readGenerationClaim(theWorkspaceID, theNextGeneration); claimed || err != nil {
				t.Errorf("a refused resume claimed its generation (%t, %v)", claimed, err)
			}

			if after := r.disk.calledSuspensions(); len(after) != before {
				t.Errorf("a refused resume asked the store %q", after[before:])
			}
		})
	}
}

// refusingSealer opens nothing, as a key that is not the generation's.
type refusingSealer struct{ hexSealer }

func (refusingSealer) Open(string, string, io.Reader) (io.Reader, error) {
	return nil, errors.New("message authentication failed")
}

// A RESUME WHOSE LOAD FAILS GIVES ITS DISK BACK AND SPENDS ITS GENERATION (#514): its VMM is ended,
// its root renamed back to its suspension, never discarded, its checkout unmapped and its scratch
// removed; the generation, whose load began, never runs again, and its bytes stay for recovery.
func TestAResumeWhoseLoadFailsGivesItsDiskBack(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.mu.Lock()
	r.refuse = map[string]string{"/snapshot/load": "the state file is not one this VMM loads"}
	r.mu.Unlock()

	// THE SUSPENSION'S OWN TEARDOWN UNMAPPED THE CHECKOUT ONCE: the resume's unwind does again.
	unmapsBefore := timesAsked(r.disk.calledVolumes(), "unmap "+theCheckout+" "+testDeployment)

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err == nil {
		t.Fatal("a resume whose load failed was answered")
	}

	calls := r.disk.calledSuspensions()
	if !slices.Contains(calls, "return "+theResumed+" "+testDeployment+" "+theNextGeneration) ||
		slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "unresume ") }) {
		t.Errorf("the store was asked %q, want the root given back to its suspension and nothing removed", calls)
	}

	if slices.Contains(r.disk.discards(), theResumed) {
		t.Error("the root of a resume whose load failed was discarded")
	}

	if timesAsked(r.disk.calledVolumes(), "unmap "+theCheckout+" "+testDeployment) != unmapsBefore+1 {
		t.Errorf("the store was asked %q of the checkout, want the resume's mapping unmapped", r.disk.calledVolumes())
	}

	if _, found, err := r.p.Find(t.Context(), theResumed); err != nil || found {
		t.Errorf("the resume whose load failed is found %t (%v), want it gone", found, err)
	}

	scratch, err := r.p.resumeScratchFor(theResumed, r.p.jailFor(theResumed))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(scratch.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the resume's scratch is left: %v", err)
	}

	if claim, claimed, err := r.p.readGenerationClaim(theWorkspaceID, theNextGeneration); err != nil || !claimed ||
		claim.Phase != claimLoading {
		t.Errorf("the generation's claim is %+v (%t, %v), want it loading", claim, claimed, err)
	}

	// ASKED AGAIN, ITS LOAD HAVING BEGUN, IT NEVER RUNS.
	r.mu.Lock()
	r.refuse = nil
	r.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err == nil ||
		!strings.Contains(err.Error(), "began to load") {
		t.Errorf("the resume asked again after its load failed = %v, want it refused for good", err)
	}
}

// A RESUME WHOSE GUEST IS NOT WOKEN IS ENDED, ITS DISK GIVEN BACK, IN THE ONE ASK (#514): the plane
// sends a resume once and asks only whether its VMM runs, so a guest held unwoken is never left
// running; one whose wake was asked may have run, which its answer says, never nothing started.
func TestAResumeWhoseWakeIsNotAnsweredIsEnded(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.guest.mu.Lock()
	r.guest.wakeAnswer = &guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyBarrier}
	r.guest.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); !errors.Is(err,
		provider.ErrResumeMayHaveRun) || !strings.Contains(err.Error(), "to its wake") {
		t.Fatalf("a resume whose guest did not wake = %v, want it ended, said to have perhaps run", err)
	}

	if _, found, err := r.p.Find(t.Context(), theResumed); err != nil || found {
		t.Errorf("the resume whose guest did not wake is found %t (%v), want it ended", found, err)
	}

	if !slices.Contains(r.disk.calledSuspensions(), "return "+theResumed+" "+testDeployment+" "+theNextGeneration) ||
		slices.Contains(r.disk.discards(), theResumed) ||
		slices.ContainsFunc(r.disk.calledSuspensions(), func(c string) bool { return strings.HasPrefix(c, "unresume ") }) {
		t.Errorf("the store was asked %q and discarded %q, want the root given back, nothing removed",
			r.disk.calledSuspensions(), r.disk.discards())
	}

	// ITS LOAD BEGAN: never resumed again.
	r.guest.mu.Lock()
	r.guest.wakeAnswer = nil
	r.guest.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err == nil ||
		!strings.Contains(err.Error(), "began to load") {
		t.Errorf("the resume asked again after it was ended = %v, want it refused for good", err)
	}
}

// A RESUME NO CALL CARRIES, ITS GUEST NEVER WOKEN, IS ENDED WHEN ITS RELEASE IS ASKED (#514): a node
// that died between its load and its wake leaves one the plane would find running unreleased for
// ever, so the check the plane's Find makes ends it, and the next finds no VMM.
func TestAnUncarriedUnwokenResumeIsEndedWhenItsReleaseIsAsked(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	// ITS SECRETS NOT TAKEN, and its end refused by the store, so it is left as a dead process leaves it.
	r.receiver.mu.Lock()
	r.receiver.answer = func(guestsecrets.Set) guestsecrets.Answer {
		return guestsecrets.Answer{Outcome: guestsecrets.Refused, Reason: guestsecrets.ReasonStore}
	}
	r.receiver.mu.Unlock()

	r.disk.mu.Lock()
	r.disk.suspensionFails = map[string]error{"return ": errors.New("ceph: timed out")}
	r.disk.mu.Unlock()

	spec := aResumeSpec(t)
	set := aSecretSet(1)
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{Secrets: &set}

	if _, err := r.p.ResumeWorkspace(t.Context(), spec, r.ev, hexSealer{}); err == nil {
		t.Fatal("a resume whose secrets were not taken was answered")
	}

	if _, found, err := r.p.Find(t.Context(), theResumed); err != nil || !found {
		t.Fatalf("the resume whose end the store refused is found %t (%v), want it kept", found, err)
	}

	r.disk.mu.Lock()
	r.disk.suspensionFails = nil
	r.disk.mu.Unlock()

	if released, err := r.p.RestoredReleased(t.Context(), theResumed); err != nil || released {
		t.Fatalf("RestoredReleased of an uncarried unwoken resume = %t, %v; want false", released, err)
	}

	if _, found, err := r.p.Find(t.Context(), theResumed); err != nil || found {
		t.Errorf("the uncarried unwoken resume is found %t (%v) after its release was asked, want it ended", found, err)
	}

	if slices.Contains(r.disk.discards(), theResumed) {
		t.Error("the uncarried unwoken resume's root was discarded")
	}
}

// A RESUME FOUND NOT EXECUTING BEFORE ITS GUEST WAS ASKED TO WAKE IS TORN DOWN, ITS DISK GIVEN BACK
// (#514): nothing of it ran, and its generation, claimed, never runs again.
func TestAResumeFoundNotExecutingGivesItsDiskBack(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	// ITS SECRETS NOT TAKEN, so its wake is never asked, and its end refused by the store once.
	r.receiver.mu.Lock()
	r.receiver.answer = func(guestsecrets.Set) guestsecrets.Answer {
		return guestsecrets.Answer{Outcome: guestsecrets.Refused, Reason: guestsecrets.ReasonStore}
	}
	r.receiver.mu.Unlock()

	r.disk.mu.Lock()
	r.disk.suspensionFails = map[string]error{"return ": errors.New("ceph: timed out")}
	r.disk.mu.Unlock()

	spec := aResumeSpec(t)
	set := aSecretSet(1)
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{Secrets: &set}

	if _, err := r.p.ResumeWorkspace(t.Context(), spec, r.ev, hexSealer{}); err == nil {
		t.Fatal("a resume whose secrets were not taken was answered")
	}

	if slices.ContainsFunc(r.guest.asked(), func(a string) bool {
		return strings.HasPrefix(a, guestcheckout.RequestWake+" ")
	}) {
		t.Fatal("a guest whose secrets were not taken was asked to wake")
	}

	// ITS VMM ENDED, as the teardown that could not let go of its disk left it.
	r.mu.Lock()
	vmm := r.vmm
	r.mu.Unlock()

	vmm.stop()

	r.disk.mu.Lock()
	r.disk.suspensionFails = nil
	r.disk.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), spec, r.ev, hexSealer{}); !errors.Is(err, errResumeEnded) {
		t.Fatalf("a resume found not executing = %v, want it ended", err)
	}

	if !slices.Contains(r.disk.calledSuspensions(), "return "+theResumed+" "+testDeployment+" "+theNextGeneration) {
		t.Errorf("the store was asked %q, want the root given back to its suspension", r.disk.calledSuspensions())
	}

	if _, found, err := r.p.Find(t.Context(), theResumed); err != nil || found {
		t.Errorf("the resume found not executing is found %t (%v) after, want it gone", found, err)
	}
}

// suspendAgainAs points the suspension's fakes at instance's VMM, the one a resume started, so it
// can be suspended in its turn: its capture's scratch mounted inside it, and proved there.
func (r *resumeHarness) suspendAgainAs(instance string) {
	lease, _ := provider.LeaseOf(instance)
	root := r.p.jailFor(instance).root()
	nowhere := filepath.Join(r.p.scratchDir, "not-the-vmm")

	r.mounts.mu.Lock()
	r.mounts.dir = filepath.Join(root, scratchMount)
	r.mounts.mu.Unlock()

	r.p.vmmRoot = func(pid int, _ vmmIdentity) (string, func(), error) {
		if pid == theVMMPID && r.mounts.isMounted() {
			return root, func() {}, nil
		}

		return nowhere, func() {}, nil
	}

	r.p.scratchMounted = func(at, target, device string) error {
		if !r.mounts.isMounted() || at != root || target != "/"+scratchMount ||
			device != filepath.Join(r.p.mapperDir, scratchMapperPrefix+lease) {
			return fmt.Errorf("the VMM's %s is not the scratch %s", target, device)
		}

		return nil
	}
}

// A WORKSPACE IS SUSPENDED AND RESUMED AGAIN AND AGAIN (#514): a resumed VMM, whose memory its
// resume's scratch backs for as long as it runs, is suspended onto a scratch of its own, and that
// generation resumed in a third VMM; each scratch is removed once its VMM is gone, and each
// generation runs once.
func TestAWorkspaceIsSuspendedAndResumedAgain(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatalf("the first resume: %v", err)
	}

	resumed := r.p.jailFor(theResumed)

	first, err := resourcesOf(resumed)
	if err != nil || first.ResumeScratch == nil {
		t.Fatalf("the resumed jail's record = %+v, %v; want its resume's scratch", first.ResumeScratch, err)
	}

	// SUSPENDED IN ITS TURN, onto a scratch apart from the one its memory is mapped from.
	const second = "bb22cc33dd44ee55ff6600778899aa11"

	r.suspendAgainAs(theResumed)

	ev, teardown, err := r.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theResumed, Generation: second, Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped || ev.Source != theResumeLease {
		t.Fatalf("the resumed workspace's suspension = %+v, %v, %v", ev, teardown, err)
	}

	for _, scratch := range []string{first.ResumeScratch.File,
		filepath.Join(filepath.Dir(first.ResumeScratch.File), theResumeLease+".img")} {
		if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the scratch %s outlived its VMM: %v", scratch, err)
		}
	}

	// AND RESUMED AGAIN, in a third VMM.
	third := aResumeSpec(t)
	third.Name = provider.InstanceName("3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e")

	if inst, err := r.p.ResumeWorkspace(t.Context(), third, ev, hexSealer{}); err != nil || !inst.Running {
		t.Fatalf("the second resume = %+v, %v", inst, err)
	}

	if claim, claimed, err := r.p.readGenerationClaim(theWorkspaceID, second); err != nil || !claimed ||
		claim.Instance != third.Name || claim.Phase != claimWoken {
		t.Errorf("the second generation's claim = %+v (%t, %v), want woken by %s", claim, claimed, err, third.Name)
	}
}

// A RESUME'S NFS HOME IS SERVED, ITS TUNNEL GIVEN THE RESUME'S CREDENTIAL, PUSHED, AND ONLY
// THEN IS ITS GUEST WOKEN (#1275): the tunnel an earlier attempt left holds an older
// credential, which the guest would otherwise mount under. A credential refused pushes
// nothing and wakes nobody.
func TestAResumesNFSHomeIsGivenItsCredentialBeforeItIsPushed(t *testing.T) {
	t.Parallel()

	for name, refusal := range map[string]error{"given": nil, "refused": errors.New("the home's credential expired")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newResumeHarness(t, func(res *resources) {
				res.MountedHome = mountedHomeOf(anNFSHome())
				res.Workspace.Home = true
			})

			made, err := r.p.createNS()
			if err != nil {
				t.Fatal(err)
			}

			ns, ok := made.(*fakeNS)
			if !ok {
				t.Fatalf("the harness makes a %T", made)
			}

			r.vmmIn(ns)

			pushed := func() int {
				r.receiver.mu.Lock()
				defer r.receiver.mu.Unlock()

				return len(r.receiver.homes)
			}

			given, woken, pushedAtWake := 0, 0, -1

			r.guest.mu.Lock()
			r.guest.onWake = func() { woken++; pushedAtWake = pushed() }
			r.guest.mu.Unlock()

			tunnel := newServedTunnel(t)
			spec := anNFSHomeSpec(t, tunnel)
			spec.Name = theResumed
			spec.Workspace.Deliveries.HomeServed = func() error {
				given++

				if tunnel.count() != 1 || pushed() != 0 || woken != 0 {
					t.Errorf("the credential was given with the tunnel served %d times, %d homes pushed and the guest "+
						"woken %d times, want 1, 0 and 0", tunnel.count(), pushed(), woken)
				}

				return refusal
			}

			_, err = r.p.ResumeWorkspace(t.Context(), spec, r.ev, hexSealer{})
			if !errors.Is(err, refusal) {
				t.Fatalf("ResumeWorkspace = %v, want %v", err, refusal)
			}

			if given != 1 {
				t.Errorf("the tunnel was given the resume's credential %d times, want once", given)
			}

			if refusal != nil {
				if pushed() != 0 || woken != 0 {
					t.Errorf("a refused credential pushed %d homes and woke the guest %d times", pushed(), woken)
				}

				return
			}

			if woken != 1 || pushedAtWake != 1 {
				t.Errorf("the guest was woken %d times with %d homes pushed, want once with its own", woken, pushedAtWake)
			}
		})
	}
}

// A RESUMED GUEST IS GIVEN ITS HOME AGAIN BEFORE IT IS WOKEN, AND NEVER ANOTHER (#514): its barrier
// unmounted the home it held, so the resume pushes that home to its receiver while it is held,
// and only then wakes it; a resume carrying no home, or another, for a guest that held one is
// never woken.
func TestAResumeGivesItsGuestItsHomeBeforeItWakes(t *testing.T) {
	t.Parallel()

	held := mountedHomeOf(aHome())

	r := newResumeHarness(t, func(res *resources) { res.MountedHome = held })

	pushedAtWake := -1
	openedAtWake := false

	r.guest.mu.Lock()
	r.guest.onWake = func() {
		r.receiver.mu.Lock()
		pushedAtWake = len(r.receiver.homes)
		r.receiver.mu.Unlock()

		// ITS WAY OUT IS OPEN FOR THE PUSHES BEFORE THE WAKE, its home reached through it, though
		// it is recorded released only once woken: the rules last put in force in its namespace
		// open it, over a record that says so.
		r.wsHost.mu.Lock()
		scripts := slices.Clone(r.wsHost.insideScripts)
		r.wsHost.mu.Unlock()

		if res, err := resourcesOf(r.p.jailFor(theResumed)); err == nil && !res.Released && resumeOpened(res) &&
			len(scripts) > 0 && wayOut(scripts[len(scripts)-1]) {
			openedAtWake = true
		}
	}
	r.guest.mu.Unlock()

	// THE SAME HOME UNDER THE RESUME'S OWN KEY, whose entity names the resume's compute.
	spec := aResumeSpec(t)
	home := aHome()
	home.Ceph.Entity = "billet-home-homes-billet-h0-c1"
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{Home: &home}

	if _, err := r.p.ResumeWorkspace(t.Context(), spec, r.ev, hexSealer{}); err != nil {
		t.Fatalf("a resume of a guest that held its home, under its own compute's key: %v", err)
	}

	if pushedAtWake != 1 {
		t.Errorf("the guest was woken with %d homes pushed, want its own pushed before", pushedAtWake)
	}

	if !openedAtWake {
		t.Error("the guest was given its home with its namespace's way out not open, or not recorded opened " +
			"for its resume")
	}

	if res, err := resourcesOf(r.p.jailFor(theResumed)); err != nil || res.MountedHome != mountedHomeOf(home) {
		t.Errorf("the resumed jail records the home %q (%v), want the one it was given", res.MountedHome, err)
	}

	for name, deliveries := range map[string]provider.WorkspaceDeliveries{
		"no home": {},
		"another home": func() provider.WorkspaceDeliveries {
			other := aHome()
			other.Ceph.Path = "/volumes/billet/h0/y"

			return provider.WorkspaceDeliveries{Home: &other}
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newResumeHarness(t, func(res *resources) { res.MountedHome = held })

			spec := aResumeSpec(t)
			spec.Workspace.Deliveries = deliveries

			if _, err := r.p.ResumeWorkspace(t.Context(), spec, r.ev, hexSealer{}); err == nil ||
				!strings.Contains(err.Error(), map[string]string{
					"no home": "does not carry", "another home": "another home than"}[name]) {
				t.Fatalf("a resume carrying %s of a guest that held one = %v, want it refused for it", name, err)
			}

			// REFUSED BEFORE ITS GENERATION IS CLAIMED, so it can be resumed with the home it held.
			if _, claimed, err := r.p.readGenerationClaim(theWorkspaceID, theNextGeneration); claimed || err != nil {
				t.Errorf("a resume carrying %s claimed its generation (%t, %v)", name, claimed, err)
			}

			if slices.ContainsFunc(r.guest.asked(), func(a string) bool {
				return strings.HasPrefix(a, guestcheckout.RequestWake+" ")
			}) {
				t.Errorf("a guest given %s was woken", name)
			}

			if released, err := r.p.RestoredReleased(t.Context(), theResumed); err != nil || released {
				t.Errorf("RestoredReleased = %t, %v; want a guest not woken never released", released, err)
			}
		})
	}
}

// timesAsked is how many of calls are call.
func timesAsked(calls []string, call string) int {
	n := 0

	for _, c := range calls {
		if c == call {
			n++
		}
	}

	return n
}

// A RESUME WHOSE CHECKOUT WAS WRITTEN SINCE ITS SUSPENSION IS REFUSED, ITS GENERATION SPENT (#514): the
// checkout is not the one its guest's memory holds, which is told only once the generation is
// claimed, so it never runs, and nothing is made for it.
func TestAResumeOfACheckoutWrittenSinceIsRefusedSpent(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.disk.mu.Lock()
	r.disk.dirtyVolume = true
	r.disk.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err == nil ||
		!strings.Contains(err.Error(), "was written since") {
		t.Fatalf("a resume of a checkout written since = %v, want it refused", err)
	}

	if claim, claimed, err := r.p.readGenerationClaim(theWorkspaceID, theNextGeneration); err != nil || !claimed ||
		claim.Instance != theResumed || claim.Phase != claimClaimed {
		t.Errorf("the generation's claim = %+v (%t, %v), want claimed by %s", claim, claimed, err, theResumed)
	}

	if _, err := os.Stat(r.p.jailFor(theResumed).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused resume made a jail: %v", err)
	}
}

// truncatingSealer opens a stream that fails before its end, as a sealed file cut short.
type truncatingSealer struct{ hexSealer }

func (truncatingSealer) Open(string, string, io.Reader) (io.Reader, error) {
	return io.MultiReader(strings.NewReader("the first bytes"), errReader{}), nil
}

// errReader fails every read.
type errReader struct{}

func (errReader) Read([]byte) (int, error) {
	return 0, errors.New("the sealed stream ends before its tag")
}

// A RESUME WHOSE RENAME'S ANSWER WAS LOST GIVES THE DISK BACK, AND IS ASKED AGAIN (#514): its record
// named the resume before the rename was asked, so the unwind returns the disk to its suspension and
// never discards it; its generation, claimed but never loaded, is resumed when asked again.
func TestAResumeWhoseRenameWasLostGivesTheDiskBack(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.disk.mu.Lock()
	r.disk.resumeLost = true
	r.disk.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err == nil ||
		!strings.Contains(err.Error(), "answer was lost") {
		t.Fatalf("a resume whose rename's answer was lost = %v", err)
	}

	if !slices.Contains(r.disk.calledSuspensions(), "return "+theResumed+" "+testDeployment+" "+theNextGeneration) ||
		slices.Contains(r.disk.discards(), theResumed) {
		t.Errorf("the store was asked %q and discarded %q, want the disk given back and nothing discarded",
			r.disk.calledSuspensions(), r.disk.discards())
	}

	if inst, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil || !inst.Running {
		t.Errorf("the resume asked again = %+v, %v; want it run", inst, err)
	}
}

// A WOKEN RESUME WHOSE VMM ENDED IS NEVER ANSWERED RUNNING OR NOTHING STARTED (#514): its guest ran,
// so it is could-not-tell, its VMM left for its workspace's destroy.
func TestAWokenResumeWhoseVMMEndedIsCouldNotTell(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatalf("the first resume = %v", err)
	}

	r.mu.Lock()
	vmm := r.vmm
	r.mu.Unlock()

	vmm.stop()

	before := len(r.disk.calledSuspensions())

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); !errors.Is(err,
		errResumedRanEnded) {
		t.Fatalf("a woken resume whose VMM ended = %v, want could-not-tell for it", err)
	}

	if after := r.disk.calledSuspensions(); len(after) != before {
		t.Errorf("a woken resume whose VMM ended asked the store %q", after[before:])
	}

	if _, found, err := r.p.Find(t.Context(), theResumed); err != nil || !found {
		t.Errorf("a woken resume whose VMM ended was torn down (%t, %v), want it left for its destroy", found, err)
	}
}

// A WOKEN RESUME WHOSE CLEANUP FAILED RUNS ON, AND ITS NEXT SUSPENSION FINISHES IT (#514): its guest
// runs its owner's work, so it is answered running and released, its record of the resume kept, and
// what kept its suspension goes before that VMM is suspended again.
func TestAWokenResumesCleanupIsFinishedByItsNextSuspension(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.disk.mu.Lock()
	r.disk.suspensionFails = map[string]error{"unresume ": errors.New("ceph: timed out")}
	r.disk.mu.Unlock()

	if inst, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil || !inst.Running {
		t.Fatalf("a woken resume whose cleanup failed = %+v, %v; want it running", inst, err)
	}

	if released, err := r.p.RestoredReleased(t.Context(), theResumed); err != nil || !released {
		t.Errorf("RestoredReleased of a woken resume whose cleanup failed = %t, %v; want true", released, err)
	}

	if res, err := resourcesOf(r.p.jailFor(theResumed)); err != nil || res.ResumedFrom == nil {
		t.Fatalf("the woken resume's record of its resume = %+v, %v; want it kept", res.ResumedFrom, err)
	}

	r.disk.mu.Lock()
	r.disk.suspensionFails = nil
	r.disk.mu.Unlock()

	r.suspendAgainAs(theResumed)

	before := len(r.disk.calledSuspensions())

	// ITS VMM IS TORN DOWN: a jail left recording both the resume and the suspension after it is one
	// releaseRoot keeps, so its teardown would be asked for ever.
	_, teardown, err := r.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theResumed, Generation: "bb22cc33dd44ee55ff6600778899aa11", Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("the next suspension of a woken resume whose cleanup failed = %v, %v; want its VMM torn down",
			teardown, err)
	}

	if calls := r.disk.calledSuspensions()[before:]; len(calls) == 0 ||
		calls[0] != "unresume "+theResumed+" "+testDeployment+" "+theNextGeneration {
		t.Errorf("the next suspension asked the store %q, want the resume's snapshot removed first", calls)
	}

	if _, found, err := r.p.findJail(theResumed); err != nil || found {
		t.Errorf("after its suspension the resumed VMM's jail is found %t (%v), want it removed", found, err)
	}
}

// A RESUME ON A HOST THAT CANNOT MAKE ITS SCRATCH, OR HAS NO ROOM FOR IT, IS REFUSED UNCLAIMED (#514).
func TestAResumeOnAHostThatCannotHoldItIsRefusedUnclaimed(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(r *resumeHarness){
		"no room":  func(r *resumeHarness) { r.p.freeBytes = room{r.p.scratchDir: {1 << 20, 1}}.free },
		"no tools": func(r *resumeHarness) { r.p.lookPath = func(string) (string, error) { return "", os.ErrNotExist } },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newResumeHarness(t)
			change(r)

			if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); !errors.Is(err,
				provider.ErrWorkspaceNotReady) || !strings.Contains(err.Error(), "is not resumed on this host") {
				t.Fatalf("a resume with %s = %v, want it not ready, asked again", name, err)
			}

			if _, claimed, err := r.p.readGenerationClaim(theWorkspaceID, theNextGeneration); claimed || err != nil {
				t.Errorf("a resume with %s claimed its generation (%t, %v)", name, claimed, err)
			}
		})
	}
}

// A RESUME'S SCRATCH IS JUDGED AGAINST THE JAIL FOUND (#514): one an earlier Firecracker build's name
// made is its own all the same, and released, where the jail this build would make is not it.
func TestAResumesScratchIsJudgedAgainstTheJailFound(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	earlier := jail{base: r.p.cfg.ChrootBase, execName: "firecracker-v1.15.0", id: theResumed}

	s, err := r.p.resumeScratchFor(theResumed, earlier)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.checkResume(theResumed, earlier); err != nil {
		t.Fatalf("a resume scratch of a jail under an earlier build's name: %v", err)
	}

	if err := s.checkResume(theResumed, r.p.jailFor(theResumed)); err == nil {
		t.Error("a resume scratch was judged its own against a jail it is not in")
	}

	if err := r.p.releaseScratch(t.Context(), earlier, theResumed, resources{ResumeScratch: &s}); err != nil {
		t.Errorf("releaseScratch of the jail found, under an earlier build's name: %v", err)
	}
}

// A RESUME WHOSE WAKE WAS ASKED SAYS ITS GUEST MAY HAVE RUN, WHETHER OR NOT ITS END FINISHED (#514): a
// teardown the store refused leaves nothing that would say so later, so the answer says it now.
func TestAResumeWhoseWakeWasAskedSaysSoWhenItsEndFails(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.guest.mu.Lock()
	r.guest.wakeAnswer = &guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyBarrier}
	r.guest.mu.Unlock()

	r.disk.mu.Lock()
	r.disk.suspensionFails = map[string]error{"return ": errors.New("ceph: timed out")}
	r.disk.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); !errors.Is(err,
		provider.ErrResumeMayHaveRun) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("a resume whose wake was asked and whose end failed = %v, want both said", err)
	}
}

// A WOKEN RESUME STILL RECORDING ITS RESUME WHOSE VMM ENDED IS COULD-NOT-TELL (#514): its guest ran,
// so it is never torn down as one that started nothing, its cleanup pending or not.
func TestAWokenResumeWithItsCleanupPendingWhoseVMMEndedIsCouldNotTell(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.disk.mu.Lock()
	r.disk.suspensionFails = map[string]error{"unresume ": errors.New("ceph: timed out")}
	r.disk.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatalf("a woken resume whose cleanup failed = %v", err)
	}

	r.mu.Lock()
	vmm := r.vmm
	r.mu.Unlock()

	vmm.stop()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); !errors.Is(err,
		errResumedRanEnded) {
		t.Fatalf("a woken resume, its cleanup pending, whose VMM ended = %v, want could-not-tell for it", err)
	}

	if _, found, err := r.p.Find(t.Context(), theResumed); err != nil || !found {
		t.Errorf("it was torn down (%t, %v), want it left for its destroy", found, err)
	}
}

// A VMM NEVER RESTORED IS RELEASED (#514): a golden build's or a job's runs at no barrier, so the
// plane's Find of one is never could-not-tell.
func TestAVMMNeverRestoredIsReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.onJailer = func(id string) { h.serveVMM(t, id) }

	inst, err := h.p.Launch(t.Context(), aSpec())
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if released, err := h.p.RestoredReleased(t.Context(), inst.ID); err != nil || !released {
		t.Errorf("RestoredReleased of a VMM never restored = %t, %v; want released", released, err)
	}
}

// A RESUME IS BOUND TO THE STORE ITS SUSPENSION WAS MADE IN (#2397): its checkout's check and its root's rename
// are that cluster's, the one its record names, whatever the configuration does meanwhile.
func TestAResumeIsBoundToItsSuspensionsStore(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatalf("ResumeWorkspace: %v", err)
	}

	r.disk.mu.Lock()
	stores, kernels := slices.Clone(r.disk.resumeStores), slices.Clone(r.disk.resolveStores)
	r.disk.mu.Unlock()

	if len(stores) < 2 || slices.ContainsFunc(stores, func(s string) bool { return s != "ceph:fake/billet-cache" }) {
		t.Errorf("the resume's checkout check and rename ran bound to %v, want each to its suspension's store", stores)
	}

	// ITS KERNEL TOO, READ UNDER THE BINDING, never before it.
	if len(kernels) == 0 || slices.ContainsFunc(kernels, func(s string) bool { return s != "ceph:fake/billet-cache" }) {
		t.Errorf("the resume's kernel was read bound to %v, want each read to its suspension's store", kernels)
	}
}

// A RESUME WHOSE STORE IS MEASURED ELSEWHERE IS REFUSED FOR GOOD BEFORE ANYTHING OF THE STORE IS READ (#2397): as
// an incompatible generation, never asked again, its kernel never read from a cluster that is not its own.
func TestAResumeElsewhereIsRefusedBeforeItReadsTheStore(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	r.disk.mu.Lock()
	r.disk.rootStore = "ceph:other/billet-cache"
	before := len(r.disk.kernelAsked)
	r.disk.mu.Unlock()

	_, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{})
	if !errors.Is(err, errSnapshotIncompatible) || errors.Is(err, provider.ErrWorkspaceNotReady) {
		t.Fatalf("a resume whose store is elsewhere answered %v, want it incompatible, never asked again", err)
	}

	r.disk.mu.Lock()
	kernels := slices.Clone(r.disk.kernelAsked[before:])
	r.disk.mu.Unlock()

	if len(kernels) != 0 {
		t.Errorf("the refused resume read the kernels %v, want none", kernels)
	}

	// AND ONE WHOSE STORE CANNOT BE READ IS ASKED AGAIN.
	unread := newResumeHarness(t)

	unread.disk.mu.Lock()
	unread.disk.rootStoreErr = errors.New("ceph: read the monitor map: timed out")
	unread.disk.mu.Unlock()

	if _, err := unread.p.ResumeWorkspace(t.Context(), aResumeSpec(t), unread.ev, hexSealer{}); !errors.Is(err,
		provider.ErrWorkspaceNotReady) || errors.Is(err, errSnapshotIncompatible) {
		t.Errorf("a resume whose store cannot be read answered %v, want it asked again", err)
	}
}

// A RESUME OF A RECORD NAMING NO STORE READS ITS KERNEL BOUND ALL THE SAME (#2397), to the store its disk is in now,
// and is still refused as incompatible, since nothing says where it was made.
func TestAResumeOfARecordNamingNoStoreIsBoundAndRefused(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t, func(res *resources) { res.RootStore = "" })

	r.disk.mu.Lock()
	before := len(r.disk.resolveStores)
	r.disk.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); !errors.Is(err,
		errSnapshotIncompatible) {
		t.Errorf("a resume of a record naming no store answered %v, want it incompatible", err)
	}

	r.disk.mu.Lock()
	kernels := slices.Clone(r.disk.resolveStores[before:])
	r.disk.mu.Unlock()

	if len(kernels) == 0 || slices.ContainsFunc(kernels, func(s string) bool { return s != "ceph:fake/billet-cache" }) {
		t.Errorf("the resume's kernel was read bound to %q, want every read bound to its disk's store", kernels)
	}
}

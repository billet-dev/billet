package firecracker

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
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

	mu      sync.Mutex
	vmm     *fakeVMM
	mounted map[string]string
	chowned map[string]int
}

func newResumeHarness(t *testing.T) *resumeHarness {
	t.Helper()

	h, guest, _, _, _ := suspendTestHarness(t)

	ev, teardown, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("the suspension a resume is made of = %v, %v", teardown, err)
	}

	r := &resumeHarness{harness: h, guest: guest, ev: ev, mounted: map[string]string{}, chowned: map[string]int{}}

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
		r.vmm = v
		r.mu.Unlock()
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

	inst, err := r.p.resumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{})
	if err != nil || inst == nil || !inst.Running || inst.ID != theResumed {
		t.Fatalf("resumeWorkspace = %+v, %v; want %s running", inst, err, theResumed)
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

	// THE LOAD READ THE SCRATCH'S FILES, WHICH HOLD WHAT THE GENERATION OPENS TO, the VMM's to read.
	r.mu.Lock()
	vmm := r.vmm
	r.mu.Unlock()

	body, ok := vmm.bodyPut("/snapshot/load")
	if !ok || body["snapshot_path"] != "/"+resumeMount+"/"+resumeStateFile {
		t.Errorf("the VMM was asked to load %v, want the resume's scratch", body)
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
		"clean " + theCheckout, "resume " + theNextGeneration, "unresume " + theResumed,
		"unsnapshot-volume " + theCheckout,
	} {
		if !slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, want) }) {
			t.Errorf("the store was asked %q, want %q among it", calls, want)
		}
	}

	// ASKED AGAIN, IT IS ANSWERED, NOTHING DONE TWICE.
	before := len(r.disk.calledSuspensions())

	if again, err := r.p.resumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil ||
		!again.Running {
		t.Errorf("the resume asked again = %+v, %v", again, err)
	}

	if after := r.disk.calledSuspensions(); len(after) != before {
		t.Errorf("the resume asked again asked the store %q", after[before:])
	}

	if released, err := r.p.restoredReleased(t.Context(), theResumed); err != nil || !released {
		t.Errorf("restoredReleased = %t, %v; want released", released, err)
	}
}

// A GENERATION RUNS AT MOST ONCE (#514): a resume of it into another VMM is refused before anything
// is made, whatever became of the first.
func TestAGenerationResumedIsNeverResumedAgain(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	if _, err := r.p.resumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatal(err)
	}

	other := aResumeSpec(t)
	other.Name = provider.InstanceName("6e6e6e6e6e6e6e6e6e6e6e6e6e6e6e6e")

	before := len(r.disk.calledSuspensions())

	if _, err := r.p.resumeWorkspace(t.Context(), other, r.ev, hexSealer{}); err == nil ||
		!strings.Contains(err.Error(), "runs at most once") {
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
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newResumeHarness(t)
			spec, ev := aResumeSpec(t), r.ev

			var sealer provider.GenerationSealer = hexSealer{}

			tc.change(r, &spec, &ev, &sealer)

			before := len(r.disk.calledSuspensions())

			if _, err := r.p.resumeWorkspace(t.Context(), spec, ev, sealer); err == nil ||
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

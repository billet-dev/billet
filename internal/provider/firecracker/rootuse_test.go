package firecracker

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// A JOB'S OWN ROOT IS THE ONLY ONE A POOL MAY TAKE (#707): every launch whose disk is kept
// in, or published to, the site's store is RootForStore, the zero.
func TestOnlyAJobsOwnRootIsForAJob(t *testing.T) {
	t.Parallel()

	job := aSpec()

	cases := []struct {
		name    string
		spec    func() provider.Spec
		restore bool
		want    RootUse
	}{
		{"a job", func() provider.Spec { return job }, false, RootForJob},
		{"a restore", func() provider.Spec { return job }, true, RootForStore},
		{"a golden build", aGoldenBuild, false, RootForStore},
		{"a workspace's workload", func() provider.Spec {
			s := job
			s.Workload = provider.WorkloadWorkspace

			return s
		}, false, RootForStore},
		{"a browser's workload", func() provider.Spec {
			s := job
			s.Workload = provider.WorkloadBrowser

			return s
		}, false, RootForStore},
		{"a completion root", func() provider.Spec {
			s := job
			s.CompletionRoot = true

			return s
		}, false, RootForStore},
		{"a workspace", func() provider.Spec {
			s := job
			s.Workspace = &provider.WorkspaceSpec{}

			return s
		}, false, RootForStore},
		{"a browser session", func() provider.Spec {
			s := job
			s.Browser = &provider.BrowserSpec{}

			return s
		}, false, RootForStore},
	}

	for _, c := range cases {
		if got := rootUseOf(c.spec(), c.restore); got != c.want {
			t.Errorf("%s: rootUseOf = %d, want %d", c.name, got, c.want)
		}
	}

	if RootUse(0) != RootForStore {
		t.Fatal("the zero RootUse is not RootForStore, so a use never chosen would be a job's")
	}
}

// A JOB'S ROOT IS MADE ON THE DISK FOR JOBS, AND ITS JAIL RECORDS THAT DISK'S STORE (#707);
// a golden build's on the disk for the store. Each disk resolves the tier's image to a
// generation of its own, so the one cloned is the one the chosen disk answered.
func TestALaunchMakesItsRootOnTheDiskForItsUse(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name   string
		golden bool
	}{{"a job", false}, {"a golden build", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			jobs := &fakeDisk{device: "/dev/thin0", rootStore: "thin", resolved: "ubuntu-2404-x64@g7"}
			store := &fakeDisk{device: "/dev/rbd9", rootStore: "ceph:store/billet-cache",
				resolved: "ubuntu-2404-x64@g8"}
			h.disk.jobDisk, h.disk.storeDisk = jobs, store

			if c.golden {
				h.launchGolden(t)
			} else {
				h.launch(t)
			}

			onStore, onJobs, onOwn := store.rootClones(), jobs.rootClones(), h.disk.rootClones()

			res, err := resourcesOf(h.p.jailFor(theInstance))
			if err != nil {
				t.Fatal(err)
			}

			wantStore, wantJobs := []string{"ubuntu-2404-x64@g8 -> " + theInstance}, []string(nil)
			wantRecord := "ceph:store/billet-cache"

			if !c.golden {
				wantStore, wantJobs = nil, []string{"ubuntu-2404-x64@g7 -> " + theInstance}
				wantRecord = "thin"
			}

			if !slices.Equal(onStore, wantStore) || !slices.Equal(onJobs, wantJobs) || len(onOwn) != 0 {
				t.Errorf("cloned %v on the store's disk, %v on the jobs' and %v on the provider's own, want %v, %v "+
					"and none", onStore, onJobs, onOwn, wantStore, wantJobs)
			}

			if res.RootStore != wantRecord {
				t.Errorf("the jail records its root disk made in %q, want %q", res.RootStore, wantRecord)
			}
		})
	}
}

// A GOLDEN BUILD WHOSE DISK WAS MADE ON A POOL IS NEVER CAPTURED, AND ITS GUEST IS NEVER
// PAUSED FOR IT (#707): a node that put one there before its launches were routed holds a
// volume no store can publish.
func TestACaptureRefusesADiskNotMadeWhereGoldensAreKept(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.jobDisk = &fakeDisk{device: "/dev/thin0", rootStore: "thin"}
	_, vmm := h.launchGolden(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.RootStore = "thin"
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	_, err = h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err == nil || !strings.Contains(err.Error(), "never captured") {
		t.Fatalf("Capture of a disk made on a pool = %v, want it refused", err)
	}

	if state := vmm.currentState(); state == "Paused" {
		t.Fatal("the guest was paused for a capture it was refused")
	}

	for _, call := range vmm.calls() {
		if call == "PATCH /vm" {
			t.Fatalf("the guest was paused, or resumed, for a capture it was refused before its pause: %v",
				vmm.calls())
		}
	}

	if published, _, _ := h.disk.goldenCalls(); len(published) != 0 {
		t.Fatalf("a refused capture published %v", published)
	}
}

// A CAPTURE'S STORE CHECK HOLDS A JAIL WITH NO RECORD AS BEFORE, AND REFUSES WHAT IT CANNOT
// TELL (#707): a store that cannot be named, or a disk that cannot name one, refuses.
func TestGoldenStoreHoldsJudgesEveryRecord(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.jobDisk = &fakeDisk{device: "/dev/thin0", rootStore: "thin"}

	if err := h.p.goldenStoreHolds(t.Context(), theInstance, resources{}); err != nil {
		t.Errorf("a jail with no record = %v, want it judged as before stores were recorded", err)
	}

	if err := h.p.goldenStoreHolds(t.Context(), theInstance,
		resources{RootStore: "ceph:fake/billet-cache"}); err != nil {
		t.Errorf("a jail recorded in the store goldens are kept in = %v", err)
	}

	if err := h.p.goldenStoreHolds(t.Context(), theInstance, resources{RootStore: "thin"}); err == nil ||
		!strings.Contains(err.Error(), "never captured") {
		t.Errorf("a jail recorded on the pool = %v, want it refused", err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreErr = errors.New("the cluster did not answer")
	h.disk.mu.Unlock()

	if err := h.p.goldenStoreHolds(t.Context(), theInstance,
		resources{RootStore: "ceph:fake/billet-cache"}); err == nil ||
		!strings.Contains(err.Error(), "did not answer") {
		t.Errorf("a store that cannot be named = %v, want could-not-tell, which refuses", err)
	}
}

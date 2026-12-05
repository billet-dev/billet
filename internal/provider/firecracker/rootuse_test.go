package firecracker

import (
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
// a golden build's is made on the provider's own disk, the store's.
func TestALaunchMakesItsRootOnTheDiskForItsUse(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name   string
		golden bool
	}{{"a job", false}, {"a golden build", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			jobs := &fakeDisk{device: "/dev/thin0", rootStore: "thin"}
			h.disk.jobDisk = jobs

			if c.golden {
				h.launchGolden(t)
			} else {
				h.launch(t)
			}

			onStore, onJobs := h.disk.rootClones(), jobs.rootClones()

			res, err := resourcesOf(h.p.jailFor(theInstance))
			if err != nil {
				t.Fatal(err)
			}

			wantStore, wantJobs, wantRecord := 1, 0, "ceph:fake/billet-cache"
			if !c.golden {
				wantStore, wantJobs, wantRecord = 0, 1, "thin"
			}

			if len(onStore) != wantStore || len(onJobs) != wantJobs {
				t.Errorf("cloned on the store's disk %v and on the jobs' disk %v, want %d and %d", onStore, onJobs,
					wantStore, wantJobs)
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

	if published, _, _ := h.disk.goldenCalls(); len(published) != 0 {
		t.Fatalf("a refused capture published %v", published)
	}
}

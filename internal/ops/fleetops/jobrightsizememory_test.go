package fleetops

import (
	"bytes"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// rightsizeOf is the report's one job, read from a.
func rightsizeOf(t *testing.T, a *alloc.Allocator) rightsizeJob {
	t.Helper()

	report, err := buildRightsize(t.Context(), a, rightsizeTiers, reportNow.Add(-7*24*time.Hour), reportNow,
		newRightsizeProgress(reportNow))
	if err != nil {
		t.Fatalf("buildRightsize: %v", err)
	}
	if len(report.Jobs) != 1 {
		t.Fatalf("jobs = %+v, want one", report.Jobs)
	}

	return report.Jobs[0]
}

// A KEPT PEAK IS READ AS THE REPORT'S HEAD WOULD BE (#1043): the backfill, by the node's rules, leaves
// every figure the recommendation rests on as it was, for whole reports and partial ones alike.
func TestTheBackfillLeavesTheRecommendationAsTheHeadsReadMadeIt(t *testing.T) {
	t.Parallel()

	for name, adjust := range map[string]func(int, *fixedJob){
		"whole":   nil,
		"partial": func(_ int, j *fixedJob) { j.guestPartial = true },
		"mixed":   func(i int, j *fixedJob) { j.guestPartial = i%3 == 0 },
	} {
		a := fixedAllocator(t, runsOf("test", 40, 0.05, 0.10, 2.0, adjust))
		before := rightsizeOf(t, a)

		if err := backfillGuestMemory(t.Context(), a, &bytes.Buffer{}); err != nil {
			t.Fatalf("%s: backfillGuestMemory: %v", name, err)
		}
		pending, _, err := a.GuestReportsWithoutMemory(t.Context(), "", 100)
		if err != nil || len(pending) != 0 {
			t.Fatalf("%s: %d reports are still without a peak (%v)", name, len(pending), err)
		}

		if after := rightsizeOf(t, a); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: after the backfill the job reads\n%+v\nwant, as the heads read it,\n%+v", name, after, before)
		}
	}
}

// A KEPT PEAK IS WHAT IS READ, NOT THE REPORT BESIDE IT, and one its node did not keep whole counts for
// nothing.
func TestAKeptPeakIsReadInPlaceOfItsReport(t *testing.T) {
	t.Parallel()

	jobs := runsOf("test", 40, 0.05, 0.10, 2.0, nil)
	a := fixedAllocator(t, jobs)

	// Every report's head says 10%; the kept rows say 90% for the whole and 1% for the partial ones.
	rows := make([]alloc.LeaseGuestMemory, 0, len(jobs))
	for i := range jobs {
		m := alloc.GuestMemory{KeptWhole: true, Samples: 3, PeakUsedBytes: 9, PeakTotalBytes: 10}
		if i < 10 {
			m = alloc.GuestMemory{Samples: 3, PeakUsedBytes: 1, PeakTotalBytes: 100}
		}
		rows = append(rows, alloc.LeaseGuestMemory{LeaseID: jobs[i].lease, Memory: m})
	}
	if n, err := a.RecordGuestMemories(t.Context(), rows); err != nil || n != len(rows) {
		t.Fatalf("RecordGuestMemories = %d, %v", n, err)
	}

	job := rightsizeOf(t, a)
	if job.GuestRuns != 30 || job.GuestP95 == nil || *job.GuestP95 != 0.9 {
		t.Errorf("read %d runs at %v, want the 30 kept whole at 90%%", job.GuestRuns, job.GuestP95)
	}
	if want := int64(math.Ceil(0.9 * float64(16*gb))); job.GuestNeedP95 == nil || *job.GuestNeedP95 != want {
		t.Errorf("the need read %v, want 90%% of the charged 16 GB", job.GuestNeedP95)
	}
}

// Package rightsize recommends a tier for each job from what it measurably used (#519): what
// `billet jobs rightsize` prints, the site's sizing page writes and the API answers, one rule for
// all three. It reads the ledger only through what it is handed: the window's jobs, and their
// runs' detail from a Details.
package rightsize

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/usage"
)

// Details reads the per-run detail of a window's jobs in pages (alloc.Allocator.JobDetails).
type Details interface {
	JobDetails(ctx context.Context, from, until time.Time, each func(*alloc.JobDetail) error) error
}

// Progress is told how far a Build has read: the phase it is in, how many runs it will read in
// detail, and each one read. A nil Progress is told nothing.
type Progress interface {
	Enter(phase string)
	ToRead(n int)
	ReadOne()
}

// resultCanceled is GitHub's word for a run somebody stopped, which says nothing of its shape.
const resultCanceled = "canceled"

// quiet is a Progress that is told nothing.
type quiet struct{}

func (quiet) Enter(string) {}
func (quiet) ToRead(int)   {}
func (quiet) ReadOne()     {}

// The phases a Build reads in, in the words a progress says.
const (
	PhaseListing  = "listing the window's jobs"
	PhaseReading  = "reading the runs' detail from the ledger"
	PhaseDecoding = "decoding a run's detail"
)

// The thresholds a recommendation is made by. They are printed in the report and
// stated in the docs, because a recommendation nobody can check is a guess. Each
// fraction is of the job's charged shape, or of the memory its guest saw.
const (
	// rightsizeMinSamples is the fewest measured runs a recommendation is made from,
	// and the fewest runs a memory figure is judged from.
	rightsizeMinSamples = 10
	// A confidence is low from the minimum, medium from rightsizeMediumSamples and
	// high from rightsizeHighSamples.
	rightsizeMediumSamples = 30
	rightsizeHighSamples   = 100
	// rightsizeCoverage is how much of a job's run its host series must cover for
	// the run to be measured; less is a run whose busiest part may be the missing
	// one.
	rightsizeCoverage = 0.90
	// rightsizeMemoryNear is the guest's memory use at p95 that asks for a larger
	// tier: a job this close to its limit is one larger input away from being killed.
	rightsizeMemoryNear = 0.90
	// rightsizeBusyHigh and rightsizePressureHigh are the CPU busy fraction at p90
	// and the share of the lease's life some task stalled for CPU at p90, either of
	// which says the job is CPU-bound; the first only on more than one vCPU, since one
	// busy thread fills one.
	rightsizeBusyHigh     = 0.85
	rightsizePressureHigh = 0.25
	// rightsizeBusyIdle and rightsizeMemoryIdle are the fractions at or under which a
	// job's CPU, and its memory, are idle on its tier, each judged alone.
	rightsizeBusyIdle   = 0.30
	rightsizeMemoryIdle = 0.45
	// rightsizeTarget is how full a smaller tier may be at those percentiles, so a
	// recommendation does not move a job straight back to the edge.
	rightsizeTarget = 0.70
)

// The recommendations, in the words `billet migrate workflows --rightsize` reads.
const (
	Smaller = "smaller"
	Larger  = "larger"
	Keep    = "keep"
	None    = "none"
)

// The confidences a recommendation is made with, by its sample count; empty with none.
const (
	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"
)

// Where the memory a recommendation rests on was read: the job's own VM, or its host; empty for neither.
const (
	MemoryGuest = "guest"
	MemoryHost  = "host"
)

// Recommendations are every recommendation (#2111), which the API's words are held to.
func Recommendations() []string { return []string{Smaller, Larger, Keep, None} }

// Confidences are every confidence, the empty one of no recommendation included.
func Confidences() []string { return []string{"", ConfidenceLow, ConfidenceMedium, ConfidenceHigh} }

// MemorySources are every source of a recommendation's memory, the empty one of neither included.
func MemorySources() []string { return []string{"", MemoryGuest, MemoryHost} }

// Covers says what the figures are, in the report itself.
//
// THE MEMORY A RECOMMENDATION READS IS THE GUEST'S, measured on the reference
// deployment on 2026-11-04: over 4,262 runs of 43 jobs the host's memory peak at p95
// ran from 50% to 284% of the job's memory and 0 of 7,360 jobs that week were OOM
// killed, because the peak counts the page cache and the VMM, while the guest's own
// highest use ran from 12% to 61%. The host peak only ever proves a job small.
//
// THE CPU IS THE HOST SERIES OVER THE JOB'S OWN WINDOW, because the usage summary's
// window is the lease's whole life, which on a pooled runner ran up to 1,600 times
// the job's duration the same week.
const Covers = "Covers the jobs GitHub started on a runner of this deployment in the window, per " +
	"repository, workflow and job, a matrix's legs each its own job. The current tier is the tier of the " +
	"job's newest run, and only runs on it count, since a run on another shape says nothing about this one. " +
	"A canceled run, a run with no result and a run billet's own infrastructure disrupted are left out. A run " +
	"is measured when the host's per-sample series covers at least 90% of it, from GitHub starting it to its " +
	"result, and the whole recorded intervals inside it cover as much, so a run of a few intervals is not; the " +
	"series is kept for server.job_series_retention. CPU busy is the job's cgroup CPU over those intervals " +
	"(the guest's vCPUs and its VMM's threads) over the charged vCPUs, so the VMM can take it past 100%, and a " +
	"smaller tier is sized by that CPU in whole cores. Only runs at the newest run's charged shape count. " +
	"Memory is what the job's own VM reported as the most it used, MemTotal less MemAvailable, over the memory " +
	"it saw, read only from a report the node kept whole; the job runs as root there, so it is labelled as the " +
	"VM's and only ever advises. The host's peak counts the page cache and the VMM, so it decides nothing but " +
	"that a job stayed small; an OOM kill is the host's. Less memory also leaves less page cache, whose worth to " +
	"a job nothing here measures. CPU pressure is over the lease's whole life. A " +
	"candidate tier is one that differs from the current tier only in its name, its vCPUs and memory, and how " +
	"many of it are kept warm, run at once or reserved: every other setting is the same, its disk, shared " +
	"memory and BuildKit cache mount limit are no smaller, the architecture can be told from its settings or " +
	"its image, and a trusted tier must allow the workflow. GitHub's " +
	"runner group settings are not read, and may still refuse a repository."

// Thresholds words the thresholds for a person.
func Thresholds() string {
	return fmt.Sprintf("No recommendation under %d measured runs, or for a job not measured. Confidence: low from "+
		"%d runs, medium from %d, high from %d, counting only the runs whose own VM reported its memory where the "+
		"recommendation rests on that. CPU and memory are judged apart, and a tier has to hold both. Larger: any OOM "+
		"kill (over the memory limit), memory reported by the job's own VM at p95 at %.0f%% or more over %d runs or "+
		"more (near the memory limit), or CPU busy at p90 at %.0f%% or more on more than one vCPU or CPU pressure at "+
		"p90 at %.0f%% or more (CPU-bound). One vCPU that is full says nothing of a second, since one busy thread "+
		"fills it, and the reason says so. Smaller: CPU busy at p90 at %.0f%% or less (fewer vCPUs), or memory at p95 "+
		"at %.0f%% or less (less memory), either as the job's own VM reported it or as the host's peak, to the "+
		"smallest candidate that what is idle would fill to no more than %.0f%%, with no less of what is not idle; "+
		"where none is configured, the size that would hold it is said. Otherwise keep.",
		rightsizeMinSamples, rightsizeMinSamples, rightsizeMediumSamples, rightsizeHighSamples,
		100*rightsizeMemoryNear, rightsizeMinSamples, 100*rightsizeBusyHigh, 100*rightsizePressureHigh,
		100*rightsizeBusyIdle, 100*rightsizeMemoryIdle, 100*rightsizeTarget)
}

// Report is one report over one window.
type Report struct {
	From, Until time.Time
	Partial     bool
	// DeletedThrough is the latest finish of a job a retention deleted, where the window
	// begins before it; zero otherwise. Whoever builds the report sets it.
	DeletedThrough time.Time
	Jobs           []Job
}

// Job is one job's figures on its current tier and what they recommend.
// A figure with nothing behind it is nil, never zero.
type Job struct {
	Repository, Workflow, Job string
	// Admission is what a reader is admitted to the job by: its repository's ids
	// proved for its runs, and Repository (#519). One name's jobs under two
	// repositories GitHub knows apart are two jobs.
	Admission alloc.JobRepository
	Tier      string
	// RunsOn is the tier's name on its target, and VCPU and Memory the job's
	// charged shape, from its newest run; RunsOn is empty for a tier this
	// configuration does not hold.
	RunsOn string
	VCPU   int64
	Memory int64
	// TierVCPU and TierMemory are the current tier's configured shape, which a fallback
	// may have bought more than, and zero for a tier this configuration does not hold.
	TierVCPU, TierMemory int64
	// Samples is the measured runs on the tier at its newest charged shape, which
	// every figure but the host's counts is over; OtherTiers is the runs on other
	// tiers, and OtherShapes the runs on this one at another charged shape, before a
	// resize or on another shape a fallback bought. The runs that were not measured
	// are counted by why: no usage report the host could read CPU from, no series
	// kept (its detail retired, or none sent), or a series that does not cover the
	// run.
	Samples, OtherTiers, OtherShapes int
	NoReport, NoSeries, Uncovered    int
	// BusyP90 is the CPU over the charged vCPUs, and DemandP90 the CPU in whole
	// cores, which is what a smaller tier is sized by.
	BusyP90   *float64
	DemandP90 *float64
	// GuestRuns is how many samples have a report the node kept whole from the
	// job's own VM; GuestP95 is the most memory the VM said it used at p95, over
	// what it saw, and GuestNeedP95 the charged memory that use comes to.
	GuestRuns    int
	GuestP95     *float64
	GuestNeedP95 *int64
	// HostRuns is how many samples the host measured memory for; HostP95 is its
	// peak at p95 over the charged memory, and HostPeakP95 in bytes.
	HostRuns    int
	HostP95     *float64
	HostPeakP95 *int64
	// OOMKills is over the OOMMeasured runs whose host counts them, one whose series
	// measured nothing else among them: a run killed early is one a series covers badly.
	OOMKills    int64
	OOMMeasured int
	// PressureP90 is over the PressureMeasured samples whose host measured it.
	PressureP90      *float64
	PressureMeasured int
	// Recommendation is one of the rightsize words, Reason why, and Confidence the
	// sample count's word, empty with no recommendation.
	Recommendation, Reason, Confidence string
	// RestsOn is how many runs Confidence counts: the samples, or the fewer whose own VM
	// reported its memory where the recommendation rests on that.
	RestsOn int
	// Recommended is the tier to move to, nil when none fits or none is asked for.
	Recommended *config.Tier
	// MemorySource is "guest" when the memory a recommendation rests on is what the
	// job's own VM reported, "host" when it is the host's, and empty for neither.
	MemorySource string
}

// rightsizeRun is one measured run's figures. A figure the run has not got is
// false in its flag, never zero.
type rightsizeRun struct {
	busy, cores float64
	// guest: the most of its memory the job's own VM said it used, as a fraction
	// and as the charged memory that comes to.
	guest     bool
	guestFrac float64
	guestNeed int64
	host      bool
	hostPeak  int64
	pressure  bool
	stalled   float64
}

// Why a run on the current tier was not measured.
const (
	runMeasured = iota
	runNoReport
	runNoSeries
	runUncovered
)

// Build recommends for each job of facts, the window's jobs as alloc.JobFacts read them and
// whether it cut them, reading the detail of the runs that count from details.
//
// THE WINDOW'S DETAIL IS READ IN PAGES, ONCE (alloc.JobDetails), never a run at a
// time: a run's series and its VM's report each read in a transaction of their
// own, beside a running control plane, did not finish a week of the reference
// deployment's jobs in 100 seconds (#1016).
func Build(ctx context.Context, details Details, tiers []config.Tier, facts []alloc.JobFact, partial bool,
	from, until time.Time, progress Progress,
) (Report, error) {
	if progress == nil {
		progress = quiet{}
	}

	type jobKey struct {
		repo          string
		ids           alloc.RepositoryIDs
		workflow, job string
	}

	grouped := map[jobKey][]*alloc.JobFact{}
	for i := range facts {
		f := &facts[i]
		k := jobKey{f.Repo, f.Admission.IDs, f.Workflow(), f.JobName}
		grouped[k] = append(grouped[k], f)
	}

	// Only the runs on a job's current tier and shape that say something about it
	// are read in detail; a job's history elsewhere costs only its rows' read.
	newest := map[jobKey]*alloc.JobFact{}
	wanted := map[string]*alloc.JobFact{}
	for k, runs := range grouped {
		n := newestRun(runs)
		newest[k] = n
		for _, f := range runs {
			if f.Tier == n.Tier && f.VCPU == n.VCPU && f.Memory == n.Memory && rightsizeRunCounts(f) &&
				rightsizeRunReported(f) {
				wanted[f.LeaseID] = f
			}
		}
	}

	// THE DETAIL IS READ FROM THE OLDEST RUN WANTED, not from the window's start: a
	// window JobFacts cut short, and the history before the runs that count, hold
	// rows that cannot change the report.
	detailFrom := until
	for _, f := range wanted {
		if f.StartedAt.Before(detailFrom) {
			detailFrom = f.StartedAt
		}
	}

	progress.ToRead(len(wanted))
	read := make(map[string]rightsizeRead, len(wanted))
	if len(wanted) > 0 {
		progress.Enter(PhaseReading)
		if err := details.JobDetails(ctx, detailFrom, until, func(d *alloc.JobDetail) error {
			f, ok := wanted[d.LeaseID]
			if !ok {
				return nil
			}
			progress.Enter(PhaseDecoding)
			run, why, err := rightsizeRunOf(f, d)
			if err != nil {
				return err
			}
			read[d.LeaseID] = rightsizeRead{run: run, why: why}
			progress.ReadOne()
			progress.Enter(PhaseReading)

			return nil
		}); err != nil {
			return Report{}, err
		}
	}

	out := Report{From: from, Until: until, Partial: partial}
	for k, runs := range grouped {
		out.Jobs = append(out.Jobs, rightsizeJobOf(alloc.JobRepository{Name: k.repo, IDs: k.ids}, k.workflow, k.job,
			newest[k], runs, read, tiers))
	}
	slices.SortFunc(out.Jobs, func(x, y Job) int {
		return cmp.Or(cmp.Compare(x.Repository, y.Repository), cmp.Compare(x.Workflow, y.Workflow),
			cmp.Compare(x.Job, y.Job), cmp.Compare(x.Admission.IDs.RepositoryID, y.Admission.IDs.RepositoryID))
	})

	return out, nil
}

// newestRun is the run a job's current tier and shape are read from.
func newestRun(runs []*alloc.JobFact) *alloc.JobFact {
	return slices.MaxFunc(runs, func(x, y *alloc.JobFact) int {
		return cmp.Or(x.StartedAt.Compare(y.StartedAt), cmp.Compare(x.LeaseID, y.LeaseID))
	})
}

// rightsizeRead is what one run's detail came to: its figures, or why it was not
// measured.
type rightsizeRead struct {
	run rightsizeRun
	why int
}

// rightsizeJobOf decides for one job from its runs and what their detail came to.
// A run whose detail was wanted and never read had none kept.
func rightsizeJobOf(admission alloc.JobRepository, workflow, job string, newest *alloc.JobFact,
	runs []*alloc.JobFact, read map[string]rightsizeRead, tiers []config.Tier,
) Job {
	out := Job{Repository: admission.Name, Admission: admission, Workflow: workflow, Job: job, Tier: newest.Tier,
		VCPU: newest.VCPU, Memory: newest.Memory}

	var measured []rightsizeRun
	for _, f := range runs {
		switch {
		case f.Tier != newest.Tier:
			out.OtherTiers++

			continue
		// A RUN AT ANOTHER CHARGED SHAPE IS ANOTHER QUESTION: a tier resized under
		// its name, or a fallback that bought another shape, says nothing about how
		// full the shape the job has now is.
		case f.VCPU != newest.VCPU || f.Memory != newest.Memory:
			out.OtherShapes++

			continue
		}
		// BEFORE ITS RESULT IS JUDGED: a run killed for memory can end as billet's own
		// failure, or with no result at all, and was killed all the same.
		if u := f.Usage; u != nil && u.Measured(alloc.UsageOOM) {
			out.OOMMeasured++
			out.OOMKills += u.OOMKills
		}
		if !rightsizeRunCounts(f) {
			continue
		}
		run, why := rightsizeRun{}, runNoReport
		if rightsizeRunReported(f) {
			r, ok := read[f.LeaseID]
			run, why = r.run, r.why
			if !ok {
				why = runNoSeries
			}
		}
		switch why {
		case runNoReport:
			out.NoReport++
		case runNoSeries:
			out.NoSeries++
		case runUncovered:
			out.Uncovered++
		default:
			measured = append(measured, run)
		}
	}

	current := tierNamed(tiers, newest.Tier)
	if current != nil {
		out.RunsOn = current.ScaleSetName()
		out.TierVCPU, out.TierMemory = int64(current.VCPU), int64(current.Memory)
	}
	summarizeRuns(&out, measured)
	recommend(&out, current, tiers)

	return out
}

// rightsizeRunCounts says whether a run says anything about its shape. A failed run
// does, since being killed for memory is how a job fails; a canceled one was stopped
// by somebody, and one billet disrupted by billet.
func rightsizeRunCounts(f *alloc.JobFact) bool {
	return f.Result != "" && f.Result != resultCanceled && !f.Attributed()
}

// rightsizeRunReported says whether the host's usage report has what a run is
// measured against: its CPU, its charged shape and its duration. A run without
// them is never read as one that used nothing.
func rightsizeRunReported(f *alloc.JobFact) bool {
	u := f.Usage
	d, ok := f.Duration()

	return u != nil && u.Measured(alloc.UsageCPU) && f.VCPU > 0 && f.Memory > 0 && ok && d > 0
}

// RunWindowOf is what a run's series says of the run from from to to, as a ledger row keeps it
// (#2104): the one derivation the control plane's sweep, `billet jobs run-windows backfill` and a
// read of the series itself share, so a row reads back to the judgement its series would have
// made. A series this binary cannot place on the host's clock (an older node's, or one that does
// not decode) is unreadable, which a reader counts as no series rather than failing the report
// of every other job.
func RunWindowOf(codec int, data []byte, from, to time.Time) alloc.JobRunWindow {
	tl, err := usage.TimelineOf(codec, data)
	if err != nil {
		return alloc.JobRunWindow{}
	}
	rw := tl.RunWindowOf(from, to)

	return alloc.JobRunWindow{Readable: true, Span: rw.Span, Covered: rw.Covered, Inner: rw.Inner,
		InnerSpan: rw.InnerSpan, InnerCovered: rw.InnerCovered, InnerCPUMicros: rw.InnerCPUMicros}
}

// runCores is the cores a run used, read from what its series says of its window, and whether the
// series measures it: covering at least rightsizeCoverage of it, and its whole recorded intervals
// inside it covering as much (#519), which hold none of what its edges share with the time around
// it. A series is kept a point every few seconds, so a run a few intervals long, whose edges could
// be busy or idle for all the series can tell, is not measured, never spread thin.
func runCores(w alloc.JobRunWindow) (float64, bool) {
	if w.Span <= 0 || float64(w.Covered) < rightsizeCoverage*float64(w.Span) {
		return 0, false
	}
	if !w.Inner || float64(w.InnerSpan) < rightsizeCoverage*float64(w.Span) {
		return 0, false
	}

	// THE INTERVALS THE HOST SAW INSIDE IT, not only their span: a gap inside counts against it.
	if w.InnerCovered <= 0 || float64(w.InnerCovered) < rightsizeCoverage*float64(w.Span) {
		return 0, false
	}

	return float64(w.InnerCPUMicros) / float64(w.InnerCovered.Microseconds()), true
}

// runWindowOf is what a run's series says of its run: the ledger's row where one is kept for the
// job's window, otherwise the series read and derived here by the same rule, and nil where no
// series is kept. A row the ledger cannot read back stops the report.
func runWindowOf(f *alloc.JobFact, d *alloc.JobDetail) (*alloc.JobRunWindow, error) {
	kept, err := d.RunWindow()
	if err != nil || kept != nil {
		return kept, err
	}

	series, err := d.Series()
	if err != nil || series == nil {
		return nil, err
	}
	w := RunWindowOf(series.Codec, series.Data, f.StartedAt, f.ResultAt)

	return &w, nil
}

// rightsizeRunOf is one reported run's figures from its detail: what its host series says of the
// job's window, and the report from its own VM, read only once the series has measured the run.
// A row the ledger cannot read back stops the report.
func rightsizeRunOf(f *alloc.JobFact, d *alloc.JobDetail) (rightsizeRun, int, error) {
	window, err := runWindowOf(f, d)
	switch {
	case err != nil:
		return rightsizeRun{}, 0, err
	case window == nil || !window.Readable:
		return rightsizeRun{}, runNoSeries, nil
	}
	cores, measured := runCores(*window)
	if !measured {
		return rightsizeRun{}, runUncovered, nil
	}
	u := f.Usage

	run := rightsizeRun{busy: cores / float64(f.VCPU), cores: cores}
	if u.Measured(alloc.UsageMemory) {
		run.host, run.hostPeak = true, u.MemoryPeakBytes
	}
	if u.Measured(alloc.UsagePressure) && u.WindowMillis > 0 {
		run.pressure, run.stalled = true, float64(u.CPUSomeMicros)/float64(u.WindowMillis*1000)
	}

	used, total, ok, err := guestPeakOf(d)
	if err != nil {
		return rightsizeRun{}, 0, err
	}
	if ok {
		run.guestFrac, run.guestNeed, run.guest = guestMemoryOf(f, used, total)
	}

	return run, runMeasured, nil
}

// guestPeakOf is the memory peak of a run's guest report, as its used and total bytes, and whether there is
// one: read from what its node derived as the report was recorded (or the backfill since), a small row,
// where it is kept; otherwise from the report's head (#1043). A report not kept whole has none, since it may
// have lost its peak.
func guestPeakOf(d *alloc.JobDetail) (int64, int64, bool, error) {
	memory, err := d.GuestMemory()
	if err != nil {
		return 0, 0, false, err
	}
	if memory != nil {
		if !memory.KeptWhole {
			return 0, 0, false, nil
		}
		used, total, ok := memory.Peak()

		return used, total, ok, nil
	}

	guest, err := d.Guest()
	if err != nil || guest == nil {
		return 0, 0, false, err
	}
	peak, ok := jobrecord.GuestMemoryPeak(*guest)

	return peak.UsedBytes, peak.TotalBytes, ok, nil
}

// guestMemoryOf is the most of its memory the job's own VM said it used, used of total, as a fraction of
// what it saw and as the charged memory that comes to. The VM's MemTotal is less than what was charged, by
// what its kernel keeps.
func guestMemoryOf(f *alloc.JobFact, used, total int64) (float64, int64, bool) {
	if used < 0 || total <= 0 {
		return 0, 0, false
	}
	frac := float64(used) / float64(total)

	return frac, int64(frac * float64(f.Memory)), true
}

// summarizeRuns is the job's figures over its measured runs.
func summarizeRuns(job *Job, runs []rightsizeRun) {
	job.Samples = len(runs)

	busy, cores := make([]float64, 0, len(runs)), make([]float64, 0, len(runs))
	guest, host, pressure := make([]float64, 0, len(runs)), make([]float64, 0, len(runs)), make([]float64, 0, len(runs))
	guestNeed, hostPeak := make([]int64, 0, len(runs)), make([]int64, 0, len(runs))
	for i := range runs {
		r := &runs[i]
		busy, cores = append(busy, r.busy), append(cores, r.cores)
		if r.guest {
			guest = append(guest, r.guestFrac)
			guestNeed = append(guestNeed, r.guestNeed)
		}
		if r.host {
			host = append(host, float64(r.hostPeak)/float64(job.Memory))
			hostPeak = append(hostPeak, r.hostPeak)
		}
		if r.pressure {
			pressure = append(pressure, r.stalled)
		}
	}
	job.GuestRuns, job.HostRuns, job.PressureMeasured = len(guest), len(host), len(pressure)

	job.BusyP90, job.DemandP90 = percentileOf(busy, 9000), percentileOf(cores, 9000)
	job.GuestP95, job.GuestNeedP95 = percentileOf(guest, 9500), percentileOf(guestNeed, 9500)
	job.HostP95, job.HostPeakP95 = percentileOf(host, 9500), percentileOf(hostPeak, 9500)
	job.PressureP90 = percentileOf(pressure, 9000)
}

// percentileOf is the nearest-rank percentile of values, which it sorts, nil for none.
func percentileOf[T cmp.Ordered](values []T, perTenThousand int) *T {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	v := alloc.Percentile(values, perTenThousand)

	return &v
}

func tierNamed(tiers []config.Tier, label string) *config.Tier {
	i := slices.IndexFunc(tiers, func(t config.Tier) bool { return t.Label == label })
	if i < 0 {
		return nil
	}

	return &tiers[i]
}

// memoryJudged says whether a memory figure is over enough runs to be judged.
func memoryJudged(runs int, p95 *float64) bool { return p95 != nil && runs >= rightsizeMinSamples }

// recommend decides from the figures, and refuses to where they do not reach.
func recommend(job *Job, current *config.Tier, tiers []config.Tier) {
	job.Recommendation = None

	switch {
	case job.Workflow == "" || job.Job == "":
		job.Reason = "GitHub's record does not name the job, so there is nothing a recommendation could be about"

		return
	case job.Samples == 0:
		job.Reason = fmt.Sprintf("not measured: of its runs on this tier, %d had no usage report the host read CPU "+
			"from, %d no series kept (its detail retired, or none sent), and %d a series covering under %.0f%% of "+
			"the run", job.NoReport, job.NoSeries, job.Uncovered, 100*rightsizeCoverage)

		return
	case job.Samples < rightsizeMinSamples:
		job.Reason = fmt.Sprintf("%d of the %d measured runs a recommendation needs", job.Samples, rightsizeMinSamples)

		return
	case current == nil:
		job.Reason = fmt.Sprintf("tier %s is not in this configuration, so there is nothing to compare it with",
			job.Tier)

		return
	}

	busy := *job.BusyP90
	guestJudged, hostJudged := memoryJudged(job.GuestRuns, job.GuestP95), memoryJudged(job.HostRuns, job.HostP95)
	overMemory := job.OOMKills > 0
	nearMemory := guestJudged && *job.GuestP95 >= rightsizeMemoryNear
	pressed := job.PressureP90 != nil && *job.PressureP90 >= rightsizePressureHigh
	// ONE BUSY THREAD FILLS ONE VCPU, so a job on a single one that is busy says nothing of
	// whether another would be used: the queue that would say it is inside its VM, where
	// nothing measures it, and the host's pressure sees only the VM's one thread.
	oneFull := job.VCPU == 1 && busy >= rightsizeBusyHigh && !pressed
	cpuBound := pressed || busy >= rightsizeBusyHigh && !oneFull

	need, held := memoryIdle(job, guestJudged, hostJudged)
	idleMemory := need > 0 && !overMemory

	switch {
	case overMemory || nearMemory || cpuBound:
		job.Recommendation = Larger
		var why []string
		if overMemory {
			why = append(why, fmt.Sprintf("over the memory limit (%d OOM kills)", job.OOMKills))
			job.MemorySource = MemoryHost
		} else if nearMemory {
			why = append(why, fmt.Sprintf("near the memory limit (the job's own VM reported using %.0f%% at p95)",
				100**job.GuestP95))
			job.MemorySource = MemoryGuest
		}
		if cpuBound {
			why = append(why, "CPU-bound"+cpuBoundWhy(job))
		}
		job.Reason = strings.Join(why, " and ")
		if idleMemory {
			job.Reason += ", with idle memory (" + held + ")"
		} else {
			need = 0
		}
		job.Recommended = largerTier(job, current, tiers, overMemory || nearMemory, cpuBound, need)
		if job.Recommended == nil {
			job.Reason += noTier(current, "; no larger tier is configured") + "; one with " +
				largerSize(job, current, overMemory || nearMemory, cpuBound, need) + " would"
		}
	case busy <= rightsizeBusyIdle || idleMemory:
		smaller(job, current, tiers, busy <= rightsizeBusyIdle, need, held)
	// ROOM IS SAID ONLY WHERE SOMETHING SHOWED IT: the VM's own figure, under the
	// line that asks for more. A host peak above the idle line says nothing either way.
	case guestJudged:
		job.Recommendation = Keep
		job.Reason = fmt.Sprintf("neither idle nor short of room (CPU busy at p90 %.0f%%)", 100*busy)
	default:
		// KEEP IS WHAT A PERSON DOES WITHOUT AN ANSWER, and the reason says it is not
		// one: nothing here showed the job has the memory it needs.
		job.Recommendation = Keep
		job.Reason = fmt.Sprintf("CPU busy at p90 %.0f%% is neither idle nor CPU-bound, and its memory could not be "+
			"told: %s", 100*busy, memoryUntold(job))
	}

	if oneFull {
		job.Reason += "; its one vCPU is full, which one busy thread does, so whether it would use a second could not be told"
	}
	job.Confidence, job.RestsOn = confidenceOf(job)
}

// confidenceOf words how many runs a recommendation rests on: the measured ones, or the
// fewer whose own VM reported its memory where that is what it rests on.
func confidenceOf(job *Job) (string, int) {
	runs := job.Samples
	if job.MemorySource == MemoryGuest {
		runs = min(runs, job.GuestRuns)
	}

	switch {
	case runs >= rightsizeHighSamples:
		return ConfidenceHigh, runs
	case runs >= rightsizeMediumSamples:
		return ConfidenceMedium, runs
	default:
		return ConfidenceLow, runs
	}
}

// memoryIdle is the charged memory an idle job's use comes to and the figure that says so,
// and zero for a job whose memory is not idle or could not be told. It names the side it
// read as the job's memory source.
//
// IDLE IS PROVED BY EITHER SIDE: the VM's own figure, or a host peak low even with the page
// cache and the VMM in it. A VM THAT REPORTED MORE IS NOT IDLE WHATEVER THE HOST'S PEAK SAYS,
// since the two are over different runs. THE HOST'S PEAK, WHERE IT PROVES IT, IS WHAT A TIER
// IS SIZED BY, or the VM's figure where that is more: it is an upper bound the job cannot
// change, where the VM's figure is its word. A VM's figure is never sized under, however few
// its reports.
func memoryIdle(job *Job, guestJudged, hostJudged bool) (int64, string) {
	hostIdle := hostJudged && *job.HostP95 <= rightsizeMemoryIdle

	switch {
	// ANY REPORT OF MORE HOLDS IT BACK, however few: ten are what it takes to say idle.
	case job.GuestP95 != nil && *job.GuestP95 > rightsizeMemoryIdle:
		return 0, ""
	case hostIdle && (job.GuestNeedP95 == nil || *job.GuestNeedP95 <= *job.HostPeakP95):
		job.MemorySource = MemoryHost

		return max(1, *job.HostPeakP95), fmt.Sprintf("the host's memory peak at p95 %.0f%%", 100**job.HostP95)
	case job.GuestNeedP95 != nil && (guestJudged || hostIdle):
		job.MemorySource = MemoryGuest

		return max(1, *job.GuestNeedP95), fmt.Sprintf("memory the job's own VM reported at p95 %.0f%%", 100**job.GuestP95)
	default:
		return 0, ""
	}
}

// coresFor is the fewest cores that use fills to no more than rightsizeTarget. A hair under
// the division's own answer, which for a use of exactly 70% is a hair over it.
func coresFor(use float64) int { return max(1, int(math.Ceil(use/rightsizeTarget-1e-6))) }

// memoryFor is the least memory that need fills to no more than rightsizeTarget, in whole
// percent, since a division of bytes is not exact.
func memoryFor(need int64) config.ByteSize {
	percent := int64(math.Round(100 * rightsizeTarget))

	return config.ByteSize(need/percent*100 + (need%percent*100+percent-1)/percent)
}

// configurable is memory as a person would configure it: whole GiB, or quarters under one,
// no less than macOS takes, and no more than most, which holds it too.
func configurable(memory, most config.ByteSize, os config.GuestOS) config.ByteSize {
	step := gib
	if memory < gib {
		step /= 4
	}
	whole := (memory + step - 1) / step * step
	if os == config.GuestMacOS {
		whole = max(whole, config.MinMacOSGuestMemory)
	}
	if memory <= most {
		whole = min(whole, most)
	}

	return whole
}

// smaller recommends less of what is idle and no less of what is not.
//
// EACH IS JUDGED ALONE: memory a busy job leaves idle is still idle, and cores an idle job
// leaves are, whatever its memory. What is not idle, or could not be told, keeps what the
// job had, which a fallback can have made more than its tier asks for.
func smaller(job *Job, current *config.Tier, tiers []config.Tier, idleCPU bool, need int64, held string) {
	busy := fmt.Sprintf("CPU busy at p90 %.0f%%", 100**job.BusyP90)
	vcpu, memory := int(max(job.VCPU, int64(current.VCPU))), max(config.ByteSize(job.Memory), current.Memory)
	if idleCPU {
		vcpu = coresFor(*job.DemandP90)
	}
	if need > 0 {
		memory = memoryFor(need)
	}

	switch {
	case idleCPU && need > 0:
		job.Reason = fmt.Sprintf("idle (%s, %s)", busy, held)
	case need > 0:
		job.Reason = fmt.Sprintf("idle memory (%s), and it keeps its cores (%s)", held, busy)
	case job.GuestP95 != nil && memoryJudged(job.GuestRuns, job.GuestP95):
		job.Reason = fmt.Sprintf("idle CPU (%s), and it keeps its memory (the job's own VM reported %.0f%% at p95)", busy,
			100**job.GuestP95)
	default:
		job.Reason = fmt.Sprintf("idle CPU (%s), and it keeps its memory, which could not be told: %s", busy,
			memoryUntold(job))
	}

	job.Recommendation = Smaller
	job.Recommended = smallestOf(current, tiers, job.Workflow, func(t *config.Tier) bool {
		return t.VCPU >= vcpu && t.VCPU <= current.VCPU && t.Memory >= memory && t.Memory <= current.Memory &&
			(t.VCPU < current.VCPU || t.Memory < current.Memory)
	})
	if job.Recommended != nil {
		return
	}

	whole := configurable(memory, current.Memory, current.GuestOS)
	if vcpu > current.VCPU || memory > current.Memory || vcpu == current.VCPU && whole >= current.Memory {
		job.Recommendation, job.MemorySource = Keep, ""
		job.Reason += "; nothing smaller would hold it"

		return
	}
	job.Reason += noTier(current, "; no smaller tier is configured that would hold it") +
		fmt.Sprintf("; one of %d vCPU and %s would", vcpu, inGiB(whole))
}

const gib = config.ByteSize(1 << 30)

func inGiB(b config.ByteSize) string { return fmt.Sprintf("%.4g GiB", float64(b)/float64(gib)) }

// memoryUntold says why a job's memory could not be judged small.
func memoryUntold(job *Job) string {
	guest := fmt.Sprintf("%d of %d runs have a whole report from the job's own VM", job.GuestRuns, job.Samples)
	if memoryJudged(job.GuestRuns, job.GuestP95) {
		guest = fmt.Sprintf("the job's own VM reported %.0f%% at p95", 100**job.GuestP95)
	}
	host := "the host measured no peak"
	if job.HostP95 != nil {
		host = fmt.Sprintf("the host's peak, which counts the page cache and the VMM, is %.0f%% at p95", 100**job.HostP95)
	}

	return guest + ", and " + host
}

// cpuBoundWhy says which figure called the job CPU-bound.
func cpuBoundWhy(job *Job) string {
	if job.VCPU > 1 && *job.BusyP90 >= rightsizeBusyHigh {
		return fmt.Sprintf(" (CPU busy at p90 %.0f%%)", 100**job.BusyP90)
	}

	return fmt.Sprintf(" (CPU pressure at p90 %.0f%%)", 100**job.PressureP90)
}

// noTier says why no tier was named: none fits, or the current tier's architecture
// cannot be told, so no other tier is known to run what it runs.
func noTier(current *config.Tier, none string) string {
	if current.Platform().Arch == "" {
		return "; the architecture of its tier cannot be told, so no other tier is known to run it"
	}

	return none
}

// sameFamily says a tier is of current's family (config.Tier.SameFamily), on an
// architecture that can be told (the family shares it, since a platform is read from
// settings a family keeps, but an image naming none may run on either), and, when
// trusted, allows the workflow, or its runner group would refuse the job a
// recommendation moved there.
func sameFamily(current, other *config.Tier, workflow string) bool {
	return current.SameFamily(*other) && current.Platform().Arch != "" && other.AllowsWorkflow(workflow)
}

// smallestOf is the smallest of the family that fits, by vCPU, then memory, then
// name, so the same rows name the same tier on every run.
func smallestOf(current *config.Tier, tiers []config.Tier, workflow string, fits func(*config.Tier) bool) *config.Tier {
	var best *config.Tier
	for i := range tiers {
		t := &tiers[i]
		if !sameFamily(current, t, workflow) || !fits(t) {
			continue
		}
		if best == nil || cmp.Or(cmp.Compare(t.VCPU, best.VCPU), cmp.Compare(t.Memory, best.Memory),
			cmp.Compare(t.Label, best.Label)) < 0 {
			best = t
		}
	}

	return best
}

// largerTier is the smallest tier with more of what the job is short of and no
// less of the other, except memory it leaves idle, needing need bytes of it, of which a
// tier may have less.
//
// LARGER THAN WHAT THE JOB HAD, which is the shape charged, not the tier's request: a
// fallback can buy a shape larger than the tier asks for, and a tier between the two
// would take room from the job the recommendation means to give it more.
func largerTier(job *Job, current *config.Tier, tiers []config.Tier, moreMemory, moreCPU bool, need int64,
) *config.Tier {
	had := largerNeeds(job, current, moreMemory, need)

	return smallestOf(current, tiers, job.Workflow, func(t *config.Tier) bool {
		vcpu, memory := int64(t.VCPU), int64(t.Memory)
		if vcpu < had.vcpu || memory < had.least {
			return false
		}

		return (!moreMemory || memory > had.memory) && (!moreCPU || vcpu > had.vcpu)
	})
}

// needs is what a job had, and the least memory a larger tier for it may have.
type needs struct{ vcpu, memory, least int64 }

// largerNeeds is a job's needs of a larger tier.
func largerNeeds(job *Job, current *config.Tier, moreMemory bool, need int64) needs {
	n := needs{vcpu: max(job.VCPU, int64(current.VCPU)), memory: max(job.Memory, int64(current.Memory))}
	n.least = n.memory
	if need > 0 && !moreMemory {
		n.least = int64(memoryFor(need))
		if current.GuestOS == config.GuestMacOS {
			n.least = max(n.least, int64(config.MinMacOSGuestMemory))
		}
	}

	return n
}

// largerSize words the tier largerTier looked for, for a person to configure one. It says
// MORE THAN, never how much: a job short of something is measured at what it had.
func largerSize(job *Job, current *config.Tier, moreMemory, moreCPU bool, need int64) string {
	had := largerNeeds(job, current, moreMemory, need)
	cores := fmt.Sprintf("%d vCPU", had.vcpu)
	room := "at least " + inGiB(configurable(config.ByteSize(had.least), current.Memory, current.GuestOS))
	if moreCPU {
		cores = "more than " + cores
	}
	if moreMemory {
		room = "more than " + inGiB(config.ByteSize(had.memory))
	}

	return cores + " and " + room
}

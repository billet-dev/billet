package fleetops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/rightsize"
)

// The rightsize words and report as internal/rightsize names them, in this command's names.
type (
	rightsizeReport = rightsize.Report
	rightsizeJob    = rightsize.Job
)

const (
	rightsizeSmaller = rightsize.Smaller
	rightsizeLarger  = rightsize.Larger
	rightsizeKeep    = rightsize.Keep
	rightsizeNone    = rightsize.None
	rightsizeCovers  = rightsize.Covers
)

func rightsizeThresholds() string { return rightsize.Thresholds() }

// buildRightsize reads the window's jobs and recommends for each (rightsize.Build).
func buildRightsize(ctx context.Context, a *alloc.Allocator, tiers []config.Tier, from, until time.Time,
	progress *rightsizeProgress,
) (rightsizeReport, error) {
	progress.Enter(rightsize.PhaseListing)
	facts, partial, err := a.JobFacts(ctx, from, until)
	if err != nil {
		return rightsizeReport{}, err
	}

	report, err := rightsize.Build(ctx, a, tiers, facts, partial, from, until, progress)
	if err != nil {
		return rightsizeReport{}, err
	}
	// AFTER THE JOBS ARE READ, so a delete made while they were is said.
	deleted, err := a.HistoryDeletedThrough(ctx)
	if err != nil {
		return rightsizeReport{}, err
	}
	if deleted.After(from) {
		report.DeletedThrough = deleted
	}

	return report, nil
}

// rightsizeDeleted says a window the history's retention shortened, empty for another.
func rightsizeDeleted(r *rightsizeReport) string {
	if r.DeletedThrough.IsZero() {
		return ""
	}

	return "PARTIAL: server.job_history_retention deleted jobs that finished up to " +
		statsTime(r.DeletedThrough) + ", so every suggestion rests on fewer runs than the window held; shorten --since"
}

// rightsizeSchema is the version of the JSON report, which another command reads
// back from a file.
const rightsizeSchema = 1

// cmdJobsRightsize recommends a tier for each job from what it measurably used.
func cmdJobsRightsize(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet jobs rightsize", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	since := defaultReportWindow
	addSinceFlag(fs, &since)
	asJSON := fs.Bool("json", false, "print the report as one JSON object, which billet migrate workflows "+
		"--rightsize reads")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	// WHAT IS READ IS SAID ON STDERR WHILE IT IS READ, from opening the ledger on,
	// and stdout holds the whole report or nothing: `billet migrate workflows
	// --rightsize` reads the JSON back, and a report cut short is not one a workflow
	// may be moved on. A run interrupted after its last read is cut short too.
	progress := newRightsizeProgress(time.Now())
	stopReporting := progress.report(env.Stderr)
	report, err := readRightsize(ctx, *cfgPath, cfg.Tiers, since, progress)
	stopReporting()
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return progress.stopped(time.Now(), err)
	}

	if *asJSON {
		return renderRightsizeJSON(env.Stdout, report)
	}
	renderRightsize(env.Stdout, report)

	return nil
}

// readRightsize opens the ledger and builds the report over the window since ago.
func readRightsize(ctx context.Context, cfgPath string, tiers []config.Tier, since time.Duration,
	progress *rightsizeProgress,
) (rightsizeReport, error) {
	a, closeDB, err := ControlPlaneAllocator(ctx, cfgPath)
	if err != nil {
		return rightsizeReport{}, err
	}
	defer closeDB()

	now := time.Now()

	return buildRightsize(ctx, a, tiers, now.Add(-since), now, progress)
}

func percentOrNotMeasured(v *float64) string {
	if v == nil {
		return "not measured"
	}

	return fmt.Sprintf("%.1f%%", 100**v)
}

// renderRightsize writes the report for a person. EVERY STRING GITHUB OR A
// WORKFLOW CHOSE IS QUOTED, so a name holding a newline cannot forge a line of it.
func renderRightsize(w io.Writer, r rightsizeReport) {
	fmt.Fprintf(w, "jobs that started from %s to %s\n", statsTime(r.From), statsTime(r.Until))
	fmt.Fprintln(w, rightsizeCovers)
	fmt.Fprintln(w, rightsizeThresholds())
	if r.Partial {
		fmt.Fprintln(w, "PARTIAL: the window holds more jobs than one report reads, and its oldest were left out; "+
			"shorten --since")
	}
	if deleted := rightsizeDeleted(&r); deleted != "" {
		fmt.Fprintln(w, deleted)
	}
	if len(r.Jobs) == 0 {
		fmt.Fprintln(w, "\nno job started in the window")
	}

	for i := range r.Jobs {
		job := &r.Jobs[i]
		fmt.Fprintf(w, "\n%s %s %s\n", strconv.Quote(job.Repository), strconv.Quote(job.Workflow),
			strconv.Quote(job.Job))
		line := func(label, format string, args ...any) {
			fmt.Fprintf(w, "  %-13s%s\n", label, fmt.Sprintf(format, args...))
		}

		shape := "shape not recorded"
		if job.VCPU > 0 {
			shape = fmt.Sprintf("%d vCPU, %s", job.VCPU, cli.HumanBytes(job.Memory))
		}
		runsOn := "not in this configuration"
		if job.RunsOn != "" {
			runsOn = "runs-on " + job.RunsOn
		}
		line("tier", "%s (%s), %s", job.Tier, runsOn, shape)
		line("runs", "%d measured on this tier; not measured: %d with no usage report, %d with no series kept, %d "+
			"with a series short of the run; %d on this tier at another charged shape; %d on other tiers",
			job.Samples, job.NoReport, job.NoSeries, job.Uncovered, job.OtherShapes, job.OtherTiers)
		line("cpu busy", "%s at p90", percentOrNotMeasured(job.BusyP90))
		if job.GuestP95 == nil {
			line("vm memory", "not reported (no measured run has a whole report from the job's own VM)")
		} else {
			line("vm memory", "%s at p95 over %d runs, as the job's own VM reported it: %s",
				percentOrNotMeasured(job.GuestP95), job.GuestRuns, jobrecord.GuestBanner)
		}
		if job.HostPeakP95 == nil {
			line("host memory", "not measured")
		} else {
			line("host memory", "peak %s at p95 over %d runs, %s of the job's charged memory, with the page cache "+
				"and the VMM in it", cli.HumanBytes(*job.HostPeakP95), job.HostRuns, percentOrNotMeasured(job.HostP95))
		}
		if job.OOMMeasured == 0 {
			line("oom kills", "not measured")
		} else {
			line("oom kills", "%d over %d runs", job.OOMKills, job.OOMMeasured)
		}
		if job.PressureP90 == nil {
			line("cpu pressure", "not measured")
		} else {
			line("cpu pressure", "%s at p90 over %d runs, over the lease's life", percentOrNotMeasured(job.PressureP90),
				job.PressureMeasured)
		}
		line("recommend", "%s", recommendationText(job))
	}
}

// recommendationText is the line a person acts on.
func recommendationText(job *rightsizeJob) string {
	if job.Recommendation == rightsizeNone {
		return "no recommendation: " + job.Reason
	}

	text := job.Recommendation
	if job.Recommended != nil {
		text += fmt.Sprintf(": %s (runs-on %s, %d vCPU, %s)", job.Recommended.Label, job.Recommended.ScaleSetName(),
			job.Recommended.VCPU, cli.HumanBytes(int64(job.Recommended.Memory)))
	}

	return fmt.Sprintf("%s; %s; confidence %s (%d runs)", text, job.Reason, job.Confidence, job.RestsOn)
}

// rightsizeJSON is the report for a program, and what `billet migrate workflows
// --rightsize` reads back. A figure with nothing behind it is null, never zero.
type rightsizeJSON struct {
	Schema  int    `json:"schema"`
	From    string `json:"from"`
	Until   string `json:"until"`
	Partial bool   `json:"partial"`
	// DeletedThrough is empty where no job the window would hold was deleted.
	DeletedThrough string             `json:"deleted_through,omitempty"`
	Covers         string             `json:"covers"`
	Thresholds     string             `json:"thresholds"`
	Jobs           []rightsizeJobJSON `json:"jobs"`
}

type rightsizeJobJSON struct {
	Repository    string `json:"repository"`
	Workflow      string `json:"workflow"`
	Job           string `json:"job"`
	CurrentTier   string `json:"current_tier"`
	CurrentRunsOn string `json:"current_runs_on"`
	// CurrentTierVCPU and CurrentTierMemory are the current tier's configured shape
	// when the report was made, null for a tier the configuration does not hold, so a
	// tier resized since is not moved from on this report's word.
	CurrentTierVCPU   *int64 `json:"current_tier_vcpu"`
	CurrentTierMemory *int64 `json:"current_tier_memory_bytes"`
	// VCPU and MemoryBytes are the charged shape, null where it was not recorded.
	VCPU             *int64 `json:"vcpu"`
	MemoryBytes      *int64 `json:"memory_bytes"`
	Runs             int    `json:"runs"`
	RunsNoReport     int    `json:"runs_no_usage_report"`
	RunsNoSeries     int    `json:"runs_no_series"`
	RunsUncovered    int    `json:"runs_series_short"`
	RunsOtherShapes  int    `json:"runs_other_shape"`
	RunsOnOtherTiers int    `json:"runs_on_other_tiers"`
	// CPUBusyP90 is the cgroup's CPU over the job's window and the charged vCPUs,
	// and CPUCoresP90 the same CPU in whole cores.
	CPUBusyP90  *float64 `json:"cpu_busy_p90"`
	CPUCoresP90 *float64 `json:"cpu_cores_p90"`
	// GuestMemoryP95 is what the job's own VM reported, which it could have changed,
	// and MemorySource which side a memory-based recommendation rests on: "host",
	// "guest", or empty for one that rests on neither.
	GuestMemoryP95    *float64 `json:"guest_reported_memory_p95_fraction"`
	MemorySource      string   `json:"memory_source"`
	GuestRuns         int      `json:"guest_reported_runs"`
	HostMemoryPeakP95 *int64   `json:"host_memory_peak_p95_bytes"`
	HostMemoryP95     *float64 `json:"host_memory_peak_p95_fraction"`
	HostMemoryRuns    int      `json:"host_memory_runs"`
	OOMKills          *int64   `json:"oom_kills"`
	OOMMeasuredRuns   int      `json:"oom_measured_runs"`
	CPUPressureP90    *float64 `json:"cpu_pressure_p90"`
	PressureMeasured  int      `json:"pressure_measured_runs"`
	Recommendation    string   `json:"recommendation"`
	Reason            string   `json:"reason"`
	Confidence        string   `json:"confidence"`
	RecommendedTier   string   `json:"recommended_tier"`
	RecommendedRunsOn string   `json:"recommended_runs_on"`
	// RecommendedVCPU and RecommendedMemory are the recommended tier's shape when the
	// report was made, null with no tier named, so a tier resized since is not moved to
	// on this report's word.
	RecommendedVCPU   *int64 `json:"recommended_vcpu"`
	RecommendedMemory *int64 `json:"recommended_memory_bytes"`
}

// positive is v, or nil where zero says it was not recorded.
func positive(v int64) *int64 {
	if v <= 0 {
		return nil
	}

	return &v
}

func renderRightsizeJSON(w io.Writer, r rightsizeReport) error {
	out := rightsizeJSON{
		Schema: rightsizeSchema, From: r.From.UTC().Format(time.RFC3339Nano),
		Until: r.Until.UTC().Format(time.RFC3339Nano), Partial: r.Partial, Covers: rightsizeCovers,
		Thresholds: rightsizeThresholds(), Jobs: []rightsizeJobJSON{},
	}
	if !r.DeletedThrough.IsZero() {
		out.DeletedThrough = r.DeletedThrough.UTC().Format(time.RFC3339Nano)
	}
	for i := range r.Jobs {
		job := &r.Jobs[i]
		row := rightsizeJobJSON{
			Repository: job.Repository, Workflow: job.Workflow, Job: job.Job, CurrentTier: job.Tier,
			CurrentRunsOn: job.RunsOn, CurrentTierVCPU: positive(job.TierVCPU),
			CurrentTierMemory: positive(job.TierMemory), VCPU: positive(job.VCPU), MemoryBytes: positive(job.Memory), Runs: job.Samples,
			RunsNoReport: job.NoReport, RunsNoSeries: job.NoSeries, RunsUncovered: job.Uncovered,
			RunsOtherShapes: job.OtherShapes, RunsOnOtherTiers: job.OtherTiers, CPUBusyP90: job.BusyP90,
			CPUCoresP90: job.DemandP90, GuestMemoryP95: job.GuestP95, MemorySource: job.MemorySource,
			GuestRuns: job.GuestRuns, HostMemoryPeakP95: job.HostPeakP95, HostMemoryP95: job.HostP95,
			HostMemoryRuns: job.HostRuns, OOMMeasuredRuns: job.OOMMeasured, CPUPressureP90: job.PressureP90,
			PressureMeasured: job.PressureMeasured, Recommendation: job.Recommendation, Reason: job.Reason,
			Confidence: job.Confidence,
		}
		if job.OOMMeasured > 0 {
			kills := job.OOMKills
			row.OOMKills = &kills
		}
		if job.Recommended != nil {
			row.RecommendedTier, row.RecommendedRunsOn = job.Recommended.Label, job.Recommended.ScaleSetName()
			row.RecommendedVCPU = positive(int64(job.Recommended.VCPU))
			row.RecommendedMemory = positive(int64(job.Recommended.Memory))
		}
		out.Jobs = append(out.Jobs, row)
	}

	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the tier recommendations: %w", err)
	}
	if _, err := fmt.Fprintf(w, "%s\n", body); err != nil {
		return fmt.Errorf("write the tier recommendations: %w", err)
	}

	return nil
}

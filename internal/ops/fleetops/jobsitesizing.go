package fleetops

import (
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
)

// siteSizingFile is the site's page of size suggestions, `billet jobs rightsize` over the
// site's window, grouped by workflow.
const siteSizingFile = "sizing.html"

var (
	//go:embed jobsite/sizing.html.tmpl
	siteSizingSource   string
	siteSizingTemplate = template.Must(template.New("sizing").Parse(siteSizingSource))
)

// siteSizingDocument is what the sizing page's template renders, already worded.
type siteSizingDocument struct {
	Policy     string
	Style      template.CSS
	Nav        []statsPageLink
	Heading    string
	Partial    string
	Thresholds string
	Covers     string
	Empty      string
	Groups     []siteSizingGroup
}

// siteSizingGroup is one workflow's jobs, and its link to them on the index, or why there is
// none.
type siteSizingGroup struct {
	Heading  string
	Jobs     string
	JobsText string
	Rows     []siteSizingRow
}

// siteSizingRow is one job's figures on its current tier and what they suggest. A figure
// with nothing behind it says so, and is never a zero.
type siteSizingRow struct {
	Job, Tier, Runs                    string
	CPU, VMMemory, HostMemory          string
	CPUMissing, VMMissing, HostMissing bool
	Suggestion, Why                    string
}

// siteNav is the site's navigation from page, which it leaves out: the index, each view and
// the sizing page.
func siteNav(page string) []statsPageLink {
	nav := []statsPageLink{}
	if page != "index.html" {
		nav = append(nav, statsPageLink{Href: "index.html", Label: "All jobs"})
	}
	for _, view := range siteViews {
		if view.file != page {
			nav = append(nav, statsPageLink{Href: view.file, Label: view.label})
		}
	}
	if page != siteSizingFile {
		nav = append(nav, statsPageLink{Href: siteSizingFile, Label: "Sizing"})
	}

	return nav
}

// writeSiteSizing reads the window's jobs as `billet jobs rightsize` does and writes the
// sizing page: EVERY JOB OF THE WINDOW (and repository), whatever the index lists, since a
// suggestion is over a job's runs, never one of them. A READ THAT FAILED IS SAID ON THE PAGE,
// never the site's failure: the index and every job's page stand without it. Only the
// caller's end stops the site.
func writeSiteSizing(ctx context.Context, a *alloc.Allocator, q siteQuery, sel siteSelection, w io.Writer) error {
	from := q.Now.Add(-q.Window)
	report, err := buildRightsize(ctx, a, q.Tiers, from, q.Now, newRightsizeProgress(time.Now()))
	var doc siteSizingDocument
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("billet jobs site: the sizing page: %w", ctx.Err())
	case err != nil:
		doc = siteSizingDocumentOf(q, rightsizeReport{From: from, Until: q.Now}, sel)
		doc.Empty = fmt.Sprintf("The suggestions could not be read: %v. `billet jobs rightsize --since %s` says "+
			"which job.", err, q.Window)
	default:
		doc = siteSizingDocumentOf(q, report, sel)
	}
	if err := siteSizingTemplate.Execute(w, doc); err != nil {
		return fmt.Errorf("billet jobs site: write the sizing page: %w", err)
	}

	return nil
}

// siteSizingDocumentOf words a rightsize report as the sizing page, each workflow leading to
// its jobs on the index where the site lists any of them.
func siteSizingDocumentOf(q siteQuery, r rightsizeReport, sel siteSelection) siteSizingDocument {
	listed := map[string]int{}
	for i := range sel.listed {
		listed[statsKey(statsByWorkflow, &sel.listed[i])]++
	}

	doc := siteSizingDocument{
		Policy: jobStatsPagePolicy, Style: template.CSS(jobStatsPageStyle), Nav: siteNav(siteSizingFile),
		Heading: fmt.Sprintf("A size for each job that started from %s to %s", statsTime(r.From),
			statsTime(r.Until)),
		Thresholds: "Smaller, larger or keep, as `billet jobs rightsize` decides it for the same window. " +
			rightsizeThresholds(),
		Covers: rightsizeCovers,
		Empty:  "No job started in the window.",
	}
	if q.Repo != "" {
		doc.Heading += " in " + strconv.Quote(q.Repo)
		doc.Empty = "No job of " + strconv.Quote(q.Repo) + " started in the window."
	}
	if r.Partial {
		doc.Partial = "PARTIAL: the window holds more jobs than one read takes, and its oldest were left out of " +
			"every suggestion; shorten --since."
	}
	if deleted := rightsizeDeleted(&r); deleted != "" {
		doc.Partial = strings.TrimSpace(deleted + ". " + doc.Partial)
	}

	byWorkflow := map[string]*siteSizingGroup{}
	var order []string
	for i := range r.Jobs {
		job := &r.Jobs[i]
		if q.Repo != "" && !strings.EqualFold(job.Repository, q.Repo) {
			continue
		}
		key := job.Repository + "\x00" + job.Workflow
		g, ok := byWorkflow[key]
		if !ok {
			g = &siteSizingGroup{Heading: sizingHeading(job), JobsText: "None of its jobs is listed on this " +
				"site's index."}
			if n := listed[job.Workflow]; n > 0 {
				g.Jobs, g.JobsText = siteIndexLink(statsByWorkflow, job.Workflow), fmt.Sprintf("Its %s on this "+
					"site's index", jobsCount(n))
			}
			byWorkflow[key] = g
			order = append(order, key)
		}
		g.Rows = append(g.Rows, siteSizingRowOf(job))
	}
	slices.Sort(order)
	for _, k := range order {
		doc.Groups = append(doc.Groups, *byWorkflow[k])
	}

	return doc
}

// sizingHeading is a workflow's heading: its repository and its workflow, each as recorded.
func sizingHeading(job *rightsizeJob) string {
	repo, workflow := job.Repository, job.Workflow
	if repo == "" {
		repo = "repository not recorded"
	}
	if workflow == "" {
		workflow = "workflow not recorded"
	}

	return repo + " · " + workflow
}

// siteSizingRowOf words one job's row.
func siteSizingRowOf(job *rightsizeJob) siteSizingRow {
	row := siteSizingRow{Job: job.Job, Tier: job.Tier, Runs: strconv.Itoa(job.Samples)}
	if row.Job == "" {
		row.Job = "job not recorded"
	}
	if job.VCPU > 0 {
		row.Tier += fmt.Sprintf(" (%d vCPU, %s)", job.VCPU, cli.HumanBytes(job.Memory))
	}

	row.CPU, row.CPUMissing = percentOrNotMeasured(job.BusyP90), job.BusyP90 == nil
	if job.GuestP95 == nil {
		row.VMMemory, row.VMMissing = "not reported", true
	} else {
		row.VMMemory = fmt.Sprintf("%s over %s (the job's own VM's word)", percentOrNotMeasured(job.GuestP95),
			runsCount(job.GuestRuns))
	}
	if job.HostPeakP95 == nil {
		row.HostMemory, row.HostMissing = "not measured", true
	} else {
		row.HostMemory = fmt.Sprintf("%s (%s of its charged memory)", cli.HumanBytes(*job.HostPeakP95),
			percentOrNotMeasured(job.HostP95))
	}

	switch job.Recommendation {
	case rightsizeNone:
		row.Suggestion, row.Why = "no suggestion", job.Reason
	default:
		row.Suggestion = job.Recommendation
		if job.Recommended != nil {
			row.Suggestion += fmt.Sprintf(": %s (%d vCPU, %s)", job.Recommended.Label, job.Recommended.VCPU,
				cli.HumanBytes(int64(job.Recommended.Memory)))
		}
		row.Why = fmt.Sprintf("%s; confidence %s (%s)", job.Reason, job.Confidence, runsCount(job.RestsOn))
	}

	return row
}

// runsCount is a number of runs in words.
func runsCount(n int) string {
	if n == 1 {
		return "1 run"
	}

	return strconv.Itoa(n) + " runs"
}

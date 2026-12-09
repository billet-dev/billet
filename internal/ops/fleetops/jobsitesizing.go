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

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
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

// siteSizingGroup is one workflow's jobs, and its link to them on the index.
type siteSizingGroup struct {
	Heading string
	Jobs    string
	Rows    []siteSizingRow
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
// suggestion is over a job's runs, never one of them.
func writeSiteSizing(ctx context.Context, a *alloc.Allocator, q siteQuery, w io.Writer) error {
	from := q.Now.Add(-q.Window)
	report, err := buildRightsize(ctx, a, q.Tiers, from, q.Now, newRightsizeProgress(time.Now()))
	if err != nil {
		return fmt.Errorf("billet jobs site: the sizing page: %w", err)
	}

	doc := siteSizingDocumentOf(q, report)
	if err := siteSizingTemplate.Execute(w, doc); err != nil {
		return fmt.Errorf("billet jobs site: write the sizing page: %w", err)
	}

	return nil
}

// siteSizingDocumentOf words a rightsize report as the sizing page.
func siteSizingDocumentOf(q siteQuery, r rightsizeReport) siteSizingDocument {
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
			g = &siteSizingGroup{Heading: sizingHeading(job), Jobs: siteIndexLink(statsByWorkflow, job.Workflow)}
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
		row.VMMemory = fmt.Sprintf("%s over %d runs (the job's own VM's word)", percentOrNotMeasured(job.GuestP95),
			job.GuestRuns)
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
		row.Why = fmt.Sprintf("%s; confidence %s (%d runs)", job.Reason, job.Confidence, job.Samples)
	}

	return row
}

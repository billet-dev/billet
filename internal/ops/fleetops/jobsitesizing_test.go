package fleetops

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jobrecord"
)

// THE SIZING PAGE GROUPS EACH JOB'S SUGGESTION BY ITS WORKFLOW, says a figure with nothing behind
// it as such, words a suggestion with its tier, reason and confidence, keeps to --repo, and is
// in every page's navigation.
func TestTheSizingPageSaysEachJobsSuggestionByWorkflow(t *testing.T) {
	t.Parallel()

	busy, guest, host := 0.12, 0.2, 0.3
	peak := int64(2 << 30)
	smaller := config.Tier{Label: "small", VCPU: 2, Memory: 8 * config.GiB}
	r := rightsizeReport{From: reportNow.Add(-14 * 24 * time.Hour), Until: reportNow, Jobs: []rightsizeJob{
		{Repository: "acme/web", Workflow: "acme/web/.github/workflows/ci.yml", Job: "test", Tier: "large", VCPU: 8,
			Memory: 32 << 30, Samples: 100, RestsOn: 40, BusyP90: &busy, GuestP95: &guest, GuestRuns: 40, HostP95: &host,
			HostPeakP95: &peak, Recommendation: rightsizeSmaller, Reason: "idle on its tier", Confidence: "medium",
			Recommended: &smaller},
		{Repository: "acme/web", Workflow: "acme/web/.github/workflows/ci.yml", Job: "lint", Tier: "large",
			Samples: 3, Recommendation: rightsizeNone, Reason: "3 measured runs, under 10"},
		{Repository: "acme/api", Workflow: "acme/api/.github/workflows/deploy.yml", Job: "ship", Tier: "small",
			Samples: 12, RestsOn: 12, Recommendation: rightsizeKeep, Reason: "neither idle nor near a limit", Confidence: "low"},
	}}

	// BOTH REASONS A WINDOW IS SHORT ARE SAID, neither in the other's place.
	cut := rightsizeReport{From: r.From, Until: r.Until, Partial: true, DeletedThrough: reportNow.Add(-time.Hour)}
	if said := siteSizingDocumentOf(siteQuery{}, cut, siteSelection{}).Partial; !strings.Contains(said, "job_history_retention deleted") ||
		!strings.Contains(said, "more jobs than one read takes") {
		t.Errorf("a window short for both reasons says %q", said)
	}

	listed := siteSelection{listed: []alloc.JobFact{{LeaseID: "l1", Repo: "acme/web",
		WorkflowRef: "acme/web/.github/workflows/ci.yml@refs/heads/main"}}}
	doc := siteSizingDocumentOf(siteQuery{}, r, listed)
	if len(doc.Groups) != 2 || doc.Groups[0].Heading != "acme/api · acme/api/.github/workflows/deploy.yml" ||
		doc.Groups[1].Heading != "acme/web · acme/web/.github/workflows/ci.yml" || len(doc.Groups[1].Rows) != 2 {
		t.Fatalf("groups = %+v; want two workflows, sorted, ci.yml with its two jobs", doc.Groups)
	}
	test, lint := doc.Groups[1].Rows[0], doc.Groups[1].Rows[1]
	if test.Suggestion != "smaller: small (2 vCPU, 8.0 GiB)" || test.Why != "idle on its tier; confidence medium (40 runs)" ||
		test.CPU != "12.0%" || doc.Groups[1].Jobs != "index.html#workflow=acme%2Fweb%2F.github%2Fworkflows%2Fci.yml" || test.CPUMissing || test.Tier != "large (8 vCPU, 32.0 GiB)" || test.Runs != "100" {
		t.Errorf("test's row = %+v", test)
	}
	if lint.Suggestion != "no suggestion" || lint.Why != "3 measured runs, under 10" || !lint.CPUMissing ||
		lint.CPU != "not measured" || lint.VMMemory != "not reported" || !lint.VMMissing || !lint.HostMissing {
		t.Errorf("lint's row = %+v; want no suggestion and every figure said missing", lint)
	}
	if keep := doc.Groups[0].Rows[0]; keep.Suggestion != "keep" {
		t.Errorf("ship's row = %+v; want keep", keep)
	}

	// A WORKFLOW NONE OF WHOSE JOBS THE SITE LISTS SAYS SO, rather than leading to an empty index.
	if g := doc.Groups[0]; g.Jobs != "" || g.JobsText != "None of its jobs is listed on this site's index." {
		t.Errorf("deploy.yml, which the site lists none of, = %+v", g)
	}
	if g := doc.Groups[1]; g.JobsText != "Its 1 job on this site's index" {
		t.Errorf("ci.yml's link says %q", g.JobsText)
	}

	only := siteSizingDocumentOf(siteQuery{Repo: "ACME/API"}, r, listed)
	if len(only.Groups) != 1 || !strings.HasPrefix(only.Groups[0].Heading, "acme/api ") ||
		!strings.Contains(only.Heading, `"ACME/API"`) {
		t.Errorf("with --repo, groups = %+v and heading %q; want acme/api's alone", only.Groups, only.Heading)
	}

	for _, page := range []string{"index.html", "workflows.html", "nodes.html", "tiers.html"} {
		found := false
		for _, l := range siteNav(page) {
			found = found || l.Href == siteSizingFile
		}
		if !found {
			t.Errorf("%s's navigation does not lead to the sizing page", page)
		}
	}
	for _, l := range siteNav(siteSizingFile) {
		if l.Href == siteSizingFile {
			t.Errorf("the sizing page links to itself")
		}
	}
}

// A JOB WITH NO DESTINATIONS SAYS WHY FOR WHERE IT RAN: a Firecracker job by the setting that
// counts them, any other by its host, which counts none.
func TestNoDestinationsSaysWhyForWhereTheJobRan(t *testing.T) {
	t.Parallel()

	for provider, want := range map[string]string{
		"firecracker": "destinations not measured (node.monitoring.flows, on a firecracker node)",
		"": "destinations not measured: only a Firecracker host counts where a job's connections went, and " +
			"where this job ran is not recorded",
		"ec2": "destinations not measured: only a Firecracker host counts where a job's connections went, and " +
			"this job ran on an EC2 instance",
		"tart": "destinations not measured: only a Firecracker host counts where a job's connections went, and " +
			"this job ran on a macOS (Tart) host",
		"docker": "destinations not measured: only a Firecracker host counts where a job's connections went, and " +
			"this job ran on a Docker host",
		"lambda-microvm": "destinations not measured: only a Firecracker host counts where a job's connections " +
			`went, and this job ran on "lambda-microvm"`,
	} {
		if got := destinationsUnmeasured(provider); got != want {
			t.Errorf("%q: %q; want %q", provider, got, want)
		}
	}

	page := destinationsSection(alloc.JobRecord{ChosenProvider: "tart"}, &alloc.RecordedUsage{}, nil)
	if !strings.HasSuffix(page.Why, "ran on a macOS (Tart) host.") {
		t.Errorf("a Mac job's page says %q", page.Why)
	}
}

// A STEP'S DESTINATIONS NAME EACH ADDRESS BY WHAT ITS RESOLVER ANSWERED, at most two names, and
// only a DNS name: anything else the job chose to look up is left out.
func TestAStepsDestinationsCarryTheirNames(t *testing.T) {
	t.Parallel()

	d := fiveDestinations()
	names := map[string][]string{
		d.Destinations[0].Addr: {"api.github.com", "github.com", "third.example"},
		d.Destinations[1].Addr: {"bad name\nforged line", "<b>x</b>"},
	}
	got := stepDestinationsNamed(d, names, t0, t0.Add(time.Minute))
	if !strings.Contains(got, d.Destinations[0].Addr+" [api.github.com, github.com] (") {
		t.Errorf("got %q; want the first address with its two names", got)
	}
	if strings.Contains(got, "forged") || strings.Contains(got, "<b>") || strings.Contains(got, d.Destinations[1].Addr+" [") {
		t.Errorf("got %q; want nothing but DNS names shown", got)
	}
	if plain := stepDestinations(d, t0, t0.Add(time.Minute)); strings.Contains(plain, "[") {
		t.Errorf("without names: %q", plain)
	}
	if dnsNames([]string{strings.Repeat(strings.Repeat("a", 63)+".", 4)}) != "" {
		t.Errorf("a name over 253 characters was shown")
	}
	if got := dnsNames([]string{"10.0.0.5", "1.2.3.4.", "ok.example", "7"}); got != "ok.example" {
		t.Errorf("names = %q; want what reads as a name, never as an address", got)
	}
}

// A SIZING READ THAT FAILS IS SAID ON ITS PAGE, never the site's failure: the index and every
// job's page stand without it.
func TestASizingReadThatFailsIsSaidOnItsPage(t *testing.T) {
	t.Parallel()

	cfg := writeJobsConfig(t, t.TempDir())
	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	closeDB()

	var page bytes.Buffer
	q := siteQuery{Window: 14 * 24 * time.Hour, Now: reportNow}
	if err := writeSiteSizing(t.Context(), a, q, siteSelection{}, &page); err != nil {
		t.Fatalf("a failed read failed the site: %v", err)
	}
	if !strings.Contains(page.String(), "The suggestions could not be read: ") ||
		!strings.Contains(page.String(), "billet jobs rightsize --since 336h0m0s") {
		t.Errorf("the page does not say the read failed:\n%s", page.String())
	}
	if !strings.Contains(page.String(), `<meta http-equiv="Content-Security-Policy"`) {
		t.Errorf("the page has no policy")
	}
}

// A JOB'S PAGE IN A SITE LEADS TO EVERY PAGE OF IT, the sizing page among them, each relative to
// the job's own directory; a page of its own leads nowhere.
func TestAJobsPageLeadsToEveryPageOfItsSite(t *testing.T) {
	t.Parallel()

	var hrefs []string
	for _, l := range (jobPageFrame{Back: "../index.html"}).Nav() {
		hrefs = append(hrefs, l.Href)
	}
	want := []string{"../index.html", "../workflows.html", "../nodes.html", "../tiers.html", "../sizing.html"}
	if strings.Join(hrefs, " ") != strings.Join(want, " ") {
		t.Errorf("a job's page leads to %v; want %v", hrefs, want)
	}
	if nav := (jobPageFrame{}).Nav(); nav != nil {
		t.Errorf("a page of its own leads to %v; want nowhere", nav)
	}

	// AS RENDERED: a site's job page carries the whole nav, and a page of its own none.
	files, _ := siteOver(t, siteQuery{}, []fixedJob{siteJob("a1", time.Hour)})
	if !strings.Contains(files["jobs/a1.html"], `<a href="../sizing.html">Sizing</a>`) {
		t.Errorf("a site's job page does not lead to the sizing page:\n%s", files["jobs/a1.html"])
	}
	var own bytes.Buffer
	if err := renderJobPage(&own, jobPageOf(alloc.JobRecord{LeaseID: "l1"}, nil, jobSteps{none: "x"}, nil,
		"no series")); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(own.String(), `<nav class="site">`) {
		t.Errorf("a page of its own has a site's nav")
	}
}

// A JOB WITH NO NETWORK REPORT SAYS WHY FOR WHERE IT RAN: a Firecracker job by the setting that
// reports one, a macOS job by its host, which reports none.
func TestNoNetworkReportSaysWhyForWhereTheJobRan(t *testing.T) {
	t.Parallel()

	mac := egressFields(jobrecord.Egress{}, alloc.JobRecord{ChosenProvider: "tart"})
	if len(mac) != 1 || mac[0].Value != "no report: only a Firecracker host reports a job's network, and this job "+
		"ran on a macOS (Tart) host" {
		t.Errorf("a Mac job's network = %+v", mac)
	}
	fc := egressFields(jobrecord.Egress{}, alloc.JobRecord{ChosenProvider: "firecracker"})
	if len(fc) != 1 || fc[0].Value != noEgressReport {
		t.Errorf("a Firecracker job's network = %+v; want the setting named", fc)
	}
}

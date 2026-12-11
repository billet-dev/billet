package api_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
)

const energyPath = "/api/v1/jobs/energy"

func energyOf(t *testing.T, code int, body []byte) api.JobEnergy {
	t.Helper()

	var e api.JobEnergy
	if err := json.Unmarshal(body, &e); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return e
}

// measuredEnergy is fact n on tier and node, its host having measured active and idle
// microjoules by source.
func measuredEnergy(n int, repo, tier, node, source string, active, idle int64) alloc.JobFact {
	f := startedAt(n, repo, now.Add(-time.Hour), time.Second, time.Minute, "succeeded")
	f.Tier, f.Node = tier, node
	f.Usage = &alloc.JobUsage{EnergySource: source, EnergyActiveMicrojoules: active, EnergyIdleMicrojoules: idle}

	return f
}

// A WINDOW'S ENERGY KEEPS EACH SOURCE APART: a CPU counter's and a wall meter's are never summed,
// each says its jobs, its active and idle energy and one job's at p50 and p90; a job no host
// measured is counted as unmeasured, never as energy none; and a job of a repository the caller
// may not see reaches no figure.
func TestEnergyKeepsEachSourceApartAndCountsTheUnmeasured(t *testing.T) {
	t.Parallel()

	unmeasured := startedAt(5, "acme/api", now.Add(-time.Hour), time.Second, time.Minute, "succeeded")
	unmeasured.Usage = &alloc.JobUsage{Unmeasured: []string{alloc.UsageEnergy}, EnergyActiveMicrojoules: 999}
	jobs := &fakeJobs{facts: []alloc.JobFact{
		measuredEnergy(1, "acme/api", "small", "ubuntu-01", alloc.EnergyRAPL, 1_000, 100),
		measuredEnergy(2, "acme/api", "small", "ubuntu-01", alloc.EnergyRAPL, 3_000, 300),
		measuredEnergy(3, "acme/api", "small", "ubuntu-01", alloc.EnergyRAPL, 2_000, 200),
		measuredEnergy(4, "acme/api", "mac", "mac-01", alloc.EnergyMeter, 50_000, 5_000),
		unmeasured,
		measuredEnergy(6, "acme/secret", "small", "ubuntu-01", alloc.EnergyRAPL, 1_000_000, 0),
	}}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api"), energyPath, energyPath+"?window=24h")
	e := energyOf(t, code, body)

	total := e.Total
	if total.Jobs != 5 || total.Unmeasured != 1 || len(total.Sources) != 2 {
		t.Fatalf("total = %+v; want 5 jobs, 1 unmeasured, two sources apart", total)
	}
	rapl, meter := total.Sources[0], total.Sources[1]
	if rapl.Source != alloc.EnergyRAPL || rapl.Jobs != 3 || rapl.ActiveMicrojoules != 6_000 || rapl.IdleMicrojoules != 600 ||
		rapl.P50Microjoules != 2_000 || rapl.P90Microjoules != 3_000 {
		t.Errorf("rapl = %+v; want 3 jobs, 6000 active, 600 idle, p50 2000, p90 3000", rapl)
	}
	if meter.Source != alloc.EnergyMeter || meter.Jobs != 1 || meter.ActiveMicrojoules != 50_000 {
		t.Errorf("meter = %+v", meter)
	}
	if len(e.Tiers) != 2 || e.Tiers[0].Name != "mac" || e.Tiers[1].Name != "small" || e.Tiers[1].Unmeasured != 1 {
		t.Errorf("tiers = %+v; want mac (the most energy) then small, its unmeasured job counted", e.Tiers)
	}
	if len(e.Nodes) != 3 || e.Nodes[0].Name != "mac-01" || e.Nodes[1].Name != "ubuntu-01" || e.Nodes[2].Name != "" ||
		e.Nodes[2].Unmeasured != 1 {
		t.Errorf("nodes = %+v; want mac-01, ubuntu-01, then the job no node is recorded for", e.Nodes)
	}
	if len(e.Repositories) != 1 || e.Repositories[0].Name != "acme/api" {
		t.Errorf("repositories = %+v; want only the one the caller may see", e.Repositories)
	}
	if len(e.Buckets) != 24 || e.BucketMillis != time.Hour.Milliseconds() {
		t.Errorf("%d buckets of %d ms; want a day's hours", len(e.Buckets), e.BucketMillis)
	}
	var inBuckets int
	for _, b := range e.Buckets {
		inBuckets += b.Jobs
	}
	if inBuckets != 5 {
		t.Errorf("the buckets hold %d jobs; want the window's 5", inBuckets)
	}
}

// A LISTED JOB SAYS ITS ENERGY: its host's measurement with its source, an estimate for a bought
// shape no host measured, said as one, and null for a job with neither, never energy none.
func TestAListedJobSaysItsEnergyOrAnEstimateOrNone(t *testing.T) {
	t.Parallel()

	measured := row(1, "acme/api", 1)
	measured.Usage = &alloc.JobUsage{EnergySource: alloc.EnergyRAPL, EnergyActiveMicrojoules: 5_000, EnergyIdleMicrojoules: 700}
	bought := row(2, "acme/api", 2)
	bought.InstanceType, bought.VCPU = "c7g.xlarge", 4
	bought.Usage = &alloc.JobUsage{Unmeasured: []string{alloc.UsageEnergy}}
	bought.StartedAt, bought.ResultAt = stamp(now.Add(-10*time.Minute)), stamp(now.Add(-5*time.Minute))
	neither := row(3, "acme/api", 3)
	jobs := &fakeJobs{rows: []alloc.JobSummary{measured, bought, neither}}
	code, body := get(t, newAPI(t, jobs), grantFor(t, "acme/api"), "/api/v1/jobs", "/api/v1/jobs")

	var got api.JobList
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || len(got.Jobs) != 3 {
		t.Fatalf("%d %s", code, body)
	}
	if e := got.Jobs[0].Energy; e == nil || e.Source != alloc.EnergyRAPL || e.ActiveMicrojoules != 5_000 || e.IdleMicrojoules != 700 {
		t.Errorf("measured = %+v", e)
	}
	if e := got.Jobs[1].Energy; e == nil || e.Source != "estimate" || e.ActiveMicrojoules <= 0 || e.IdleMicrojoules != 0 {
		t.Errorf("bought = %+v; want an estimate, said as one", e)
	}
	if got.Jobs[2].Energy != nil {
		t.Errorf("neither = %+v; want null", got.Jobs[2].Energy)
	}
}

// A BOUGHT SHAPE NO HOST MEASURED IS ESTIMATED, said as the estimate source and grouped by its
// shape where no node is recorded; a bought shape whose host did measure keeps its measurement;
// and the workflows are ranked by their largest single source, never a sum across sources.
func TestEnergyEstimatesABoughtShapeNoHostMeasured(t *testing.T) {
	t.Parallel()

	bought := startedAt(1, "acme/api", now.Add(-time.Hour), time.Second, 10*time.Minute, "succeeded")
	bought.InstanceType, bought.VCPU, bought.Tier = "c7g.xlarge", 4, "arm"
	bought.Usage = &alloc.JobUsage{Unmeasured: []string{alloc.UsageEnergy}}
	measuredBought := measuredEnergy(2, "acme/api", "arm", "", alloc.EnergyRAPL, 7_000, 0)
	measuredBought.InstanceType = "c7g.xlarge"
	jobs := &fakeJobs{facts: []alloc.JobFact{bought, measuredBought}}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api"), energyPath, energyPath+"?window=24h")
	e := energyOf(t, code, body)

	var estimate, rapl *api.EnergySource
	for i := range e.Total.Sources {
		switch e.Total.Sources[i].Source {
		case "estimate":
			estimate = &e.Total.Sources[i]
		case alloc.EnergyRAPL:
			rapl = &e.Total.Sources[i]
		}
	}
	if estimate == nil || estimate.Jobs != 1 || estimate.ActiveMicrojoules <= 0 || estimate.IdleMicrojoules != 0 {
		t.Errorf("estimate = %+v; want the unmeasured bought job's estimate", estimate)
	}
	if rapl == nil || rapl.Jobs != 1 || rapl.ActiveMicrojoules != 7_000 {
		t.Errorf("rapl = %+v; want the measured bought job's own measurement, not an estimate", rapl)
	}
	if e.Total.Unmeasured != 0 {
		t.Errorf("unmeasured = %d; an estimated job is not unmeasured", e.Total.Unmeasured)
	}
	if len(e.Nodes) != 1 || e.Nodes[0].Name != "c7g.xlarge" || e.Nodes[0].Jobs != 2 {
		t.Errorf("nodes = %+v; want both grouped by their shape, no node being recorded", e.Nodes)
	}
}

// ENERGY ASKED TO COMPARE is refused: it has no window before.
func TestEnergyRefusesACompare(t *testing.T) {
	t.Parallel()

	a, _ := statsAPI(t, &fakeJobs{})
	if code, body := get(t, a, grantFor(t, "acme/api"), energyPath, energyPath+"?compare=before"); code != http.StatusBadRequest {
		t.Fatalf("%d %s; want 400", code, body)
	}
}

package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// energyWorkflows is how many workflows an energy answer names, the most energy first.
const energyWorkflows = 15

// energyEstimate is the source of an energy the API estimated rather than a host measured: a
// bought shape's, by cloudenergy's model, as a job's record says it.
const energyEstimate EnergyAttribution = "estimate"

// EnergyAttribution is how a job's energy was attributed: one of the host's measurements
// (internal/lease's EnergySources, which a test holds the rest of this set to), or estimate, the API's own
// estimate from the job's shape and CPU.
type EnergyAttribution string

// How a job's energy was attributed by its host.
const (
	EnergyRAPL        EnergyAttribution = "rapl"
	EnergyRAPLUnsplit EnergyAttribution = "rapl-unsplit"
	EnergyProcess     EnergyAttribution = "process"
	EnergyMeter       EnergyAttribution = "meter"
)

// JobEnergy is the energy of the jobs the caller may see that started in a window, from the
// statistics' own read: the whole window, bucket by bucket, and by tier, workflow, repository
// and host. EACH SOURCE IS KEPT APART, never summed with another: a CPU's counter, a meter at the
// wall and an estimate measure different things.
type JobEnergy struct {
	// Window is the window asked for, and Since and Until its ends, RFC 3339 in UTC.
	Window string `json:"window"`
	Since  string `json:"since"`
	Until  string `json:"until"`
	// BucketMillis is each bucket's length; the first starts at Since.
	BucketMillis int64 `json:"bucket_ms"`
	// Partial says the jobs you may see in the window are more than one read takes, so their oldest are left out.
	Partial bool `json:"partial"`
	// Total is the whole window.
	Total        EnergyGroup   `json:"total"`
	Buckets      []EnergyGroup `json:"buckets"`
	Tiers        []EnergyGroup `json:"tiers"`
	Workflows    []EnergyGroup `json:"workflows"`
	Repositories []EnergyGroup `json:"repositories"`
	Nodes        []EnergyGroup `json:"nodes"`
}

// EnergyGroup is one group's jobs and their energy by source. Unmeasured counts the jobs whose
// energy no host measured and no model estimated, which is not energy none: they are in Jobs
// and in no source.
type EnergyGroup struct {
	Name       string         `json:"name"`
	Jobs       int            `json:"jobs"`
	Unmeasured int            `json:"unmeasured"`
	Sources    []EnergySource `json:"sources"`
}

// EnergySource is one source's energy over a group's jobs: their active energy, the host's idle
// draw it split off (zero for a source that splits none), and one job's active energy at p50 and
// p90, nearest rank.
type EnergySource struct {
	Source            EnergyAttribution `json:"source"`
	Jobs              int               `json:"jobs"`
	ActiveMicrojoules int64             `json:"active_uj"`
	IdleMicrojoules   int64             `json:"idle_uj"`
	P50Microjoules    int64             `json:"p50_uj"`
	P90Microjoules    int64             `json:"p90_uj"`
}

var refuseEnergyTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
	"too many requests for energy just now; try again in a minute"}

// jobEnergy answers the energy of the jobs the grant sees, from the statistics' shared read.
func (a *API) jobEnergy(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := readStatsQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	if q.compare {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "energy takes no compare")

		return
	}
	if !a.trendsAsks.take(personKey(g)) {
		a.writeRefusal(w, refuseEnergyTooMany)

		return
	}

	read, err := a.stats.read(r.Context(), q.window, q.span,
		func(ctx context.Context, since, until time.Time) ([]alloc.JobFact, bool, error) {
			return a.jobs.Facts(ctx, since, until)
		})
	switch {
	case r.Context().Err() != nil:
		return
	case err != nil:
		a.writeRefusal(w, refuseStatsUnreadable)

		return
	}

	// A WINDOW CUT BY EVERY REPOSITORY'S JOBS IS READ AGAIN AS THE CALLER'S OWN, so neither their
	// figures nor whether they are partial say anything of another's jobs.
	if read, err = ownRead(r.Context(), a.readScopeOf(g), read, a.stats.computing, a.jobs.ScopedFacts); err != nil {
		if r.Context().Err() == nil {
			a.writeRefusal(w, refuseStatsUnreadable)
		}

		return
	}

	select {
	case a.stats.computing <- struct{}{}:
	case <-r.Context().Done():
		return
	}

	out := func() JobEnergy {
		defer func() { <-a.stats.computing }()

		return energyOf(q.window, trendBuckets[q.window], read, a.seenFacts(g, q, read))
	}()

	WriteJSON(w, http.StatusOK, out)
}

// factEnergy is one job's energy and its source: its host's measurement where it measured
// energy, an estimate for a bought shape no host measured, and false for neither.
func factEnergy(f *alloc.JobFact) (string, int64, int64, bool) {
	if u := f.Usage; u != nil && u.Measured(alloc.UsageEnergy) {
		return u.EnergySource, u.EnergyActiveMicrojoules, u.EnergyIdleMicrojoules, true
	}
	d, ran := f.Duration()
	if e, ok := jobrecord.EnergyEstimate(f.InstanceType, f.Usage, f.VCPU, d, ran); ok {
		return string(energyEstimate), e.Microjoules, 0, true
	}

	return "", 0, 0, false
}

// energyOf is the energy of the jobs seen, from a read.
func energyOf(window string, bucket time.Duration, read statsRead, seen []*alloc.JobFact) JobEnergy {
	n := int((read.until.Sub(read.since) + bucket - 1) / bucket)
	out := JobEnergy{Window: window, Since: read.since.Format(time.RFC3339), Until: read.until.Format(time.RFC3339),
		BucketMillis: bucket.Milliseconds(), Partial: read.partial, Buckets: make([]EnergyGroup, 0, n)}

	buckets := make([][]*alloc.JobFact, n)
	var all []*alloc.JobFact
	byTier, byWorkflow, byRepo, byNode := map[string][]*alloc.JobFact{}, map[string][]*alloc.JobFact{},
		map[string][]*alloc.JobFact{}, map[string][]*alloc.JobFact{}
	for _, f := range seen {
		// A JOB OUTSIDE THE WINDOW'S ENDS is in no bucket, whatever the read gave.
		if f.StartedAt.Before(read.since) || !f.StartedAt.Before(read.until) {
			continue
		}
		buckets[int(f.StartedAt.Sub(read.since)/bucket)] = append(buckets[int(f.StartedAt.Sub(read.since)/bucket)], f)
		all = append(all, f)
		byTier[f.Tier] = append(byTier[f.Tier], f)
		if wf := f.Workflow(); wf != "" {
			byWorkflow[wf] = append(byWorkflow[wf], f)
		}
		byRepo[f.Repo] = append(byRepo[f.Repo], f)
		node := f.Node
		if node == "" {
			node = f.InstanceType
		}
		byNode[node] = append(byNode[node], f)
	}
	for i, b := range buckets {
		out.Buckets = append(out.Buckets, energyGroupOf(read.since.Add(time.Duration(i)*bucket).Format(time.RFC3339), b))
	}
	out.Total = energyGroupOf("", all)
	out.Tiers = energyGroupsOf(byTier, 0)
	out.Workflows = energyGroupsOf(byWorkflow, energyWorkflows)
	out.Repositories = energyGroupsOf(byRepo, 0)
	out.Nodes = energyGroupsOf(byNode, 0)

	return out
}

// energyGroupsOf is each group's energy, the group whose largest single source measured the most
// first (never a sum across sources, which would rank a meter's whole machine against a CPU
// counter's share), at most most of them where most is above zero.
func energyGroupsOf(groups map[string][]*alloc.JobFact, most int) []EnergyGroup {
	out := make([]EnergyGroup, 0, len(groups))
	for name, facts := range groups {
		out = append(out, energyGroupOf(name, facts))
	}
	weight := func(g EnergyGroup) int64 {
		var w int64
		for _, s := range g.Sources {
			w = max(w, s.ActiveMicrojoules)
		}

		return w
	}
	slices.SortFunc(out, func(x, y EnergyGroup) int {
		return cmp.Or(cmp.Compare(weight(y), weight(x)), cmp.Compare(x.Name, y.Name))
	})
	if most > 0 && len(out) > most {
		out = out[:most]
	}

	return out
}

// energyGroupOf is one group's jobs and their energy, source by source, the source with the most
// jobs first.
func energyGroupOf(name string, facts []*alloc.JobFact) EnergyGroup {
	out := EnergyGroup{Name: name, Jobs: len(facts), Sources: []EnergySource{}}
	perJob := map[string][]int64{}
	idle := map[string]int64{}
	for _, f := range facts {
		source, active, idleUJ, ok := factEnergy(f)
		if !ok {
			out.Unmeasured++

			continue
		}
		perJob[source] = append(perJob[source], active)
		idle[source] += idleUJ
	}
	for source, values := range perJob {
		slices.Sort(values)
		var sum int64
		for _, v := range values {
			sum += v
		}
		out.Sources = append(out.Sources, EnergySource{Source: EnergyAttribution(source), Jobs: len(values), ActiveMicrojoules: sum,
			IdleMicrojoules: idle[source], P50Microjoules: nearestRank(values, 0.5), P90Microjoules: nearestRank(values, 0.9)})
	}
	slices.SortFunc(out.Sources, func(x, y EnergySource) int {
		return cmp.Or(cmp.Compare(y.Jobs, x.Jobs), cmp.Compare(x.Source, y.Source))
	})

	return out
}

// nearestRank is the value at fraction p of sorted values, nearest rank; zero for none.
func nearestRank(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(p*float64(len(sorted))+0.999999) - 1

	return sorted[max(0, min(i, len(sorted)-1))]
}

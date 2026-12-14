package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// seriesPerMinute is how many series one person reads a minute, each a decode of
// up to a stored series' bound.
const seriesPerMinute = 60

// JobUsageSeries is what one job's host measured it use over its run, sample by
// sample, as the job's usage report carried it. Every column but memory is
// cumulative from the first sample, so a rate is the difference of two points
// and a thinned series loses resolution but never a total.
type JobUsageSeries struct {
	// Unavailable is why there is no series (no usage report yet, a report that
	// came without one, or one retired past the deployment's retention), and
	// empty when there is one.
	Unavailable string `json:"unavailable"`
	// StartedAt is the first sample's time on the host's clock, RFC 3339 in UTC;
	// empty without a series.
	StartedAt string `json:"started_at"`
	// IntervalMillis is how often the host sampled the job, and Samples how many
	// samples the series holds before it was thinned to Points.
	IntervalMillis int64 `json:"interval_ms"`
	Samples        int   `json:"samples"`
	// Unmeasured names the groups the host could not read (cpu, memory, io, net,
	// and others), whose columns are zero for that reason, never measured as
	// zero.
	Unmeasured []string     `json:"unmeasured"`
	Points     []UsagePoint `json:"points"`
	// Live is true while the job runs and Points are what its node has measured of it so
	// far, read from that node now (#1765): the final series comes with its usage report.
	Live bool `json:"live"`
}

// UsagePoint is one kept sample. Gap names why the sampler did not see the
// interval ending at it (several merged into one when it was thinned), empty
// when it saw it: across a gap, what the point holds is that interval's total
// alone.
type UsagePoint struct {
	OffsetMillis   int64 `json:"offset_ms"`
	CPUMicros      int64 `json:"cpu_us"`
	MemoryBytes    int64 `json:"memory_bytes"`
	DiskReadBytes  int64 `json:"disk_read_bytes"`
	DiskWriteBytes int64 `json:"disk_write_bytes"`
	NetRxBytes     int64 `json:"net_rx_bytes"`
	NetTxBytes     int64 `json:"net_tx_bytes"`
	// EnergyMicrojoules is the job's active energy so far, as its host
	// attributed it; zero throughout where energy is among the series'
	// Unmeasured, never measured as none.
	EnergyMicrojoules int64  `json:"energy_uj"`
	Gap               string `json:"gap"`
}

var refuseSeriesTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
	"too many requests for jobs' usage just now; try again in a minute"}

// jobUsage answers one job's series, authorised on the job's own repository
// before anything else of it is read, as its record is.
func (a *API) jobUsage(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	if !validLease(lease) {
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	}
	if len(r.URL.Query()) != 0 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "a job's usage takes no parameter")

		return
	}
	if !a.seriesAsks.take(personKey(g)) {
		a.writeRefusal(w, refuseSeriesTooMany)

		return
	}

	one := a.admitOneJob(g)
	s, err := a.jobs.Series(r.Context(), lease, one.Admit)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	case errors.Is(err, jobrecord.ErrNotAdmitted):
		refuseJob(w, one)

		return
	case err != nil && afterRead(r.Context(), g, a.now()) == refuseGrantEnded:
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	case err != nil:
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the job's usage could not be read; try again")

		return
	}

	// AUTHORISED ONCE MORE, ENCODED AND BEFORE A BYTE IS WRITTEN, as one job's record is.
	body, err := json.Marshal(seriesOf(s))
	if err != nil {
		WriteError(w, http.StatusInternalServerError, CodeUnavailable, "the job's usage could not be encoded")

		return
	}
	if !a.mayStillAnswerJob(w, r, g, lease, s.Admission) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	WriteBody(w, append(body, '\n'))
}

// seriesOf is a job's series as the API answers it, as jobrecord built it.
func seriesOf(s jobrecord.Series) JobUsageSeries {
	out := JobUsageSeries{Unavailable: s.Unavailable, Samples: s.Samples, IntervalMillis: s.IntervalMillis,
		Unmeasured: append([]string{}, s.Unmeasured...), Points: []UsagePoint{}, Live: s.Live}
	if !s.StartedAt.IsZero() {
		out.StartedAt = s.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	for _, p := range s.Points {
		out.Points = append(out.Points, UsagePoint{OffsetMillis: p.OffsetMillis, CPUMicros: p.CPUMicros,
			MemoryBytes: p.MemoryBytes, DiskReadBytes: p.DiskReadBytes, DiskWriteBytes: p.DiskWriteBytes,
			NetRxBytes: p.NetRxBytes, NetTxBytes: p.NetTxBytes, EnergyMicrojoules: p.EnergyMicrojoules, Gap: p.Gap})
	}

	return out
}

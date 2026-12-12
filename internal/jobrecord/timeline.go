package jobrecord

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/usage"
)

// Timeline is a lease's stored series on the host's clock, or why there is
// none.
func Timeline(ctx context.Context, a *alloc.Allocator, rec alloc.JobRecord, measured *alloc.RecordedUsage,
) (*usage.Timeline, string) {
	tl, why, err := timeline(ctx, a, rec, measured)
	if err != nil {
		return nil, "the usage series could not be read: " + strconv.Quote(err.Error())
	}

	return tl, why
}

// timeline is Timeline with a series the ledger could not read as an error.
func timeline(ctx context.Context, a *alloc.Allocator, rec alloc.JobRecord, measured *alloc.RecordedUsage,
) (*usage.Timeline, string, error) {
	if measured == nil {
		return nil, NoUsageReport, nil
	}
	series, err := a.LeaseUsageSeries(ctx, rec.LeaseID)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound) && rec.SeriesRetiredAt != "":
		return nil, SeriesRetired(rec), nil
	case errors.Is(err, alloc.ErrLeaseNotFound) && rec.DetailRetiredAt != "":
		return nil, SeriesGoneWithDetail(rec), nil
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return nil, "the usage report came with no series", nil
	case err != nil:
		return nil, "", err
	}
	tl, err := usage.TimelineOf(series.Codec, series.Data)
	switch {
	case errors.Is(err, usage.ErrNoClock):
		return nil, "the series was recorded without its start on the host's clock (by a node, or for a " +
			"control plane, older than wire 28), so no step can be placed on it", nil
	case err != nil:
		return nil, "the usage series could not be decoded: " + strconv.Quote(err.Error()), nil
	}

	return &tl, "", nil
}

// MaxSeriesPoints is the most points a Series holds: enough to draw a chart a
// sample a pixel across a wide screen.
const MaxSeriesPoints = 720

// Series is a job's series as a reader who is not an operator is shown it: its
// samples thinned to at most MaxSeriesPoints with every total kept, or why there
// are none, and the groups its host did not measure, whose columns are zero for
// that reason.
type Series struct {
	// Admission is what the series was admitted by (#519), never encoded.
	Admission alloc.JobRepository `json:"-"`
	// Unavailable is why there are no points, empty when there are.
	Unavailable string
	// StartedAt is the first sample's time on the host's clock, the zero time
	// without one.
	StartedAt time.Time
	// Samples is how many samples the series held before it was thinned.
	Samples        int
	IntervalMillis int64
	Unmeasured     []string
	Points         []SeriesPoint
	// Live says the points are what the node running the job has measured of it so far,
	// read from it now (#1765), never the job's usage report.
	Live bool
}

// NoUsageReport is why a job has no series before its node reported its usage, which a
// running job has not yet.
const NoUsageReport = "no usage report was recorded"

// LiveSeriesOf is a running job's series from what its node answered: its samples so far in
// the clocked encoding with each unseen interval's cause, how often it sampled, and the
// groups it could not read. A series that cannot be decoded is said so, in one closed
// sentence, never the decoder's words.
func LiveSeriesOf(data []byte, intervalMillis int64, unmeasured []string) Series {
	measured := &alloc.RecordedUsage{}
	measured.Unmeasured, measured.IntervalMillis = append([]string(nil), unmeasured...), intervalMillis
	tl, err := usage.DecodeSeriesGaps(data)
	if err != nil {
		return SeriesOf(nil, "the running job's series could not be read back from its node", measured)
	}
	out := SeriesOf(&tl, "", measured)
	out.Live = len(out.Points) > 0

	return out
}

// SeriesPoint is one kept sample: every column but memory cumulative from the
// first, memory the level at that sample. Gap names why the sampler did not see
// the interval ending at it, several merged where it was thinned, and is empty
// when it saw it.
type SeriesPoint struct {
	OffsetMillis   int64
	CPUMicros      int64
	MemoryBytes    int64
	DiskReadBytes  int64
	DiskWriteBytes int64
	NetRxBytes     int64
	NetTxBytes     int64
	// EnergyMicrojoules is the job's active energy so far, as the host attributed
	// it; zero throughout where energy is among Unmeasured.
	EnergyMicrojoules int64
	Gap               string
}

// readerWhy is why there is no series as a reader who is not an operator is told
// it: the record's own reasons as they are, and a series that could not be read
// back, of whatever cause, in one closed sentence, never the decoder's words.
func readerWhy(why string, rec alloc.JobRecord) string {
	switch why {
	case "", NoUsageReport, "the usage report came with no series", SeriesRetired(rec), SeriesGoneWithDetail(rec):
		return why
	default:
		return "the usage series could not be read back"
	}
}

// SeriesOf is a series from a timeline, or from why there is none.
func SeriesOf(tl *usage.Timeline, why string, measured *alloc.RecordedUsage) Series {
	out := Series{Unavailable: why}
	if measured != nil {
		out.Unmeasured, out.IntervalMillis = measured.Unmeasured, measured.IntervalMillis
	}
	if tl == nil || len(tl.Points) == 0 {
		if out.Unavailable == "" {
			out.Unavailable = "the usage report came with no samples"
		}

		return out
	}

	out.StartedAt, out.Samples = tl.First, len(tl.Points)
	for _, p := range usage.Thin(tl.Points, MaxSeriesPoints) {
		gap := ""
		if p.Gap != usage.GapNone {
			gap = p.Gap.String()
		}
		out.Points = append(out.Points, SeriesPoint{OffsetMillis: p.OffsetMillis, CPUMicros: p.CPUUsage,
			MemoryBytes: p.MemoryCurrent, DiskReadBytes: p.DiskRead, DiskWriteBytes: p.DiskWrite, NetRxBytes: p.NetRx,
			NetTxBytes: p.NetTx, EnergyMicrojoules: p.EnergyActive, Gap: gap})
	}

	return out
}

// ReadSeries reads one job's series, admitted on its repository before the rest
// is read, as Read admits a record: jobrecord.ErrNotAdmitted for one admit
// refuses, alloc.ErrLeaseNotFound for a lease never assigned a job, and any
// other error could-not-tell, never a series of what could be read.
func ReadSeries(ctx context.Context, a *alloc.Allocator, leaseID string, admit func(alloc.JobRepository) bool,
) (Series, error) {
	var out Series

	err := Consistently(ctx, a, leaseID, func() (string, error) {
		rec, err := a.Job(ctx, leaseID)
		if err != nil {
			return UnreadMarker, err
		}
		if !admit(rec.Repository()) {
			return RetiredMarker(rec), ErrNotAdmitted
		}

		measured, err := ReadUsage(ctx, a, leaseID)
		if err != nil {
			return RetiredMarker(rec), err
		}

		tl, why, err := timeline(ctx, a, rec, measured)
		if err != nil {
			return RetiredMarker(rec), err
		}

		out = SeriesOf(tl, readerWhy(why, rec), measured)
		out.Admission = rec.Repository()

		return RetiredMarker(rec), nil
	}, nil)
	if err != nil {
		return Series{}, err
	}

	return out, nil
}

// DetailRetired says that a job's destinations, egress report and guest report
// were deleted past the deployment's retention, and when.
func DetailRetired(rec alloc.JobRecord) string {
	return "retired " + rec.DetailRetiredAt + ", past server.job_detail_retention: the destinations, the egress " +
		"report and the guest report are gone, and the usage summary is kept"
}

// SeriesRetired says that a job's per-sample series was deleted past its own
// retention (#519), and when.
func SeriesRetired(rec alloc.JobRecord) string {
	return "retired " + rec.SeriesRetiredAt + ", past server.job_series_retention: the per-sample series is gone, " +
		"and the usage summary is kept"
}

// SeriesGoneWithDetail says why a job whose detail was retired holds no series
// and whose series' own retirement is not recorded: an older billet retired its
// series with its detail, or its report came with none, which the ledger cannot
// tell apart.
func SeriesGoneWithDetail(rec alloc.JobRecord) string {
	return "no series is held: a billet that kept no series apart retired it with the job's detail at " +
		rec.DetailRetiredAt + ", past server.job_detail_retention, or the usage report came with none"
}

// RetiredMarker is the two retirements of a job's record, its detail's and its
// series', in one string Consistently compares: empty while neither is.
// UnreadMarker is the marker a build answers when it could not read the job's
// row, so says nothing of what was retired.
const UnreadMarker = "unread"

func RetiredMarker(rec alloc.JobRecord) string {
	return retiredMarker(rec.DetailRetiredAt, rec.SeriesRetiredAt)
}

func retiredMarker(detail, series string) string {
	if detail == "" && series == "" {
		return ""
	}

	return detail + "/" + series
}

// MaxGapsListed bounds the gaps a JSON record lists; past it, the rest are a
// count and a total. A series whose sampler failed every other read marks tens
// of thousands, and a record of them would bury everything else.
const MaxGapsListed = 1000

// SeriesJSON is the series' account of its own sampling in a JSON record: its
// first and last sample on the host's clock, how many samples it holds, how
// long it did not see in all, and each interval it did not see, the first
// MaxGapsListed of them, with GapsMore the count past those.
type SeriesJSON struct {
	First        string    `json:"first"`
	Last         string    `json:"last"`
	Samples      int       `json:"samples"`
	UnseenMillis int64     `json:"unseen_ms"`
	Gaps         []GapJSON `json:"gaps"`
	GapsMore     int       `json:"gaps_more"`
}

// GapJSON is one interval the series did not see.
type GapJSON struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Millis int64  `json:"ms"`
	Cause  string `json:"cause"`
}

// SeriesJSONOf is a series' account of its own sampling, or nil with no series
// on the host's clock.
func SeriesJSONOf(tl *usage.Timeline) *SeriesJSON {
	if tl == nil || len(tl.Points) == 0 {
		return nil
	}
	at := func(p usage.Point) string {
		return WallStamp(tl.First.Add(time.Duration(p.OffsetMillis) * time.Millisecond))
	}
	out := &SeriesJSON{First: at(tl.Points[0]), Last: at(tl.Points[len(tl.Points)-1]), Samples: len(tl.Points)}
	out.Gaps, out.GapsMore, out.UnseenMillis = GapsJSONOf(tl.Gaps())

	return out
}

// SeriesUnavailable is why a record has no series on the host's clock, empty
// when it has one or nothing is known of why.
func SeriesUnavailable(tl *usage.Timeline, unaligned string) string {
	switch {
	case tl == nil:
		return unaligned
	case len(tl.Points) == 0:
		return "the series holds no samples"
	default:
		return ""
	}
}

// GapsJSONOf lists gaps for a JSON record, the first MaxGapsListed of them,
// and answers how many more there are and how long all of them lasted. An
// empty list is an empty array, never null: a series that saw everything says
// so.
func GapsJSONOf(gaps []usage.Gap) ([]GapJSON, int, int64) {
	out := []GapJSON{}
	var unseen time.Duration
	for i, g := range gaps {
		unseen += g.Length()
		if i < MaxGapsListed {
			out = append(out, GapJSON{From: WallStamp(g.From), To: WallStamp(g.To),
				Millis: g.Length().Milliseconds(), Cause: g.Cause.String()})
		}
	}

	return out, max(len(gaps)-MaxGapsListed, 0), unseen.Milliseconds()
}

// GapsWithin is every gap that overlaps from..to, cut to it.
func GapsWithin(gaps []usage.Gap, from, to time.Time) []usage.Gap {
	var out []usage.Gap
	for _, g := range gaps {
		lo, hi := g.From, g.To
		if lo.Before(from) {
			lo = from
		}
		if hi.After(to) {
			hi = to
		}
		if hi.After(lo) {
			out = append(out, usage.Gap{From: lo, To: hi, Cause: g.Cause})
		}
	}

	return out
}

// WallStamp is a wall time as a JSON record writes it.
func WallStamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

package usage

import "time"

// RunWindow is what a series says of one run's window, from GitHub starting it to its result:
// how much of the window it covers, and, over the whole sample intervals inside the window, how
// much of those it covers and the CPU they hold. It judges nothing: how much coverage measures a
// run is its reader's rule (#519, #2104), so the figures are kept as they are, and a ledger row
// of them reads back to the same judgement as the series it came from.
type RunWindow struct {
	// Span is the window's length, and Covered how much of it the series covers.
	Span, Covered time.Duration
	// Inner says some whole sample interval lies inside the window; InnerSpan is the stretch
	// from the first such sample to the last, InnerCovered how much of that stretch the series
	// covers, and InnerCPUMicros the CPU over it. Each is zero when Inner is false.
	Inner          bool
	InnerSpan      time.Duration
	InnerCovered   time.Duration
	InnerCPUMicros int64
}

// RunWindowOf is what tl says of the window from to to.
func (tl Timeline) RunWindowOf(from, to time.Time) RunWindow {
	w := tl.Window(from, to)
	out := RunWindow{Span: w.Span, Covered: w.Covered}

	inner, _ := tl.SampleSpans(from, to)
	if inner == nil {
		return out
	}

	in := tl.Window(inner.From, inner.To)
	out.Inner, out.InnerSpan = true, inner.To.Sub(inner.From)
	out.InnerCovered, out.InnerCPUMicros = in.Covered, in.CPUMicros

	return out
}

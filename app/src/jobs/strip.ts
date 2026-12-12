// A job's steps laid across a time axis, as its VM reported them (#519): each step from its own
// mark to the next one's, the last to the axis's end. The marks are Unix seconds on the guest's
// clock, never billet's, laid on the host's axis with no correction for the two clocks' skew, so
// the strip is labelled as its VM's wherever it is drawn.

// StripSegment is one stretch of the strip: a step, or several steps each too narrow to name or
// begun in one second, counted in merged; from and to are shares of the axis, 0 to 1.
export interface StripSegment {
  name: string;
  from: number;
  to: number;
  merged: number;
}

// Cut is what the VM's report says of its own end: how many later steps its bounds left out, and
// whether it may have ended early (a report not received whole). Either leaves the last step it
// kept with no known end.
export interface Cut {
  dropped: number;
  partial: boolean;
}

// Strip is the segments drawn; how many steps fell outside the axis or ran backwards (a clock that
// moved back), which the strip says rather than draws; and the report's cut, under which the last
// step kept is not drawn.
export interface Strip {
  segments: StripSegment[];
  unplaced: number;
  cut: Cut;
}

const whole: Cut = { dropped: 0, partial: false };

// stripOf places steps on an axis from fromMs to toMs (Unix milliseconds). Steps begun in one second
// are one segment, counted; a run of steps each narrower than minShare of the axis is one segment,
// named for its one step or counted.
export function stripOf(steps: { name: string; at_s: number }[], fromMs: number, toMs: number, cut: Cut = whole, minShare = 0.03): Strip {
  const span = toMs - fromMs;
  if (!(span > 0)) {
    return { segments: [], unplaced: steps.length, cut };
  }
  const tailUnknown = cut.dropped > 0 || cut.partial;
  const placed: StripSegment[] = [];
  let unplaced = 0;
  // coincident are steps begun in the second the next one begins, carried into it.
  let coincident: string[] = [];
  steps.forEach((s, i) => {
    const start = s.at_s * 1000;
    const next = steps[i + 1];
    if (next === undefined && tailUnknown) {
      return;
    }
    const end = next !== undefined ? next.at_s * 1000 : toMs;
    // A STEP BEGUN IN THE SECOND THE NEXT BEGINS is counted with it, at the axis's start too.
    if (end === start && start >= fromMs && start < toMs) {
      coincident.push(s.name);
      return;
    }
    if (end <= start || end <= fromMs || start >= toMs) {
      unplaced += 1 + coincident.length;
      coincident = [];
      return;
    }
    const n = coincident.length + 1;
    placed.push({
      name: n > 1 ? `${n} steps` : s.name,
      from: (Math.max(start, fromMs) - fromMs) / span,
      to: (Math.min(end, toMs) - fromMs) / span,
      merged: n,
    });
    coincident = [];
  });
  unplaced += coincident.length;

  const segments: StripSegment[] = [];
  let narrow: StripSegment[] = [];
  const flush = () => {
    if (narrow.length === 1) {
      segments.push(narrow[0]!);
    } else if (narrow.length > 1) {
      const merged = narrow.reduce((n, p) => n + p.merged, 0);
      segments.push({ name: `${merged} steps`, from: narrow[0]!.from, to: narrow[narrow.length - 1]!.to, merged });
    }
    narrow = [];
  };
  for (const p of placed) {
    if (p.to - p.from < minShare) {
      narrow.push(p);
      continue;
    }
    flush();
    segments.push(p);
  }
  flush();

  return { segments, unplaced, cut };
}

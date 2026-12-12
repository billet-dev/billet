// A job's steps laid across a time axis, as its VM reported them (#519): each step from its own
// mark to the next one's, the last to the axis's end. The marks are Unix seconds on the guest's
// clock, never billet's, so the strip is labelled as its VM's wherever it is drawn.

// StripSegment is one stretch of the strip: a step, or several steps each too narrow to name,
// counted in merged; from and to are shares of the axis, 0 to 1.
export interface StripSegment {
  name: string;
  from: number;
  to: number;
  merged: number;
}

// Strip is the segments drawn; how many steps fell outside the axis or ran backwards (a clock
// that moved back), which the strip says rather than draws; and, where the VM left later steps
// out of its report, how many, since the last step it kept then has no known end and is not drawn.
export interface Strip {
  segments: StripSegment[];
  unplaced: number;
  dropped: number;
}

// stripOf places steps on an axis from fromMs to toMs (Unix milliseconds). A run of steps each
// narrower than minShare of the axis is one segment, named for its one step or counted. dropped
// is how many later steps the VM's report left out: then the last step kept ends where nothing
// says, and is left undrawn.
export function stripOf(steps: { name: string; at_s: number }[], fromMs: number, toMs: number, dropped = 0, minShare = 0.03): Strip {
  const span = toMs - fromMs;
  if (!(span > 0)) {
    return { segments: [], unplaced: steps.length, dropped };
  }
  const placed: StripSegment[] = [];
  let unplaced = 0;
  steps.forEach((s, i) => {
    const start = s.at_s * 1000;
    const next = steps[i + 1];
    if (next === undefined && dropped > 0) {
      return;
    }
    const end = next !== undefined ? next.at_s * 1000 : toMs;
    // A STEP BEGUN IN THE SAME SECOND AS THE NEXT has no width, and is counted with its neighbours.
    if (end < start || end < fromMs || start > toMs || (end === fromMs && start < fromMs)) {
      unplaced++;
      return;
    }
    placed.push({
      name: s.name,
      from: (Math.max(start, fromMs) - fromMs) / span,
      to: (Math.min(end, toMs) - fromMs) / span,
      merged: 1,
    });
  });

  const segments: StripSegment[] = [];
  let narrow: StripSegment[] = [];
  const flush = () => {
    if (narrow.length === 1) {
      segments.push(narrow[0]!);
    } else if (narrow.length > 1) {
      segments.push({ name: `${narrow.length} steps`, from: narrow[0]!.from, to: narrow[narrow.length - 1]!.to, merged: narrow.length });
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

  return { segments, unplaced, dropped };
}

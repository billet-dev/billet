import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { colors } from "../src/ui/theme";
import { scaleOf, seriesName, seriesWords, stretchesWords, type Series, type Trends } from "../src/screens/statsplit";
import {
  bucketNames,
  compareWords,
  countChange,
  coverWords,
  cpuWords,
  edgeWords,
  JobStatsScreen,
  timeChange,
  vcpuWords,
  type JobStats,
  type StatsBefore,
  type TierStats,
} from "../src/screens/jobstats";

const lease = (n: number) => n.toString(16).padStart(32, "0");

const emptyBucket = (start: string) => ({
  start,
  jobs: 0,
  succeeded: 0,
  failed: 0,
  cancelled: 0,
  other: 0,
  wait_p50_ms: null,
  wait_p90_ms: null,
  run_p50_ms: null,
  run_p90_ms: null,
});

function someSeries(group: string, jobs: number, failed: number, over: Partial<Series> = {}): Series {
  const b = { ...emptyBucket("2026-12-12T00:00:00Z"), jobs, succeeded: jobs - failed, failed, run_p50_ms: 60_000, run_p90_ms: 120_000 };

  return { group, rest: false, total: b, buckets: [emptyBucket("2026-12-11T00:00:00Z"), b], ...over };
}

function someTrends(over: Partial<Trends> = {}): Trends {
  const series = [someSeries("tier-alpha", 7, 1), someSeries("tier-beta", 3, 0), someSeries("", 2, 2, { rest: true })];
  const total = { ...emptyBucket("2026-12-06T00:00:00Z"), jobs: 12, succeeded: 9, failed: 3 };

  return {
    window: "7d",
    since: "2026-12-06T00:00:00Z",
    until: "2026-12-13T00:00:00Z",
    bucket_ms: 21_600_000,
    partial: false,
    total,
    buckets: [emptyBucket("2026-12-11T00:00:00Z"), total],
    split: "tier",
    series,
    ...over,
  };
}
const edges = [5000, 15000, 30000, 60000, 120000, 300000, 600000, 1800000, 3600000];
const none = { count: 0, p50_ms: null, p50_lease: "", p90_ms: null, p90_lease: "", p99_ms: null, p99_lease: "" };

function small(over: Partial<TierStats> = {}): TierStats {
  return {
    tier: "small",
    jobs: 11,
    wait: { count: 10, p50_ms: 5000, p50_lease: lease(5), p90_ms: 9000, p90_lease: lease(9), p99_ms: 10_000, p99_lease: lease(10) },
    run: { count: 10, p50_ms: 300_000, p50_lease: lease(5), p90_ms: 540_000, p90_lease: lease(9), p99_ms: 600_000, p99_lease: lease(10) },
    vcpu_hours: 1.8333,
    vcpu_jobs: 10,
    cpu_used: 0.375,
    cpu_measured: 2,
    wait_histogram: [4, 6, 0, 0, 0, 0, 0, 0, 0, 0],
    run_histogram: [0, 0, 0, 0, 0, 7, 3, 0, 0, 0],
    ...over,
  };
}

function compared(tiers: TierStats[]): StatsBefore {
  return { state: "compared", since: "2026-11-23T12:00:00Z", until: "2026-11-30T12:00:00Z", tiers };
}

function someStats(over: Partial<JobStats> = {}): JobStats {
  return {
    window: "7d",
    since: "2026-11-30T12:00:00Z",
    until: "2026-12-07T12:00:00Z",
    partial: false,
    histogram_edges_ms: edges,
    tiers: [
      small(),
      {
        tier: "large",
        jobs: 1,
        wait: none,
        run: none,
        vcpu_hours: null,
        vcpu_jobs: 0,
        cpu_used: null,
        cpu_measured: 0,
        wait_histogram: [0, 0, 0, 0, 0, 0, 0, 0, 0, 0],
        run_histogram: [0, 0, 0, 0, 0, 0, 0, 0, 0, 0],
      },
    ],
    slowest_workflows: [
      {
        workflow: "acme/web/.github/workflows/ci.yml",
        jobs: 10,
        run: { count: 10, p50_ms: 300_000, p50_lease: lease(5), p90_ms: 540_000, p90_lease: lease(9), p99_ms: 600_000, p99_lease: lease(10) },
      },
    ],
    before: compared([
      small({ jobs: 10, wait: { ...small().wait, p90_ms: 12_000 }, run: { ...small().run, p90_ms: 480_000 } }),
      small({ tier: "gpu", jobs: 3 }),
    ]),
    ...over,
  };
}

// parts is each drawn part of the charts by name, with what draws it.
function parts(): Map<string, Record<string, unknown>> {
  const out = new Map<string, Record<string, unknown>>();
  const walk = (n: unknown) => {
    if (!n || typeof n !== "object") return;
    if (Array.isArray(n)) return n.forEach(walk);
    const node = n as { props: Record<string, unknown>; children: unknown };
    if (node.props && node.props["data-part"]) {
      out.set(String(node.props["data-part"]), node.props);
    }
    walk(node.children);
  };
  walk(screen.toJSON());

  return out;
}

function aControlPlane(status: number, body: unknown, trends: unknown = someTrends()) {
  const asked: URL[] = [];
  const trendsAsked: URL[] = [];
  let answerWith = { status, body };
  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    // THE TRENDS ARE ASKED AND ANSWERED APART, the statistics' answer being the test's.
    if (url.pathname === "/api/v1/jobs/trends") {
      trendsAsked.push(url);

      return new Response(JSON.stringify(trends), { status: 200, headers: { "Content-Type": "application/json" } });
    }
    asked.push(url);

    return new Response(JSON.stringify(answerWith.body), {
      status: answerWith.status,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof fetch;

  return {
    asked,
    trendsAsked,
    answer: (s: number, b: unknown) => {
      answerWith = { status: s, body: b };
    },
    api: newApi("https://billet.example.com", fetchImpl),
  };
}

describe("the jobs' statistics", () => {
  it("asks for the last seven days against the week before, and shows each tier's figures and changes", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    expect(cp.asked[0]!.pathname).toBe("/api/v1/jobs/stats");
    expect(Object.fromEntries(cp.asked[0]!.searchParams)).toEqual({ window: "7d", compare: "before" });
    expect(screen.getByText(/ · every job you may see$/)).toBeTruthy();
    expect(screen.getByText(/^vs /)).toBeTruthy();
    // jobs 11 against 10; wait p90 9s against 12s; run p90 9m against 8m.
    expect(screen.getByText("+10%")).toBeTruthy();
    expect(screen.getByText("−3s")).toBeTruthy();
    expect(screen.getByText("+1m00s")).toBeTruthy();
    // A LONGER TIME WORSE, a shorter better, a count neither.
    const tone = (t: string) => [screen.getByText(t).props.style].flat().find((s: { color?: string }) => s?.color)?.color;
    expect(tone("+1m00s")).toBe(colors.bad);
    expect(tone("−3s")).toBe(colors.ok);
    expect(tone("+10%")).toBe(colors.muted);
    expect(screen.getByRole("link", { name: "small run p90 9m00s, +1m00s on the window before" })).toBeTruthy();
    // A TIER THAT RAN NONE BEFORE is new; one that ran only before is said apart.
    expect(screen.getByText("new")).toBeTruthy();
    expect(screen.getByText("Ran before, none now: gpu (3)")).toBeTruthy();
    expect(screen.getByText("Wait (10)")).toBeTruthy();
    expect(screen.getByText("1.8")).toBeTruthy();
    expect(screen.getByText("38%")).toBeTruthy();
    expect(screen.getByText("not measured")).toBeTruthy();
    expect(screen.getByText("acme/web/.github/workflows/ci.yml")).toBeTruthy();
    expect(screen.queryByText("partial")).toBeNull();
  });

  it("aligns each figure's header with its figures, to the right, and lets a tier's name take the row's spare width", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    const styleOf = (el: { props: { style?: unknown } }) => Object.assign({}, ...[el.props.style].flat(Infinity).filter(Boolean));
    // EVERY TABLE'S FIGURE HEADERS, both the tiers' and the workflows'.
    const heads = (t: string) => screen.getAllByText(t).map(styleOf).filter((s) => s.textTransform === "uppercase");
    for (const head of ["Jobs", "Wait p50", "Wait p90", "Run p50", "Run p90", "Run p99", "vCPU-h", "CPU used"]) {
      const found = heads(head);
      expect(found.length).toBeGreaterThan(0);
      for (const s of found) {
        expect([head, s.textAlign, s.width]).toEqual([head, "right", 82]);
      }
    }
    expect(heads("Tier")[0]!.flexGrow).toBe(1);
    expect(styleOf(screen.getByText("small")).flexGrow).toBe(1);
  });

  it("draws each tier's histograms, and says every bucket's count to a screen reader", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    expect(screen.getByLabelText("small run by bucket: <5s 0, 5s–15s 0, 15s–30s 0, 30s–1m 0, 1m–2m 0, 2m–5m 7, 5m–10m 3, 10m–30m 0, 30m–1h 0, ≥1h 0")).toBeTruthy();
    expect(screen.getByLabelText("large wait by bucket: none recorded")).toBeTruthy();
    expect(screen.getAllByText("Run (10)")).toHaveLength(1);
  });

  it("links each percentile to the job that holds it", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    const p99 = screen.getByRole("link", { name: "acme/web/.github/workflows/ci.yml run p99 10m00s" });
    expect(p99.props.href).toBe(`/jobs/${lease(10)}`);
    expect(screen.getByRole("link", { name: "small wait p90 9s, −3s on the window before" }).props.href).toBe(`/jobs/${lease(9)}`);
  });

  it("asks again for a window before not read in time, keeping the figures shown", async () => {
    const cp = aControlPlane(200, someStats({ before: { state: "not_in_time", since: "", until: "", tiers: [] } }));
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("not compared yet");

    cp.answer(200, someStats());
    await fireEvent.press(screen.getByRole("button", { name: "Compare again" }));
    await screen.findByText("+10%");
    expect(cp.asked).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Compare again" })).toBeNull();
  });

  it("shows no change where the windows do not compare, and says why", async () => {
    const cp = aControlPlane(200, someStats({ before: { state: "unrecorded", since: "2026-11-23T12:00:00Z", until: "2026-11-30T12:00:00Z", tiers: [small({ tier: "gpu", jobs: 3 }), small({ jobs: 2 })] } }));
    // TIERS GIVEN BESIDE A STATE THAT DOES NOT COMPARE are not compared against either.
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    expect(screen.getByText("not compared")).toBeTruthy();
    expect(screen.queryByText("+10%")).toBeNull();
    expect(screen.queryByText("new")).toBeNull();
    expect(screen.queryByText(/^Ran before/)).toBeNull();
  });

  it("narrows to what was typed once it is applied, a window at once, and says a partial read", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    cp.answer(200, someStats({ window: "30d", partial: true, tiers: [], slowest_workflows: [], before: { state: "partial", since: "", until: "", tiers: [] } }));
    await fireEvent.changeText(screen.getByLabelText("Repository"), " acme/web ");
    expect(cp.asked).toHaveLength(1);
    await fireEvent(screen.getByLabelText("Repository"), "submitEditing");
    await screen.findByText("No job you may see started in this window.");
    expect(Object.fromEntries(cp.asked[1]!.searchParams)).toEqual({ window: "7d", compare: "before", repository: "acme/web" });

    // APPLIED AGAIN UNCHANGED, it is not asked for again.
    await fireEvent(screen.getByLabelText("Repository"), "blur");
    expect(cp.asked).toHaveLength(2);

    await fireEvent.press(screen.getByRole("button", { name: "30d" }));
    await act(async () => {});
    expect(Object.fromEntries(cp.asked[2]!.searchParams)).toEqual({ window: "30d", compare: "before", repository: "acme/web" });
    // THE WINDOW SHOWN, pressed again, is not asked for again.
    await fireEvent.press(screen.getByRole("button", { name: "30d" }));
    await act(async () => {});
    expect(cp.asked).toHaveLength(3);
    expect(screen.getByText(/ · in acme\/web$/)).toBeTruthy();
    expect(screen.getByText("partial")).toBeTruthy();
    expect(screen.getByText("No run of a job you may see is recorded in this window.")).toBeTruthy();
  });

  it("says statistics it could not read as could-not-tell, and asks again", async () => {
    const cp = aControlPlane(503, { error: { code: "unavailable", message: "the jobs could not be read; try again" } });
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Could not tell");
    expect(screen.queryByText("No job you may see started in this window.")).toBeNull();

    cp.answer(200, someStats());
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("small");
  });

  it("says too many asks in the API's words", async () => {
    const cp = aControlPlane(429, {
      error: { code: "too_many_requests", message: "too many requests for statistics just now; try again in a minute" },
    });
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("too many requests for statistics just now; try again in a minute");
    await act(async () => {});
    expect(screen.getByText("Refused")).toBeTruthy();
  });

  it("words what the figures are over, and each figure the API did not record as such, never as zero", () => {
    expect(coverWords({ window: "7d", repository: "", tier: "" })).toBe("every job you may see");
    expect(coverWords({ window: "7d", repository: "acme/web", tier: "small" })).toBe("in acme/web on small");
    expect(vcpuWords({ vcpu_hours: 0, vcpu_jobs: 2 })).toBe("0.0");
    expect(vcpuWords({ vcpu_hours: null, vcpu_jobs: 0 })).toBe("–");
    expect(cpuWords({ cpu_used: null, cpu_measured: 0 })).toBe("not measured");
    expect(cpuWords({ cpu_used: 0, cpu_measured: 3 })).toBe("0%");
  });

  it("words a change against the window before, and none where either figure is missing", () => {
    expect(countChange(11, 10)).toBe("+10%");
    expect(countChange(9, 10)).toBe("−10%");
    expect(countChange(199, 200)).toBe("−1%");
    expect(countChange(201, 200)).toBe("+1%");
    expect(countChange(10, 10)).toBe("same");
    expect(countChange(4, 0)).toBe("new");
    expect(countChange(0, 0)).toBe("same");
    expect(countChange(4, undefined)).toBe("");
    expect(timeChange(9000, 12_000)).toBe("−3s");
    expect(timeChange(540_000, 480_000)).toBe("+1m00s");
    expect(timeChange(5400, 5000)).toBe("same");
    expect(timeChange(null, 5000)).toBe("");
    expect(timeChange(5000, null)).toBe("");
  });

  it("names a histogram's buckets by its edges, open at both ends", () => {
    expect(edgeWords(5000)).toBe("5s");
    expect(edgeWords(120_000)).toBe("2m");
    expect(edgeWords(3_600_000)).toBe("1h");
    expect(bucketNames([5000, 60_000])).toEqual(["<5s", "5s–1m", "≥1m"]);
    expect(bucketNames([])).toEqual([]);
  });

  it("says each state of the comparison as the API decided it", () => {
    const at = { since: "2026-11-23T12:00:00Z", until: "2026-11-30T12:00:00Z", tiers: [] };
    expect(compareWords({ state: "compared", ...at }, "7d").short).toMatch(/^vs /);
    for (const state of ["partial", "unrecorded", "unreadable"] as const) {
      expect(compareWords({ state, ...at }, "7d").short).toBe("not compared");
    }
    expect(compareWords({ state: "not_in_time", ...at }, "7d").short).toBe("not compared yet");
    expect(compareWords({ state: "unrecorded", ...at }, "7d").long).toMatch(/before the 7d before this one/);
    expect(compareWords(null, "7d").short).toBe("not compared");
  });
});

describe("the jobs over time", () => {
  it("asks for the trends split by tier after the figures, and by workflow when chosen, over what the figures are over", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Everything else");

    expect(cp.asked[0]!.pathname).toBe("/api/v1/jobs/stats");
    const trendsAsks = () => cp.trendsAsked.map((u) => Object.fromEntries(u.searchParams));
    expect(trendsAsks()).toEqual([{ window: "7d", split: "tier" }]);
    expect(screen.getByText("tier-alpha")).toBeTruthy();
    expect(screen.getByText("7 jobs · 1 failed · run p50 1m00s · p90 2m00s")).toBeTruthy();
    expect(screen.getByText("2 jobs · 2 failed · run p50 1m00s · p90 2m00s")).toBeTruthy();

    await act(async () => {
      fireEvent.press(screen.getByRole("button", { name: "Workflow" }));
    });
    expect(trendsAsks()).toEqual([
      { window: "7d", split: "tier" },
      { window: "7d", split: "workflow" },
    ]);
    // THE SPLIT SHOWN is never asked again.
    await act(async () => {
      fireEvent.press(screen.getByRole("button", { name: "Workflow" }));
    });
    expect(trendsAsks()).toHaveLength(2);
  });

  it("asks nothing over time while the figures could not be read", async () => {
    const cp = aControlPlane(503, { error: { code: "unavailable", message: "the statistics could not be read" } });
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText(/could not be read/);
    expect(cp.trendsAsked).toHaveLength(0);
  });

  it("says a window with no job as none, a partial one as none in the part read, never empty charts", async () => {
    const empty = someTrends({ total: { ...someTrends().total, jobs: 0, succeeded: 0, failed: 0 }, series: [] });
    const cp = aControlPlane(200, someStats(), empty);
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    expect(await screen.findAllByText("No job you may see started in this window.")).toBeTruthy();

    const partial = aControlPlane(200, someStats(), { ...empty, partial: true });
    await render(<JobStatsScreen api={partial.api} ask={(c) => answer(c)} />);
    expect(await screen.findByText(/^No job matching what you asked for is in the part of this window read/)).toBeTruthy();
  });

  it("draws every card to one scale: a group of half the jobs, half as tall; half the run, half as high", async () => {
    const beta = someSeries("tier-beta", 3, 0);
    beta.buckets = (beta.buckets ?? []).map((b) => (b.jobs > 0 ? { ...b, run_p90_ms: 60_000 } : b));
    const cp = aControlPlane(200, someStats(), someTrends({ series: [someSeries("tier-alpha", 6, 0), beta] }));
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("tier-beta");
    const height = (part: string) => Number(parts().get(part)?.height);
    expect(height("tier-alpha/succeeded-1")).toBeGreaterThan(0);
    expect(height("tier-beta/succeeded-1") / height("tier-alpha/succeeded-1")).toBeCloseTo(0.5);
    // THE RUN TO ONE SCALE, the longest p90 (2m00s) with a tenth above it, in a chart 48 high: alpha's
    // 2m00s at 4.36 from the top, beta's 1m00s at 26.18.
    const y = (part: string) => {
      const d = String(parts().get(part)?.d ?? "");
      const m = /^M[\d.]+,([\d.]+)/.exec(d);
      expect(m).not.toBeNull();

      return Number(m![1]);
    };
    expect(y("tier-alpha/p90")).toBeCloseTo(4.36);
    expect(y("tier-beta/p90")).toBeCloseTo(26.18);
  });

  it("names each series, the rest and a group with no name, and draws every chart to one scale", () => {
    expect(seriesName(someSeries("small", 1, 0), "tier")).toBe("small");
    expect(seriesName(someSeries("", 1, 0, { rest: true }), "tier")).toBe("Everything else");
    expect(seriesName(someSeries("", 1, 0), "tier")).toBe("no tier recorded");
    expect(seriesName(someSeries("", 1, 0), "workflow")).toBe("no workflow recorded");
    expect(seriesWords(someSeries("small", 1, 0))).toBe("1 job · 0 failed · run p50 1m00s · p90 2m00s");
    // THE BUSIEST STRETCH OF ANY GROUP, and the longest run p90 of any, with room above it.
    expect(scaleOf([someSeries("a", 7, 1), someSeries("b", 3, 0, { buckets: [{ ...emptyBucket("x"), jobs: 3, run_p90_ms: 600_000 }] })])).toEqual({
      jobs: 7,
      run: 660_000,
    });
    // NEVER A ZERO RUN SCALE, so a run measured as none is still drawn.
    expect(scaleOf([])).toEqual({ jobs: 1, run: 1 });
    expect(stretchesWords(someSeries("a", 7, 1), { bucket_ms: 21_600_000, window: "7d" })).toMatch(
      /^busiest .*, 7 jobs, 1 failed; longest run p90 2m00s /,
    );
  });
});

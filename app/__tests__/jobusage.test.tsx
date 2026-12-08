import { fireEvent, render, screen } from "@testing-library/react-native";
import { View } from "react-native";

import { answer, newApi } from "../src/api/client";
import { averageOf, levelSteps, measured, peakOf, rateSteps, rateWords, stepPath, unseenSpans, type UsagePoint, type UsageSeries } from "../src/jobs/series";
import { JobView } from "../src/screens/jobscreen";
import { JobUsageView, SeriesView } from "../src/screens/jobusage";
import { aJobRecord } from "./fixtures";

const p = (offset_ms: number, cpu_us: number, over: Partial<UsagePoint> = {}): UsagePoint => ({
  offset_ms,
  cpu_us,
  memory_bytes: 0,
  disk_read_bytes: 0,
  disk_write_bytes: 0,
  net_rx_bytes: 0,
  net_tx_bytes: 0,
  gap: "",
  ...over,
});

const aSeries = (over: Partial<UsageSeries> = {}): UsageSeries => ({
  unavailable: "",
  started_at: "2026-12-08T09:00:00Z",
  interval_ms: 1000,
  samples: 4,
  unmeasured: ["energy"],
  points: [
    p(0, 0, { memory_bytes: 100 << 20 }),
    p(1000, 2_000_000, { memory_bytes: 300 << 20, disk_write_bytes: 1 << 20 }),
    p(3000, 3_000_000, { memory_bytes: 200 << 20, disk_write_bytes: 1 << 20, gap: "missed_tick" }),
    p(4000, 3_500_000, { memory_bytes: 250 << 20, disk_write_bytes: 3 << 20 }),
  ],
  ...over,
});

describe("a job's series, drawn", () => {
  it("is each interval's rate, an interval the host did not see carrying none", () => {
    const steps = rateSteps(aSeries().points!, "cpu_us", 1_000_000);
    expect(steps.map((s) => [s.from, s.to, s.seen])).toEqual([
      [0, 1000, true],
      [1000, 3000, false],
      [3000, 4000, true],
    ]);
    expect(steps[0]!.value).toBe(2);
    expect(steps[2]!.value).toBe(0.5);
    expect(peakOf(steps)).toBe(2);
    // WEIGHTED BY EACH SEEN INTERVAL'S LENGTH, the unseen one out of it.
    expect(averageOf(steps)).toBe(1.25);
    expect(unseenSpans(steps)).toEqual([{ from: 1000, to: 3000 }]);
  });

  it("takes a counter that fell, or an interval of no length, as unseen, never a rate below zero", () => {
    const steps = rateSteps([p(0, 500), p(1000, 100), p(1000, 200), p(2000, 300)], "cpu_us");
    expect(steps.map((s) => s.seen)).toEqual([false, false, true]);
    expect(peakOf([{ from: 0, to: 1, value: 3, seen: false }])).toBeNull();
    // TWO UNSEEN INTERVALS THAT TOUCH ARE ONE STRETCH, and one apart from them another.
    expect(unseenSpans(steps)).toEqual([{ from: 0, to: 1000 }]);
    const runs = rateSteps([p(0, 0), p(1000, 1, { gap: "slow_read" }), p(2000, 2, { gap: "slow_read" }), p(3000, 3), p(4000, 4, { gap: "failed_read" })], "cpu_us");
    expect(unseenSpans(runs)).toEqual([
      { from: 0, to: 2000 },
      { from: 3000, to: 4000 },
    ]);
    expect(averageOf([])).toBeNull();
  });

  it("is memory's level at each sample, never a rate", () => {
    expect(levelSteps(aSeries().points!).map((s) => [s.value, s.seen])).toEqual([
      [300 << 20, true],
      [200 << 20, false],
      [250 << 20, true],
    ]);
  });

  it("draws each run of seen intervals as an area of its own, broken where the host did not see", () => {
    const d = stepPath(rateSteps(aSeries().points!, "cpu_us", 1_000_000), 4000, 2, 400, 100);
    expect(d).toBe("M0,100L0,0L100,0L100,100ZM300,100L300,75L400,75L400,100Z");
    expect(stepPath([], 0, 2, 400, 100)).toBe("");
    expect(stepPath(rateSteps(aSeries().points!, "cpu_us"), 4000, 0, 400, 100)).toBe("");
  });

  it("says rates and which groups the host measured", () => {
    expect(rateWords(512)).toBe("512 B/s");
    expect(rateWords(3 << 20)).toBe("3.0 MiB/s");
    expect(measured(aSeries(), "cpu")).toBe(true);
    expect(measured(aSeries(), "energy")).toBe(false);
  });
});

// parts is each drawn part of every chart: its name and its path or place.
function parts(): { part: string; d: string }[] {
  const out: { part: string; d: string }[] = [];
  const walk = (n: unknown) => {
    if (!n || typeof n !== "object") return;
    if (Array.isArray(n)) return n.forEach(walk);
    const node = n as { type: string; props: Record<string, unknown>; children: unknown };
    if (node.props && node.props["data-part"]) {
      out.push({ part: String(node.props["data-part"]), d: String(node.props.d ?? node.props.x ?? node.props.y1 ?? "") });
    }
    walk(node.children);
  };
  walk(screen.toJSON());

  return out;
}

describe("a job's usage tab", () => {
  it("charts CPU and memory against what was charged, shades what the host did not see, and words disk writes as asked", async () => {
    await render(
      <View>
        <SeriesView series={aSeries()} vcpu={4} memoryBytes={1 << 30} />
      </View>,
    );

    expect(screen.getByText(/Measured by its host every 1s from .+, over 4s: 4 samples\./)).toBeTruthy();
    expect(screen.getByText(/Shaded stretches are ones the host did not see/)).toBeTruthy();
    expect(screen.getByText(/used: peak 2\.00 cores, average 1\.25 cores$/)).toBeTruthy();
    expect(screen.getByText("- - 4 vCPU charged")).toBeTruthy();
    expect(screen.getByText("- - 1.0 GiB charged")).toBeTruthy();
    expect(screen.getByText(/Written is what the job asked of its devices.+not what reached the drive\./)).toBeTruthy();
    const drawn = parts();
    expect(drawn.filter((d) => d.part === "unseen")).toHaveLength(4);
    expect(drawn.filter((d) => d.part === "limit")).toHaveLength(2);
    expect(drawn.find((d) => d.part === "used")!.d).toContain("Z");
  });

  it("says a group its host did not measure as not measured, never as none", async () => {
    await render(
      <View>
        <SeriesView series={aSeries({ unmeasured: ["io", "net"] })} vcpu={4} memoryBytes={1 << 30} />
      </View>,
    );
    expect(screen.getAllByText("Not measured by its host.")).toHaveLength(2);
    expect(screen.queryByText(/written: peak/)).toBeNull();
    expect(screen.queryByText(/received: peak/)).toBeNull();
    expect(screen.getByText(/used: peak/)).toBeTruthy();
  });

  it("says why there is no series, and draws nothing of one", async () => {
    await render(
      <View>
        <SeriesView series={aSeries({ unavailable: "no usage report was recorded", points: [], samples: 0, started_at: "" })} vcpu={4} memoryBytes={1} />
      </View>,
    );
    expect(screen.getByText("no usage report was recorded")).toBeTruthy();
    expect(parts()).toHaveLength(0);
  });

  it("asks for the job's series once its tab is first shown, and says a refusal in the API's words", async () => {
    const asked: string[] = [];
    const fetchImpl = (async (req: Request) => {
      const url = new URL(req.url);
      asked.push(url.pathname);
      if (url.pathname.endsWith("/usage")) {
        return new Response(JSON.stringify({ error: { code: "unavailable", message: "the job's usage could not be read; try again" } }), {
          status: 503,
          headers: { "Content-Type": "application/json" },
        });
      }

      return new Response("{}", { status: 404 });
    }) as unknown as typeof fetch;
    const api = newApi("https://billet.example.com", fetchImpl);
    const rec = aJobRecord();
    await render(<JobView rec={rec} usage={<JobUsageView lease={rec.lease} api={api} ask={(c) => answer(c)} vcpu={2} memoryBytes={1} />} />);
    expect(asked).toHaveLength(0);

    await fireEvent.press(screen.getByTestId("tab-usage"));
    await screen.findByText("the job's usage could not be read; try again");
    expect(asked).toEqual([`/api/v1/jobs/${rec.lease}/usage`]);
    expect(screen.getByText("Could not tell")).toBeTruthy();
  });
});

import { act, fireEvent, render, screen } from "@testing-library/react-native";
import { View } from "react-native";

import { answer, newApi } from "../src/api/client";
import {
  averageOf,
  levelSteps,
  measured,
  peakOf,
  rateSteps,
  rateWords,
  spanWords,
  stepPath,
  unseenAcross,
  unseenSpans,
  type UsagePoint,
  type UsageSeries,
} from "../src/jobs/series";
import { durationWords } from "../src/jobs/words";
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
  energy_uj: 0,
  gap: "",
  ...over,
});

const aSeries = (over: Partial<UsageSeries> = {}): UsageSeries => ({
  unavailable: "",
  live: false,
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
  it("draws a job's energy as power and says its total, and says none was measured where it was not", async () => {
    const energy = aSeries({
      unmeasured: [],
      samples: 3,
      points: [p(0, 0, { energy_uj: 0 }), p(2000, 1_000_000, { energy_uj: 120_000_000 }), p(4000, 2_000_000, { energy_uj: 3_000_000_000 })],
    });
    await render(<SeriesView series={energy} vcpu={2} memoryBytes={4 << 30} />);
    expect(screen.getByText("Energy")).toBeTruthy();
    expect(screen.getByText("3.0 kJ in all")).toBeTruthy();
    expect(screen.getByText(/power: highest 2s mean 1440\.0 W, average 750\.0 W/)).toBeTruthy();

    await render(<SeriesView series={aSeries()} vcpu={2} memoryBytes={4 << 30} />);
    expect(screen.getAllByText("Not measured by its host.").length).toBeGreaterThan(0);
    expect(screen.queryByText(/in all$/)).toBeNull();
  });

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

  // THE CONTROL PLANE SETTLES A SERIES BEFORE IT ANSWERS IT (usage.Thin): this is the app's own guard
  // against one that was not.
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

  it("is unseen across a chart where any of its lines did not see", () => {
    const a = rateSteps([p(0, 0), p(1000, 1), p(2000, 2), p(3000, 3)], "cpu_us");
    const b = rateSteps([p(0, 0), p(1000, 1), p(2000, 0), p(3000, 3)], "cpu_us");
    expect(unseenAcross([a, b])).toEqual([{ from: 1000, to: 2000 }]);
    expect(unseenAcross([a])).toEqual([]);
  });

  it("says a stretch below a second in milliseconds and below a minute to a tenth", () => {
    expect(spanWords(250, durationWords)).toBe("250 ms");
    expect(spanWords(1500, durationWords)).toBe("1.5s");
    expect(spanWords(4000, durationWords)).toBe(durationWords(4000));
    expect(spanWords(90_500, durationWords)).toBe(durationWords(90_500));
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

    expect(screen.getByText("every 1s  ·  4s  ·  4 points")).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "About these charts" }));
    expect(screen.getByText(/Measured by its host every 1s from .+, over 4s: 4 points kept\. Shaded stretches are ones the host did not see/)).toBeTruthy();
    expect(screen.getByText(/used: peak 2\.00 cores, average 1\.25 cores over the time seen$/)).toBeTruthy();
    // MEMORY IS A LEVEL: its highest is a sample's, never a peak.
    expect(screen.getByText(/in use: highest sampled 300\.0 MiB, average .+ over the time seen$/)).toBeTruthy();
    expect(screen.queryByText(/in use: peak/)).toBeNull();
    await fireEvent.press(screen.getByRole("button", { name: "About the cpu chart" }));
    expect(screen.getByText(/Its cgroup's CPU: its vCPUs and, for a microVM, the VMM's own threads/)).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "About the network chart" }));
    expect(screen.getByText("From the guest's side, as the host counted its interface.")).toBeTruthy();
    expect(screen.getByText("- - 4 vCPU charged")).toBeTruthy();
    expect(screen.getByText("- - 1.0 GiB charged")).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "About the disk chart" }));
    expect(screen.getByText(/Written is what the job asked of its devices.+not what reached the drive\./)).toBeTruthy();
    const drawn = parts();
    expect(drawn.filter((d) => d.part === "unseen")).toHaveLength(4);
    expect(drawn.filter((d) => d.part === "limit")).toHaveLength(2);
    // CPU UP TO 2 CORES, ITS TOP 4 vCPU WITH ROOM: 2 of 4.2 at 0 to 1 s, a break, 0.5 at 3 to 4 s.
    expect(drawn.find((d) => d.part === "used")!.d).toBe("M0,72L0,37.71L150,37.71L150,72ZM450,72L450,63.43L600,63.43L600,72Z");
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

  it("says a thinned series' rates as means over their stretch, never a sample's peak", async () => {
    const points = Array.from({ length: 11 }, (_, i) => p(i * 10_000, i * 5_000_000, { memory_bytes: 1 << 30 }));
    await render(
      <View>
        <SeriesView series={aSeries({ samples: 101, points })} vcpu={1} memoryBytes={2 << 30} />
      </View>,
    );
    await fireEvent.press(screen.getByRole("button", { name: "About these charts" }));
    expect(screen.getByText(/101 points kept, drawn as 11, each about 10s with every total kept\./)).toBeTruthy();
    expect(screen.getByText(/used: highest 10s mean 0\.50 cores, average 0\.50 cores$/)).toBeTruthy();
  });

  it("says a rate's highest by the step it is over: a sample's peak, or a stretch's mean", async () => {
    // KEPT EVERY FIVE SECONDS, the last second its own: four cores in it alone.
    const points = [
      p(0, 0, { memory_bytes: 1 << 30 }),
      p(5000, 0, { memory_bytes: 1 << 30 }),
      p(10_000, 0, { memory_bytes: 1 << 30 }),
      p(11_000, 4_000_000, { memory_bytes: 1 << 30 }),
    ];
    await render(
      <View>
        <SeriesView series={aSeries({ samples: 4, points })} vcpu={4} memoryBytes={2 << 30} />
      </View>,
    );
    expect(screen.getByText(/used: peak 4\.00 cores/)).toBeTruthy();
  });

  it("says a running job's series comes when it ends, and one that ended without one as the API says", async () => {
    const none = aSeries({ unavailable: "no usage report was recorded", points: [], samples: 0, started_at: "" });
    await render(
      <View>
        <SeriesView series={none} vcpu={4} memoryBytes={1} ended={false} />
        <SeriesView series={none} vcpu={4} memoryBytes={1} ended />
      </View>,
    );
    expect(screen.getByText("What its host measures reaches the control plane when the job ends; this reads it again then.")).toBeTruthy();
    expect(screen.getByText("no usage report was recorded")).toBeTruthy();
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
    await render(
      <JobView rec={rec} usage={<JobUsageView lease={rec.lease} api={api} ask={(c) => answer(c)} vcpu={2} memoryBytes={1} reportedAt="" ended />} />,
    );
    expect(asked).toHaveLength(0);

    await fireEvent.press(screen.getByTestId("tab-usage"));
    await screen.findByText("the job's usage could not be read; try again");
    expect(asked).toEqual([`/api/v1/jobs/${rec.lease}/usage`]);
    expect(screen.getByText("Could not tell")).toBeTruthy();
  });
});

describe("a job's usage tab, as its job ends", () => {
  it("says a live series whose latest read failed is not updated, keeping the last answer", async () => {
    await render(<SeriesView series={aSeries({ live: true })} vcpu={4} memoryBytes={1 << 30} ended={false} stale="the job's usage could not be read; try again" />);
    expect(screen.getByText(/^live, not updated/)).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "About these charts" }));
    expect(screen.getByText(/The last read failed \(the job's usage could not be read; try again\), so this is the last answer\./)).toBeTruthy();
  });

  it("reads the series again when the job's report has arrived", async () => {
    let asked = 0;
    const fetchImpl = (async () => {
      asked++;
      const body =
        asked === 1
          ? aSeries({ unavailable: "no usage report was recorded", points: [], samples: 0, started_at: "" })
          : aSeries();

      return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
    const api = newApi("https://billet.example.com", fetchImpl);
    const view = (reportedAt: string) => <JobUsageView lease="0123456789abcdef0123456789abcdef" api={api} ask={(c) => answer(c)} vcpu={4} memoryBytes={1 << 30} reportedAt={reportedAt} ended={false} />;

    const { rerender } = await render(view(""));
    await screen.findByText("What its host measures reaches the control plane when the job ends; this reads it again then.");
    await rerender(view(""));
    expect(asked).toBe(1);

    await rerender(view("2026-12-08T09:05:00Z"));
    await screen.findByText(/4 points/);
    expect(asked).toBe(2);
  });

  it("reads a running job's series again every five seconds, says it is live, and stops once the job has ended", async () => {
    jest.useFakeTimers();
    try {
      let asked = 0;
      const fetchImpl = (async () => {
        asked++;

        return new Response(JSON.stringify(aSeries({ live: true, samples: 3 + asked })), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }) as unknown as typeof fetch;
      const api = newApi("https://billet.example.com", fetchImpl);
      const view = (ended: boolean) => <JobUsageView lease="0123456789abcdef0123456789abcdef" api={api} ask={(c) => answer(c)} vcpu={4} memoryBytes={1 << 30} reportedAt="" ended={ended} />;

      const { rerender } = await render(view(false));
      await screen.findByText(/^live, so far/);
      await fireEvent.press(screen.getByLabelText("About these charts"));
      expect(screen.getByText(/Still running: what the node running it has measured so far/)).toBeTruthy();
      expect(asked).toBe(1);

      await act(async () => {
        jest.advanceTimersByTime(5_000);
      });
      expect(asked).toBe(2);
      await screen.findByText(/^live, so far .* 5 points$/);

      // ENDED, IT IS READ ONCE MORE, so no live answer is left standing, and then no more.
      await rerender(view(true));
      expect(asked).toBe(3);
      await act(async () => {
        jest.advanceTimersByTime(15_000);
      });
      expect(asked).toBe(3);
    } finally {
      jest.useRealTimers();
    }
  });
});

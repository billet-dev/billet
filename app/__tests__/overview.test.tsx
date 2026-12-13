import { act, fireEvent, render, screen } from "@testing-library/react-native";
import { View } from "react-native";

import { answer, newApi } from "../src/api/client";
import { bucketWords, failedShare, linePath, OverviewScreen, stretchWords, TrendsView, type Bucket, type Choice, type Trends } from "../src/screens/overview";

const bucket = (start: string, over: Partial<Bucket> = {}): Bucket => ({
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
  ...over,
});

const aTrends = (over: Partial<Trends> = {}): Trends => ({
  window: "24h",
  since: "2026-12-07T12:00:00Z",
  until: "2026-12-08T12:00:00Z",
  bucket_ms: 3_600_000,
  partial: false,
  split: "",
  series: [],
  total: bucket("2026-12-07T12:00:00Z", { jobs: 12, succeeded: 8, failed: 2, cancelled: 2, wait_p50_ms: 2000, wait_p90_ms: 30_000, run_p50_ms: 240_000, run_p90_ms: 540_000 }),
  buckets: [
    bucket("2026-12-08T09:00:00Z", { jobs: 4, succeeded: 3, failed: 1, wait_p50_ms: 1000, wait_p90_ms: 4000, run_p50_ms: 60_000, run_p90_ms: 120_000 }),
    bucket("2026-12-08T10:00:00Z"),
    bucket("2026-12-08T11:00:00Z", { jobs: 8, succeeded: 5, failed: 1, cancelled: 2, wait_p50_ms: 2000, wait_p90_ms: 30_000, run_p50_ms: 240_000, run_p90_ms: 540_000 }),
  ],
  ...over,
});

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

describe("the overview's figures", () => {
  it("says a bucket's start with its day and date whatever the window, in the browser's time", () => {
    const at = new Date(2026, 11, 8, 9, 5);
    expect(bucketWords(at.toISOString(), "24h")).toBe("Tue Dec 8 09:05");
    expect(bucketWords(at.toISOString(), "7d")).toBe("Tue Dec 8 09:05");
    expect(bucketWords(at.toISOString(), "30d")).toBe("Tue Dec 8 09:05");
    expect(stretchWords(at.toISOString(), 3_600_000, "24h")).toBe("Tue Dec 8 09:05 – 10:05");
    expect(stretchWords(new Date(2026, 11, 8, 21, 0).toISOString(), 6 * 3_600_000, "7d")).toBe("Tue Dec 8 21:00 – Wed Dec 9 03:00");
    expect(bucketWords("not a time", "24h")).toBe("not a time");
  });

  it("says the failed share of the jobs GitHub finished, and none where it finished none", () => {
    expect(failedShare(bucket("", { succeeded: 6, failed: 2, cancelled: 2, other: 50 }))).toBe(20);
    expect(failedShare(bucket("", { other: 3 }))).toBeNull();
  });

  it("draws a figure as a step a bucket, broken where a bucket has none", () => {
    expect(linePath([10, null, 20], 20)).toBe("M0,60L240,60M480,0L720,0");
    expect(linePath([], 20)).toBe("");
    expect(linePath([1], 0)).toBe("");
  });
});

describe("the overview", () => {
  it("says the window's four figures and the latest stretch's, and draws each bucket's results", async () => {
    await render(
      <View>
        <TrendsView trends={aTrends()} chosen={null} onChoose={() => {}} />
      </View>,
    );
    expect(screen.getByText("12")).toBeTruthy();
    expect(screen.getByText("17%")).toBeTruthy();
    expect(screen.getByText("30s")).toBeTruthy();
    expect(screen.getByText("p50 2s")).toBeTruthy();
    expect(screen.getByText("9m00s")).toBeTruthy();
    // THE LATEST STRETCH IS SAID UNTIL ANOTHER IS CHOSEN.
    expect(screen.getByText(/^\w{3} \w{3} \d+ \d\d:\d\d – (\w{3} \w{3} \d+ )?\d\d:\d\d · 8 jobs · 1 failed · wait p50 2s p90 30s · run p50 4m00s p90 9m00s$/)).toBeTruthy();
    const drawn = parts();
    expect(drawn.has("succeeded-0")).toBe(true);
    expect(drawn.has("failed-0")).toBe(true);
    expect(drawn.has("cancelled-0")).toBe(false);
    expect(drawn.has("cancelled-2")).toBe(true);
    expect([...drawn.keys()].filter((k) => k.endsWith("-1") && !k.startsWith("hit"))).toEqual([]);
    // THE HIT AREAS LAST, over the bars, so they take the pointer.
    const keys = [...drawn.keys()];
    expect(keys.indexOf("hit-0")).toBeGreaterThan(keys.indexOf("cancelled-2"));
    expect(screen.getByRole("button", { name: "Later stretch" }).props.accessibilityState?.disabled).toBe(true);
  });

  it("says a pinned stretch, steps through them from the keyboard, and ignores pointing while one is pinned", async () => {
    const chosen: (Choice | null)[] = [];
    await render(
      <View>
        <TrendsView trends={aTrends()} chosen={{ at: 0, pinned: true }} onChoose={(c) => chosen.push(c)} />
      </View>,
    );
    expect(screen.getByText(/ · 4 jobs · 1 failed · wait p50 1s p90 4s/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Earlier stretch" }).props.accessibilityState?.disabled).toBe(true);
    await fireEvent.press(screen.getByRole("button", { name: "Later stretch" }));
    expect(chosen).toEqual([{ at: 1, pinned: true }]);

    (parts().get("hit-2")!.onMouseEnter as () => void)();
    (parts().get("hit-1")!.onClick as () => void)();
    expect(chosen).toEqual([
      { at: 1, pinned: true },
      { at: 1, pinned: true },
    ]);
  });

  it("says a stretch while it is pointed at, and the newest again once the pointer leaves", async () => {
    const chosen: (Choice | null)[] = [];
    await render(
      <View>
        <TrendsView trends={aTrends()} chosen={{ at: 0, pinned: false }} onChoose={(c) => chosen.push(c)} />
      </View>,
    );
    (parts().get("hit-2")!.onMouseEnter as () => void)();
    expect(chosen).toEqual([{ at: 2, pinned: false }]);

    const svgs: Record<string, unknown>[] = [];
    const walk = (n: unknown) => {
      if (!n || typeof n !== "object") return;
      if (Array.isArray(n)) return n.forEach(walk);
      const node = n as { type: string; props: Record<string, unknown>; children: unknown };
      if (node.type === "svg") svgs.push(node.props);
      walk(node.children);
    };
    walk(screen.toJSON());
    expect(svgs).toHaveLength(3);
    (svgs[0]!.onMouseLeave as () => void)();
    expect(chosen).toEqual([{ at: 2, pinned: false }, null]);
  });

  it("says a window over more jobs than one read takes as at least, its count and its failures alike", async () => {
    await render(
      <View>
        <TrendsView trends={aTrends({ partial: true })} chosen={null} onChoose={() => {}} />
      </View>,
    );
    expect(screen.getByText("at least")).toBeTruthy();
    expect(screen.getByText("at least · 17%")).toBeTruthy();
  });

  it("says a window with no job as none, and draws nothing", async () => {
    await render(
      <View>
        <TrendsView trends={aTrends({ total: bucket("2026-12-07T12:00:00Z"), buckets: [bucket("2026-12-08T11:00:00Z")] })} chosen={null} onChoose={() => {}} />
      </View>,
    );
    expect(screen.getByText("No jobs you may see started in the last 24h.")).toBeTruthy();
    expect(parts().size).toBe(0);
  });

  it("keeps its figures shown when a read fails, says they are not live, and reads again", async () => {
    jest.useFakeTimers();
    try {
      let fail = false;
      const fetchImpl = (async () =>
        fail
          ? new Response(JSON.stringify({ error: { code: "unavailable", message: "the jobs could not be read; try again" } }), {
              status: 503,
              headers: { "Content-Type": "application/json" },
            })
          : new Response(JSON.stringify(aTrends()), { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
      await render(<OverviewScreen api={newApi("https://billet.example.com", fetchImpl)} ask={(c) => answer(c)} />);
      await screen.findByText("12");

      fail = true;
      await act(async () => {
        jest.advanceTimersByTime(60_000);
      });
      await screen.findByText("Not live");
      expect(screen.getByText("12")).toBeTruthy();

      fail = false;
      await act(async () => {
        jest.advanceTimersByTime(60_000);
      });
      await act(async () => {});
      expect(screen.queryByText("Not live")).toBeNull();
    } finally {
      jest.useRealTimers();
    }
  });

  it("lets go of a stretch pointed at when the window changes", async () => {
    const fetchImpl = (async () => new Response(JSON.stringify(aTrends()), { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    await render(<OverviewScreen api={newApi("https://billet.example.com", fetchImpl)} ask={(c) => answer(c)} />);
    await screen.findByText("12");
    await act(async () => {
      (parts().get("hit-0")!.onClick as () => void)();
    });
    expect(screen.getByText(/ · 4 jobs · /)).toBeTruthy();

    await fireEvent.press(screen.getByRole("button", { name: "24h" }));
    await screen.findByText("12");
    expect(screen.getByText(/ · 8 jobs · /)).toBeTruthy();
  });

  it("asks for the chosen window, and reads it again once a minute while it is shown", async () => {
    jest.useFakeTimers();
    try {
      const asked: string[] = [];
      const energyAsked: string[] = [];
      const fetchImpl = (async (req: Request) => {
        const u = new URL(req.url);
        if (u.pathname === "/api/v1/jobs/energy") {
          energyAsked.push(u.search);
          const energy = { window: "7d", since: "", until: "", bucket_ms: 0, partial: false, buckets: [], tiers: [], workflows: [], repositories: [], nodes: [],
            total: { name: "", jobs: 12, unmeasured: 0, sources: [{ source: "rapl", jobs: 12, active_uj: 7.2e12, idle_uj: 0, p50_uj: 0, p90_uj: 0 }] } };
          return new Response(JSON.stringify(energy), { status: 200, headers: { "Content-Type": "application/json" } });
        }
        asked.push(u.search);

        return new Response(JSON.stringify(aTrends()), { status: 200, headers: { "Content-Type": "application/json" } });
      }) as unknown as typeof fetch;
      await render(<OverviewScreen api={newApi("https://billet.example.com", fetchImpl)} ask={(c) => answer(c)} />);
      await screen.findByText("12");
      expect(asked).toEqual(["?window=7d"]);
      // THE FLEET'S ENERGY, read beside the trends for the same window and said on a tile of its own.
      expect(await screen.findByText("2.0 kWh")).toBeTruthy();
      expect(energyAsked).toEqual(["?window=7d"]);

      await fireEvent.press(screen.getByRole("button", { name: "24h" }));
      await screen.findByText("12");
      expect(asked).toEqual(["?window=7d", "?window=24h"]);

      await act(async () => {
        jest.advanceTimersByTime(60_000 - 1);
      });
      expect(asked).toHaveLength(2);
      await act(async () => {
        jest.advanceTimersByTime(1);
      });
      expect(asked).toEqual(["?window=7d", "?window=24h", "?window=24h"]);
    } finally {
      jest.useRealTimers();
    }
  });
});

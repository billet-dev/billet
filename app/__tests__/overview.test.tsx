import { act, fireEvent, render, screen } from "@testing-library/react-native";
import { View } from "react-native";

import { answer, newApi } from "../src/api/client";
import { bucketWords, failedShare, linePath, OverviewScreen, overviewPeriod, TrendsView, type Bucket, type Trends } from "../src/screens/overview";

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
  it("says a bucket's start as its window's length says it, in the browser's time", () => {
    const at = new Date(2026, 11, 8, 9, 5);
    expect(bucketWords(at.toISOString(), "24h")).toBe("09:05");
    expect(bucketWords(at.toISOString(), "7d")).toBe("Tue 09:05");
    expect(bucketWords(at.toISOString(), "30d")).toBe("Dec 8");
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
    expect(screen.getByText("20%")).toBeTruthy();
    expect(screen.getByText("30s")).toBeTruthy();
    expect(screen.getByText("p50 2s")).toBeTruthy();
    expect(screen.getByText("9m00s")).toBeTruthy();
    // THE LATEST STRETCH IS SAID UNTIL ANOTHER IS CHOSEN.
    expect(screen.getByText(/^\d\d:\d\d  ·  8 jobs  ·  1 failed  ·  wait p50 2s p90 30s  ·  run p50 4m00s p90 9m00s$/)).toBeTruthy();
    const drawn = parts();
    expect(drawn.has("succeeded-0")).toBe(true);
    expect(drawn.has("failed-0")).toBe(true);
    expect(drawn.has("cancelled-0")).toBe(false);
    expect(drawn.has("cancelled-2")).toBe(true);
    expect([...drawn.keys()].filter((k) => k.endsWith("-1") && !k.startsWith("hit"))).toEqual([]);
  });

  it("says the stretch pointed at, and steps through them from the keyboard", async () => {
    const chosen: (number | null)[] = [];
    await render(
      <View>
        <TrendsView trends={aTrends()} chosen={0} onChoose={(i) => chosen.push(i)} />
      </View>,
    );
    expect(screen.getByText(/  ·  4 jobs  ·  1 failed  ·  wait p50 1s p90 4s/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Earlier stretch" }).props.accessibilityState?.disabled).toBe(true);
    await fireEvent.press(screen.getByRole("button", { name: "Later stretch" }));
    expect(chosen).toEqual([1]);

    (parts().get("hit-2")!.onMouseEnter as () => void)();
    (parts().get("hit-1")!.onClick as () => void)();
    expect(chosen).toEqual([1, 2, 1]);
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

  it("asks for the chosen window, and reads it again once a minute while it is shown", async () => {
    jest.useFakeTimers();
    try {
      const asked: string[] = [];
      const fetchImpl = (async (req: Request) => {
        asked.push(new URL(req.url).search);

        return new Response(JSON.stringify(aTrends()), { status: 200, headers: { "Content-Type": "application/json" } });
      }) as unknown as typeof fetch;
      await render(<OverviewScreen api={newApi("https://billet.example.com", fetchImpl)} ask={(c) => answer(c)} />);
      await screen.findByText("12");
      expect(asked).toEqual(["?window=7d"]);

      await fireEvent.press(screen.getByRole("button", { name: "24h" }));
      await screen.findByText("12");
      expect(asked).toEqual(["?window=7d", "?window=24h"]);

      await act(async () => {
        jest.advanceTimersByTime(overviewPeriod - 1);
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

import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { customSpan, localTime, presetSpan, twice, type Clock } from "../src/jobs/range";
import { countsPeriod, livePeriod } from "../src/screens/jobs";
import { filterChips, JobsScreen, statusFilterOf, type Counts, type Filters } from "../src/screens/jobs";
import { dotLeft, dotsOf, figureOf } from "../src/screens/jobschart";
import { aJob } from "./fixtures";

const now = new Date("2026-12-07T12:00:00Z");
const lease = (n: number) => String(n).padStart(32, "0");

const someCounts: Counts = {
  window: "7d",
  since: "2026-11-30T12:00:00Z",
  until: "2026-12-07T12:00:00Z",
  partial: false,
  jobs: 5,
  states: [
    { state: "finished", result: "failed", jobs: 2 },
    { state: "finished", result: "succeeded", jobs: 2 },
    { state: "running", result: "", jobs: 1 },
  ],
};

// aControlPlane answers the list with body and the counts with counts, keeping every list and
// counts request it was asked.
function aControlPlane(body: unknown, counts: Counts = someCounts) {
  const lists: URL[] = [];
  const counted: URL[] = [];
  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    (url.pathname === "/api/v1/jobs/counts" ? counted : lists).push(url);

    return new Response(JSON.stringify(url.pathname === "/api/v1/jobs/counts" ? counts : body), { status: 200, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return { api: newApi("https://billet.example.com", fetchImpl), lists, counted };
}

const oneJob = { jobs: [aJob({ lease: lease(1), job_name: "build", queued_at: "2026-12-07T06:00:00Z" })], next_cursor: "" };

describe("a list's window", () => {
  it("is a preset ending now, to the second", () => {
    expect(presetSpan("1h", new Date("2026-12-07T12:00:00.750Z"))).toEqual({ since: "2026-12-07T11:00:00Z", until: "2026-12-07T12:00:00Z" });
    expect(presetSpan("6h", now)).toEqual({ since: "2026-12-07T06:00:00Z", until: "2026-12-07T12:00:00Z" });
    expect(presetSpan("custom", now)).toBeNull();
  });

  it("reads a day or a day and a time in the person's own zone, and refuses one that does not exist", () => {
    expect(localTime("2026-12-10")?.getTime()).toBe(new Date(2026, 11, 10).getTime());
    expect(localTime("2026-12-10 09:30")?.getTime()).toBe(new Date(2026, 11, 10, 9, 30).getTime());
    expect(localTime("2026-12-10T09:30")?.getTime()).toBe(new Date(2026, 11, 10, 9, 30).getTime());
    for (const bad of ["2026-02-31", "2026-12-10 25:00", "2026-12-10 09:60", "yesterday", "12/10/2026", ""]) {
      expect(localTime(bad)).toBeNull();
    }
  });

  it("knows a wall-clock time that happens twice as the clocks go back", () => {
    // LOS ANGELES' WALL CLOCK, as Intl reads it, since a test cannot move the process's zone.
    const parts = new Intl.DateTimeFormat("en-US", { timeZone: "America/Los_Angeles", day: "numeric", hour: "numeric", minute: "numeric", hourCycle: "h23" });
    const la: Clock = (d) => {
      const p = Object.fromEntries(parts.formatToParts(d).map((x) => [x.type, Number(x.value)]));

      return [p.day!, p.hour!, p.minute!];
    };
    // 01:30 ON 1 NOVEMBER 2026 is 08:30Z (daylight) and again 09:30Z (standard); 00:30 and 02:30 once.
    expect(twice(new Date("2026-11-01T08:30:00Z"), la)).toBe(true);
    expect(twice(new Date("2026-11-01T07:30:00Z"), la)).toBe(false);
    expect(twice(new Date("2026-11-01T10:30:00Z"), la)).toBe(false);
    // A DAY WITH NO CLOCK CHANGE is answered, and one read on Los Angeles' clock at the instant it
    // repeats is refused.
    expect(typeof customSpan("2026-11-02 01:30", "2026-11-03")).toBe("object");
    const typed = (d: Date) => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")} ${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
    expect(customSpan(typed(new Date("2026-11-01T08:30:00Z")), "2026-11-03", la)).toMatch(/^That time happens twice/);
    expect(customSpan("2026-10-30", typed(new Date("2026-11-01T08:30:00Z")), la)).toMatch(/^That time happens twice/);
  });

  it("knows a time that repeats after a rollback of two hours", () => {
    const t0 = Date.UTC(2026, 2, 29, 1, 30);
    // A ZONE WHOSE CLOCK READS 01:30 AT t0 AND AGAIN TWO HOURS LATER, and nowhere between.
    const troll: Clock = (d) => (d.getTime() === t0 || d.getTime() === t0 + 7_200_000 ? [29, 1, 30] : [0, 0, d.getTime() / 60_000]);
    expect(twice(new Date(t0), troll)).toBe(true);
  });

  it("is a custom range only where its end is after its start", () => {
    expect(typeof customSpan("2026-12-10", "2026-12-11")).toBe("object");
    expect(customSpan("2026-12-11", "2026-12-10")).toBe("A range's end must be after its start.");
    expect(customSpan("2026-12-10", "2026-12-10")).toBe("A range's end must be after its start.");
    expect(customSpan("soon", "2026-12-10")).toMatch(/^A range is a day/);
  });
});

describe("a list's status filter", () => {
  it("is the one state and result a count's kind names, and none for a kind of several", () => {
    expect(statusFilterOf(someCounts, "failed")).toEqual({ state: "finished", result: "failed" });
    expect(statusFilterOf(someCounts, "running")).toEqual({ state: "running", result: "" });
    const several: Counts = { ...someCounts, states: [{ state: "finished", result: "skipped", jobs: 1 }, { state: "finished", result: "neutral", jobs: 1 }] };
    expect(statusFilterOf(several, "unknown")).toBeNull();
    expect(statusFilterOf(someCounts, "waiting")).toBeNull();
    // A RESULT KEPT VERBATIM THAT THE LIST CANNOT BE ASKED FOR offers no filter.
    const padded: Counts = { ...someCounts, states: [{ state: "finished", result: " succeeded ", jobs: 1 }] };
    expect(statusFilterOf(padded, "unknown")).toBeNull();
    // A RESULT WITH A VALID WORD BEFORE A NUL is that whole result, never its prefix.
    const cut: Counts = { ...someCounts, states: [{ state: "finished", result: "skipped\u0000x", jobs: 1 }] };
    expect(statusFilterOf(cut, "unknown")).toBeNull();
  });

  it("says each active filter on a chip, with what clears it", () => {
    const f: Filters = { repository: "acme/web", workflow: "acme/web/.github/workflows/ci.yml@refs/heads/main", tier: "", range: "7d", from: "", to: "", state: "finished", result: "failed" };
    expect(filterChips(f).map((c) => [c.words, c.clear])).toEqual([
      ["repository acme/web", { repository: "" }],
      ["workflow .github/workflows/ci.yml", { workflow: "" }],
      ["status failed", { state: "", result: "" }],
    ]);
  });
});

describe("the jobs chart", () => {
  it("draws each job with its figure where it was assigned, and counts the rest", () => {
    const jobs = [
      aJob({ lease: lease(1), queued_at: "2026-12-07T06:00:00Z", run_ms: 100 }),
      aJob({ lease: lease(2), queued_at: "2026-12-07T09:00:00Z", run_ms: 400 }),
      aJob({ lease: lease(3), queued_at: "2026-12-07T10:00:00Z", run_ms: null }),
      aJob({ lease: lease(4), queued_at: "2026-12-07T01:00:00Z", run_ms: 50 }),
    ];
    // AT UNTIL IS OUTSIDE, as the API's window ends before it.
    jobs.push(aJob({ lease: lease(5), queued_at: "2026-12-07T12:00:00Z", run_ms: 10 }));
    const { dots, top, missing, outside } = dotsOf(jobs, "run", "2026-12-07T06:00:00Z", "2026-12-07T12:00:00Z");
    expect(top).toBe(400);
    expect([missing, outside]).toEqual([1, 2]);
    expect(dots.map((d) => [d.job.lease, d.x, d.y])).toEqual([
      [lease(1), 0, 0.25],
      [lease(2), 0.5, 1],
    ]);
  });

  it("holds a dot moved aside inside the plot, and draws it at its share before the plot is measured", () => {
    const dot = (x: number, stacked: number) => ({ job: aJob(), x, y: 0, value: 1, stacked });
    expect(dotLeft(dot(0.5, 0), 320)).toBe(160);
    expect(dotLeft(dot(0.5, 2), 320)).toBe(178);
    expect(dotLeft(dot(0.99, 1), 320)).toBe(316);
    expect(dotLeft(dot(0, 0), 320)).toBe(4);
    expect(dotLeft(dot(0.25, 3), 0)).toBe("25%");
  });

  it("moves aside each dot drawn at a spot another holds, so every one can be pressed", () => {
    const at = { queued_at: "2026-12-07T09:00:00Z", run_ms: 400 };
    const { dots } = dotsOf([aJob({ lease: lease(1), ...at }), aJob({ lease: lease(2), ...at }), aJob({ lease: lease(3), queued_at: "2026-12-07T07:00:00Z", run_ms: 400 })], "run", "2026-12-07T06:00:00Z", "2026-12-07T12:00:00Z");
    expect(dots.map((d) => d.stacked)).toEqual([0, 1, 0]);
  });

  it("takes a wait below zero as none, and a figure its host did not measure as none", () => {
    expect(figureOf(aJob({ wait_ms: -300 }), "wait")).toBe(0);
    const usage = { cpu_user_us: 2_000_000, cpu_system_us: 1_000_000, memory_peak_bytes: 1 << 20, unmeasured: ["memory"], window_ms: 1000 } as unknown as NonNullable<ReturnType<typeof aJob>["usage"]>;
    expect(figureOf(aJob({ usage }), "cpu")).toBe(3000);
    expect(figureOf(aJob({ usage }), "memory")).toBeNull();
    expect(figureOf(aJob({ usage: null }), "cpu")).toBeNull();
  });
});

describe("the jobs list's window and filters", () => {
  it("reads the last hour with its counts, and a custom range once with no counts", async () => {
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("5 jobs");
    await fireEvent.press(screen.getByRole("button", { name: "1h" }));
    await screen.findByText("5 jobs");
    const last = cp.lists[cp.lists.length - 1]!;
    expect(last.searchParams.get("since")).toBe("2026-12-07T11:00:00Z");
    expect(last.searchParams.get("until")).toBe("2026-12-07T12:00:00Z");
    expect(cp.counted[cp.counted.length - 1]!.searchParams.get("window")).toBe("1h");

    const counts = cp.counted.length;
    await fireEvent.press(screen.getByRole("button", { name: "Custom" }));
    await fireEvent.changeText(screen.getByLabelText("From"), "2026-12-01");
    await fireEvent.changeText(screen.getByLabelText("To"), "2026-12-01 12:00");
    await fireEvent(screen.getByLabelText("To"), "submitEditing");
    await screen.findByText(/not for a range of your own/);
    const custom = cp.lists[cp.lists.length - 1]!;
    expect(custom.searchParams.get("since")).toBe(new Date(2026, 11, 1).toISOString().replace(".000Z", "Z"));
    expect(custom.searchParams.get("until")).toBe(new Date(2026, 11, 1, 12).toISOString().replace(".000Z", "Z"));
    expect(cp.counted.length).toBe(counts);
    expect(screen.queryByText("Live")).toBeNull();
  });

  it("says a custom range that is none, and asks nothing for it", async () => {
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("5 jobs");
    const asked = cp.lists.length;
    await fireEvent.press(screen.getByRole("button", { name: "Custom" }));
    await fireEvent.changeText(screen.getByLabelText("From"), "2026-12-02");
    await fireEvent.changeText(screen.getByLabelText("To"), "2026-12-01");
    await fireEvent(screen.getByLabelText("To"), "submitEditing");
    expect(await screen.findByText("A range's end must be after its start.")).toBeTruthy();
    expect(cp.lists.length).toBe(asked);
  });

  it("narrows the list to a status pressed, says it on a chip, and lets it go from the chip", async () => {
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("5 jobs");
    await fireEvent.press(screen.getByRole("button", { name: "Show only the jobs failed" }));
    await screen.findByText("status failed  ×");
    let last = cp.lists[cp.lists.length - 1]!;
    expect([last.searchParams.get("state"), last.searchParams.get("result")]).toEqual(["finished", "failed"]);

    await fireEvent.press(screen.getByRole("button", { name: "Stop filtering by status failed" }));
    last = cp.lists[cp.lists.length - 1]!;
    expect(last.searchParams.has("state")).toBe(false);
    expect(screen.queryByText("status failed  ×")).toBeNull();

    // THE COUNT PRESSED AGAIN LETS IT GO, as its chip does.
    await fireEvent.press(screen.getByRole("button", { name: "Show only the jobs running" }));
    await screen.findByText("status running  ×");
    await fireEvent.press(screen.getByRole("button", { name: "Stop showing only the jobs running" }));
    expect(cp.lists[cp.lists.length - 1]!.searchParams.has("state")).toBe(false);
    expect(screen.queryByText("status running  ×")).toBeNull();
  });

  it("draws the loaded jobs on the chart, each its job's link", async () => {
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("5 jobs");
    expect(screen.getByLabelText(/^build, succeeded, assigned .+: 5m 0s$/).props.href).toBe(`/jobs/${lease(1)}`);
    await fireEvent.press(screen.getByRole("button", { name: "Wait" }));
    expect(screen.getByLabelText(/^build, succeeded, assigned .+: 2s$/)).toBeTruthy();
  });

  it("narrows by a chip or a count from what is shown, whatever a range being typed says, and reads no counts for it", async () => {
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("5 jobs");
    await fireEvent.press(screen.getByRole("button", { name: "Show only the jobs failed" }));
    await screen.findByText("status failed  ×");
    expect(cp.counted).toHaveLength(1);
    await fireEvent.press(screen.getByRole("button", { name: "Custom" }));
    expect(screen.getByText("Showing the last 7d until the range is entered.")).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "Stop filtering by status failed" }));
    const last = cp.lists[cp.lists.length - 1]!;
    expect(last.searchParams.has("state")).toBe(false);
    expect(last.searchParams.get("since")).toBe("2026-11-30T12:00:00Z");
    expect(screen.queryByText("status failed  ×")).toBeNull();
    expect(cp.counted).toHaveLength(1);
  });

  it("never reads a custom range again, and reads More over it with its cursor alone", async () => {
    jest.useFakeTimers();
    try {
      const cp = aControlPlane({ ...oneJob, next_cursor: "c1" });
      await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
      await screen.findByText("5 jobs");
      await fireEvent.press(screen.getByRole("button", { name: "Custom" }));
      await fireEvent.changeText(screen.getByLabelText("From"), "2026-12-01");
      await fireEvent.changeText(screen.getByLabelText("To"), "2026-12-02");
      await fireEvent(screen.getByLabelText("To"), "submitEditing");
      await screen.findByText(/not for a range of your own/);
      const [lists, counts] = [cp.lists.length, cp.counted.length];
      const custom = cp.lists[lists - 1]!;
      await act(async () => {
        jest.advanceTimersByTime(livePeriod + countsPeriod);
      });
      expect([cp.lists.length, cp.counted.length]).toEqual([lists, counts]);

      await fireEvent.press(screen.getByRole("button", { name: "More" }));
      const more = cp.lists[cp.lists.length - 1]!;
      expect(cp.lists.length).toBe(lists + 1);
      expect(more.searchParams.get("cursor")).toBe("c1");
      expect([more.searchParams.get("since"), more.searchParams.get("until")]).toEqual([custom.searchParams.get("since"), custom.searchParams.get("until")]);
    } finally {
      jest.useRealTimers();
    }
  });

  it("narrows over the window it shows, while a range is being typed, never one moved on to now", async () => {
    let t = now;
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => t} />);
    await screen.findByText("5 jobs");
    await fireEvent.press(screen.getByRole("button", { name: "Custom" }));
    t = new Date(now.getTime() + 10 * 60_000);
    await fireEvent.press(screen.getByRole("button", { name: "Show only the jobs failed" }));
    await screen.findByText("status failed  ×");
    const last = cp.lists[cp.lists.length - 1]!;
    expect([last.searchParams.get("state"), last.searchParams.get("since"), last.searchParams.get("until")]).toEqual(["finished", "2026-11-30T12:00:00Z", "2026-12-07T12:00:00Z"]);
    expect(screen.getByText("Showing the last 7d until the range is entered.")).toBeTruthy();
  });

  it("keeps a typed range's refusal, and says the range still shown, when a chip is let go", async () => {
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("5 jobs");
    // A STATUS FIRST, since a range of one's own has no counts to press.
    await fireEvent.press(screen.getByRole("button", { name: "Show only the jobs failed" }));
    await screen.findByText("status failed  ×");
    await fireEvent.press(screen.getByRole("button", { name: "Custom" }));
    await fireEvent.changeText(screen.getByLabelText("From"), "2026-12-01");
    await fireEvent.changeText(screen.getByLabelText("To"), "2026-12-02");
    await fireEvent(screen.getByLabelText("To"), "submitEditing");
    await screen.findByText(/not for a range of your own/);
    await fireEvent.changeText(screen.getByLabelText("To"), "2026-11-30");
    await fireEvent(screen.getByLabelText("To"), "submitEditing");
    expect(await screen.findByText("A range's end must be after its start.")).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "Stop filtering by status failed" }));
    expect(screen.getByText("A range's end must be after its start.")).toBeTruthy();
    expect(screen.getByText("Showing your range, 2026-12-01 to 2026-12-02 until the range is entered.")).toBeTruthy();
  });

  it("says a chart with every job outside its window as that, not as figures missing", async () => {
    const cp = aControlPlane({ jobs: [aJob({ lease: lease(1), job_name: "build", queued_at: "2026-10-01T00:00:00Z" })], next_cursor: "" });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    expect(await screen.findByText("No job loaded falls in the window drawn.")).toBeTruthy();
  });

  it("draws a dot inside the plot once the plot is measured", async () => {
    const cp = aControlPlane(oneJob);
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("5 jobs");
    await fireEvent(screen.getByTestId("chart"), "layout", { nativeEvent: { layout: { width: 320, height: 140, x: 0, y: 0 } } });
    // ASSIGNED 162 HOURS INTO THE WEEK DRAWN.
    expect(screen.getByLabelText(/^build, succeeded, assigned /).props.style.left).toBeCloseTo((162 / 168) * 320, 6);
  });
});

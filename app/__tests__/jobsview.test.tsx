import { act, fireEvent, render, screen } from "@testing-library/react-native";
import { View } from "react-native";

import { answer, newApi } from "../src/api/client";
import { countsByKind, JobsScreen, runsOf, runWords, shortSha, windowWords } from "../src/screens/jobs";
import { figure, spanTop, WaitRunBar, waitRunWords } from "../src/ui/charts";
import { aJob } from "./fixtures";

const now = new Date("2026-12-07T12:00:00Z");

const noCounts = { window: "7d", since: "", until: "", partial: false, jobs: 0, states: [] };

type Answer = { status: number; body: unknown };

// aControlPlane answers the list with body, and the counts beside it with counts (none by
// default; given several, each in turn, the last again), saying in counted each counts request.
function aControlPlane(body: unknown, counts: Answer | Answer[] = { status: 200, body: noCounts }, counted: URL[] = []) {
  const answers = Array.isArray(counts) ? counts : [counts];
  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    if (url.pathname === "/api/v1/jobs/counts") {
      counted.push(url);
      const a = answers[Math.min(counted.length, answers.length) - 1]!;

      return new Response(JSON.stringify(a.body), { status: a.status, headers: { "Content-Type": "application/json" } });
    }

    return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return newApi("https://billet.example.com", fetchImpl);
}

const lease = (n: number) => String(n).padStart(32, "0");

describe("the jobs list's runs", () => {
  it("groups the loaded jobs by the run attempt they ran in, where each run's newest job is", () => {
    const jobs = [
      aJob({ lease: lease(1), run_id: 7, run_attempt: 1, job_name: "a" }),
      aJob({ lease: lease(2), run_id: 8, run_attempt: 1, job_name: "b" }),
      aJob({ lease: lease(3), run_id: 7, run_attempt: 1, job_name: "c" }),
      aJob({ lease: lease(4), run_id: 7, run_attempt: 2, job_name: "d" }),
      aJob({ lease: lease(5), run_id: 7, run_attempt: 1, job_name: "e", repository: "ACME/Web" }),
      aJob({ lease: lease(6), run_id: 7, run_attempt: 1, job_name: "f", repository: "acme/api" }),
    ];
    const runs = runsOf(jobs);
    expect(runs.map((r) => r.jobs.map((j) => j.job_name).join(""))).toEqual(["ace", "b", "d", "f"]);
  });

  it("keeps jobs whose attempt is not recorded apart from a recorded attempt, and says so", () => {
    const runs = runsOf([
      aJob({ lease: lease(1), run_id: 7, run_attempt: 1, job_name: "a" }),
      aJob({ lease: lease(2), run_id: 7, run_attempt: 0, job_name: "b" }),
    ]);
    expect(runs.map((r) => r.attempt)).toEqual([1, 0]);
    expect(runWords(7, 1)).toBe("Run 7, attempt 1");
    expect(runWords(7, 0)).toBe("Run 7, attempts not recorded yet");
  });

  it("never groups two jobs no run is known for: a run of 0 says nothing they share", () => {
    const runs = runsOf([aJob({ lease: lease(1), run_id: 0 }), aJob({ lease: lease(2), run_id: 0 })]);
    expect(runs.map((r) => r.jobs.length)).toEqual([1, 1]);
    expect(runs.every((r) => r.run === 0)).toBe(true);
  });
});

describe("a job's wait and run, drawn", () => {
  it("draws a figure the API gave, and a null or a negative one as nothing", () => {
    expect(figure(5000)).toBe(5000);
    expect(figure(null)).toBe(0);
    expect(figure(undefined)).toBe(0);
    expect(figure(-1000)).toBe(0);
    expect(spanTop([{ wait: 1000, run: 4000 }, { wait: -5000, run: null }, { wait: 2000, run: 1000 }])).toBe(5000);
    // A job whose bar is not drawn sets nothing of the scale.
    expect(spanTop([{ wait: null, run: 600000 }, { wait: 1000, run: 4000 }])).toBe(5000);
    expect(spanTop([{ wait: undefined, run: 600000 }])).toBe(0);
    expect(shortSha("4f2a91c0d1e2")).toBe("4f2a91c");
    expect(shortSha(undefined)).toBe("");
  });

  // parts is each drawn segment of a bar: its name, where it starts, how wide and its fill.
  async function parts(el: React.ReactElement) {
    await render(<View testID="bar">{el}</View>);
    const out: { part: string; x: number; width: number; fill: string }[] = [];
    const walk = (n: unknown) => {
      if (!n || typeof n !== "object") return;
      if (Array.isArray(n)) return n.forEach(walk);
      const node = n as { type: string; props: Record<string, unknown>; children: unknown };
      if (node.type === "rect" && node.props["data-part"]) {
        out.push({
          part: String(node.props["data-part"]),
          x: Number(node.props.x),
          width: Number(node.props.width),
          fill: String((node.props.style as { fill: string }).fill),
        });
      }
      walk(node.children);
    };
    walk(screen.toJSON());

    return out;
  }

  it("draws a wait and then a run on the shared scale, the run in its job's colour", async () => {
    expect(await parts(<WaitRunBar wait={1000} run={3000} top={4000} tone="var(--b-bad)" />)).toEqual([
      { part: "wait", x: 0, width: 25, fill: "var(--b-warn)" },
      { part: "run", x: 25, width: 75, fill: "var(--b-bad)" },
    ]);
  });

  it("says what it draws when pointed at, over the whole bar, and to a screen reader", async () => {
    await render(<WaitRunBar wait={76_000} run={415_000} top={600_000} tone="var(--b-ok)" />);
    const says = "Waited 1m 16s for a machine, then ran 6m 55s";
    expect(screen.getByLabelText(says)).toBeTruthy();
    expect(screen.queryByText(says)).toBeNull();
    const svg = () => {
      const find = (n: unknown): { props: Record<string, () => void> } | null => {
        if (!n || typeof n !== "object") return null;
        if (Array.isArray(n)) return n.map(find).find((x) => x !== null) ?? null;
        const node = n as { type: string; props: Record<string, () => void>; children: unknown };
        return node.type === "svg" ? node : find(node.children);
      };
      const found = find(screen.toJSON());
      if (found === null) throw new Error("no svg drawn");
      return found;
    };
    await act(async () => svg().props.onMouseEnter!());
    expect(screen.getByText(says)).toBeTruthy();
    await act(async () => svg().props.onMouseLeave!());
    expect(screen.queryByText(says)).toBeNull();
    expect(waitRunWords(null, 4000)).toBe("Its wait was not recorded, then ran 4s");
    expect(waitRunWords(1000, null)).toBe("Waited 1s for a machine, then its run was not recorded");
  });

  it("never draws a run past the end of the bar", async () => {
    const drawn = await parts(<WaitRunBar wait={3000} run={3000} top={4000} tone="var(--b-ok)" />);
    expect(drawn.find((p) => p.part === "run")?.width).toBe(25);
  });

  it("draws a recorded wait of none as a run from the start", async () => {
    expect(await parts(<WaitRunBar wait={0} run={4000} top={4000} tone="var(--b-ok)" />)).toEqual([
      { part: "run", x: 0, width: 100, fill: "var(--b-ok)" },
    ]);
  });

  it("draws a wait a little below zero, where two clocks meet, as none, and the run from the start", async () => {
    expect(await parts(<WaitRunBar wait={-1000} run={4000} top={4000} tone="var(--b-ok)" />)).toEqual([
      { part: "run", x: 0, width: 100, fill: "var(--b-ok)" },
    ]);
  });

  it("draws nothing of a run not recorded", async () => {
    expect(await parts(<WaitRunBar wait={0} run={null} top={4000} tone="var(--b-ok)" />)).toEqual([]);
    expect(await parts(<WaitRunBar wait={1000} run={null} top={4000} tone="var(--b-ok)" />)).toEqual([
      { part: "wait", x: 0, width: 25, fill: "var(--b-warn)" },
    ]);
  });

  it("draws no bar where the wait is not recorded, since a run from the start would read as no wait", async () => {
    expect(await parts(<WaitRunBar wait={null} run={4000} top={4000} tone="var(--b-ok)" />)).toEqual([]);
    expect(await parts(<WaitRunBar wait={undefined} run={4000} top={4000} tone="var(--b-ok)" />)).toEqual([]);
  });

  it("names a run by GitHub's record found on any of its jobs, says its counts in words, and its absence plainly", async () => {
    const api = aControlPlane({
      jobs: [
        aJob({ lease: lease(1), job_name: "e2e", run_id: 9, run_attempt: 2, state: "finished", result: "failed" }),
        aJob({ lease: lease(2), job_name: "unit", run_id: 9, run_attempt: 2, head_branch: "main", head_sha: "a71be03ff" }),
        aJob({ lease: lease(3), job_name: "lint", run_id: 0, run_attempt: 0, state: "waiting", result: "" }),
        aJob({ lease: lease(4), job_name: "pack", run_id: 9, run_attempt: 0, state: "running", result: "" }),
      ],
      next_cursor: "",
    });
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("e2e");
    await fireEvent.press(screen.getByText("By run"));
    await act(async () => {});
    expect(screen.getByText(/· a71be03 · main$/)).toBeTruthy();
    expect(screen.getByText("1 failed")).toBeTruthy();
    expect(screen.getByText("1 succeeded")).toBeTruthy();
    expect(screen.getByText("1 waiting")).toBeTruthy();
    expect(screen.getByText("No run recorded")).toBeTruthy();
    expect(screen.getByText("scale 5m02s")).toBeTruthy();
    // Each run's link, by its attempt or none.
    const links = screen.getAllByRole("link").map((l) => [String(l.props.children), String(l.props.href)]);
    expect(links).toContainEqual(["Run 9, attempt 2", "https://github.com/acme/web/actions/runs/9/attempts/2"]);
    expect(links).toContainEqual(["Run 9, attempts not recorded yet", "https://github.com/acme/web/actions/runs/9"]);
    // A count is heard once, in its words, never again as its mark's label.
    expect(screen.queryAllByLabelText(/^\d+ /)).toHaveLength(0);
    expect(screen.queryByText(/Not yet started/)).toBeNull();
  });

  it("says no scale where no job's bar is drawn", async () => {
    const api = aControlPlane({
      jobs: [aJob({ lease: lease(1), job_name: "test", wait_ms: null, run_ms: 5000 })],
      next_cursor: "",
    });
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("test");
    expect(screen.queryByText(/^bars to/)).toBeNull();
  });

  it("keeps the list by run when the list is read again", async () => {
    const api = aControlPlane({
      jobs: [aJob({ lease: lease(1), job_name: "test", run_id: 42, run_attempt: 1 })],
      next_cursor: "",
    });
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("test");
    await fireEvent.press(screen.getByText("By run"));
    await act(async () => {});
    await fireEvent.changeText(screen.getByLabelText("Tier"), "small");
    await fireEvent(screen.getByLabelText("Tier"), "submitEditing");
    await screen.findByText("test");
    await act(async () => {});
    expect(screen.getByText("Run 42, attempt 1")).toBeTruthy();
  });

  it("shows each job's branch and commit, and offers the list by run", async () => {
    const api = aControlPlane({
      jobs: [
        aJob({ lease: lease(1), job_name: "test", run_id: 42, run_attempt: 1, head_branch: "fix/cart", head_sha: "9c01d7e55" }),
        aJob({ lease: lease(2), job_name: "lint", run_id: 42, run_attempt: 1, head_branch: "fix/cart", head_sha: "9c01d7e55" }),
      ],
      next_cursor: "",
    });
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("test");
    expect(screen.getAllByText(/9c01d7e · fix\/cart/)).toHaveLength(2);
    expect(screen.queryByText("Run 42, attempt 1")).toBeNull();
    await fireEvent.press(screen.getByText("By run"));
    await act(async () => {});
    expect(screen.getByText("Run 42, attempt 1")).toBeTruthy();
    // WHAT THE GROUPS ARE IS SAID BEHIND ITS HINT, shown only when asked for.
    expect(screen.queryByText(/Grouped from the jobs loaded here/)).toBeNull();
    await fireEvent.press(screen.getByRole("button", { name: "About the runs" }));
    expect(screen.getByText(/Grouped from the jobs loaded here/)).toBeTruthy();
  });
});

describe("the jobs' counts", () => {
  const someCounts = {
    window: "7d",
    since: "2026-11-30T12:00:00Z",
    until: "2026-12-07T12:00:00Z",
    partial: false,
    jobs: 12,
    states: [
      { state: "finished", result: "succeeded", jobs: 6 },
      { state: "waiting", result: "", jobs: 2 },
      { state: "finished", result: "failed", jobs: 2 },
      { state: "finished", result: "canceled", jobs: 1 },
      { state: "finished", result: "skipped", jobs: 1 },
    ],
  };

  it("sums the API's states by the list's marks, what needs a look first, a result it does not know never a success", () => {
    expect(countsByKind(someCounts)).toEqual([
      ["failed", 2],
      ["waiting", 2],
      ["ok", 6],
      ["cancelled", 1],
      ["unknown", 1],
    ]);
    expect(countsByKind({ ...someCounts, states: null })).toEqual([]);
    // THE ANSWER'S WINDOW NAMES THE SPAN, never the request's.
    expect(["24h", "7d", "30d"].map(windowWords)).toEqual(["in 24h", "in 7d", "in 30d"]);
  });

  it("are asked for the list's repository, tier and window, and said in words beside the list", async () => {
    const counted: URL[] = [];
    // THE ANSWER'S WINDOW, not the one asked for, names the span: a day is asked, thirty days answered.
    const aDay = { ...someCounts, window: "30d", jobs: 3, states: [{ state: "finished", result: "failed", jobs: 3 }] };
    const api = aControlPlane(
      { jobs: [aJob({ lease: lease(1), job_name: "test" })], next_cursor: "" },
      [
        { status: 200, body: someCounts },
        { status: 200, body: aDay },
      ],
      counted,
    );
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("12 jobs");
    expect(screen.getByText("in 7d")).toBeTruthy();
    expect(screen.getByText("2 failed")).toBeTruthy();
    expect(screen.getByText("6 succeeded")).toBeTruthy();
    expect(screen.getByText("1 with a result not known")).toBeTruthy();
    expect(screen.queryByText(/At least/)).toBeNull();
    expect(screen.queryByText(/every workflow/)).toBeNull();
    expect(counted.map((u) => u.search)).toEqual(["?window=7d"]);

    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/web");
    await fireEvent.changeText(screen.getByLabelText("Workflow"), "acme/web/.github/workflows/ci.yml");
    await fireEvent.changeText(screen.getByLabelText("Tier"), "large");
    // THE DAYS APPLY AT ONCE, with what was typed beside them.
    await fireEvent.press(screen.getByRole("button", { name: "24h" }));
    await screen.findByText("3 jobs");
    expect(screen.getByText("in 30d")).toBeTruthy();
    expect(screen.getByText("3 failed")).toBeTruthy();
    expect(screen.queryByText("6 succeeded")).toBeNull();
    expect(counted.map((u) => u.search)).toEqual(["?window=7d", "?window=24h&repository=acme%2Fweb&tier=large"]);
    expect(screen.getByText("all workflows")).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "About the counts" }));
    expect(screen.getByText(/The counts are of every workflow; the list below is narrowed to one\./)).toBeTruthy();
  });

  it("say a count over more than one read takes as at least what it says", async () => {
    const api = aControlPlane({ jobs: [], next_cursor: "" }, { status: 200, body: { ...someCounts, partial: true } });
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("At least 12 jobs");
    await fireEvent.press(screen.getByRole("button", { name: "About the counts" }));
    expect(screen.getByText(/each count is at least what it says/)).toBeTruthy();
  });

  it("that could not be read are said as could-not-tell, and the list is shown all the same", async () => {
    const api = aControlPlane(
      { jobs: [aJob({ lease: lease(1), job_name: "test" })], next_cursor: "" },
      { status: 503, body: { error: { code: "unavailable", message: "the jobs could not be read; try again" } } },
    );
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("test");
    expect(await screen.findByText("Could not tell")).toBeTruthy();
    expect(screen.getByText("the jobs could not be read; try again")).toBeTruthy();
    expect(screen.queryByText(/jobs assigned in/)).toBeNull();
  });
});

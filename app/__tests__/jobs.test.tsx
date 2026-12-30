import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { durationWords, runUrl, stateWord, windowOf, workflowOf } from "../src/jobs/words";
import { caseTime, JobScreen } from "../src/screens/jobscreen";
import { JobsScreen, livePeriod, pageSize } from "../src/screens/jobs";
import { aJob, aJobRecord } from "./fixtures";

const now = new Date("2026-12-07T12:00:00.250Z");

// A control plane that answers what a test stages for a path and its query, and says what it was
// asked, in order. The counts the list reads beside it are kept apart, in counted, and answered
// none unless a test stages them.
function aControlPlane() {
  const asked: URL[] = [];
  const counted: URL[] = [];
  const staged: { match: (u: URL) => boolean; status: number; body: unknown; held?: Promise<void> }[] = [
    { match: counts, status: 200, body: { window: "7d", since: "", until: "", partial: false, jobs: 0, states: [] } },
  ];

  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    (counts(url) ? counted : asked).push(url);
    const hit = [...staged].reverse().find((s) => s.match(url));
    const out = hit ?? { status: 404, body: { error: { code: "not_found", message: "nothing staged" } } };
    if (hit?.held) {
      await hit.held;
    }

    return new Response(JSON.stringify(out.body), { status: out.status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return {
    asked,
    counted,
    stage: (match: (u: URL) => boolean, status: number, body: unknown) => staged.push({ match, status, body }),
    // hold stages an answer that is sent only once its release is called.
    hold: (match: (u: URL) => boolean, status: number, body: unknown) => {
      let release = () => {};
      const held = new Promise<void>((r) => {
        release = r;
      });
      staged.push({ match, status, body, held });

      return () => release();
    },
    api: newApi("https://billet.example.com", fetchImpl),
  };
}

const list = (u: URL) => u.pathname === "/api/v1/jobs";
// counts is declared as a function so the control plane above may name it before this line runs.
function counts(u: URL) {
  return u.pathname === "/api/v1/jobs/counts";
}
const settle = () => act(async () => {});

describe("the jobs list", () => {
  it("asks for a week's jobs, newest first, and says each one's state and times in the API's figures", async () => {
    const cp = aControlPlane();
    cp.stage(list, 200, {
      jobs: [
        aJob({ job_name: "build", state: "running", result: "", wait_ms: -1000, run_ms: null }),
        aJob({ lease: "1".repeat(32), job_name: "test", state: "ended", result: "", wait_ms: null, run_ms: null }),
      ],
      next_cursor: "",
    });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("build");

    const q = cp.asked[0]!.searchParams;
    expect(q.get("since")).toBe("2026-11-30T12:00:00Z");
    expect(q.get("until")).toBe("2026-12-07T12:00:00Z");
    expect(q.get("limit")).toBe(String(pageSize));
    expect(q.has("repository") || q.has("cursor")).toBe(false);

    // EACH ROW SAYS ITS STATE IN A WORD, and its wait and run as the API counted them, a dash where
    // one is not recorded and a wait below zero with its sign.
    expect(screen.getByText("running")).toBeTruthy();
    expect(screen.getByText("no result")).toBeTruthy();
    expect(screen.getByText(/wait -1s · run –/)).toBeTruthy();
    expect(screen.getByText(/wait – · run –/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "More" })).toBeNull();
  });

  it("marks each job by its state and GitHub's result: a failure's mark for a failed job, never a success's", async () => {
    const cp = aControlPlane();
    cp.stage(list, 200, { jobs: [aJob({ job_name: "e2e", state: "finished", result: "failed" })], next_cursor: "" });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("e2e");
    // THE JOB'S OWN ROW, since the legend beside the list draws a success's colour too, and the
    // chart's dot links the job as well.
    const rows: unknown[] = [];
    const walk = (n: unknown) => {
      if (!n || typeof n !== "object") return;
      if (Array.isArray(n)) return n.forEach(walk);
      const node = n as { props: Record<string, unknown>; children: unknown };
      if (node.props.role === "link" && String(node.props.href).startsWith("/jobs/0") && node.props["data-part"] !== "dot") rows.push(node);
      walk(node.children);
    };
    walk(screen.toJSON());
    expect(rows).toHaveLength(1);
    const tree = JSON.stringify(rows[0]);
    expect(tree).toContain('"type":"svg"');
    expect(tree).toContain("var(--b-bad)");
    expect(tree).not.toContain("var(--b-ok)");
  });

  it("narrows the list as a field is submitted or left and as the days are pressed, asking nothing it already shows", async () => {
    const cp = aControlPlane();
    cp.stage(list, 200, { jobs: [], next_cursor: "" });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("No jobs you may see in this window.");

    // TYPING ALONE ASKS NOTHING.
    await fireEvent.changeText(screen.getByLabelText("Repository"), " acme/web ");
    await fireEvent.changeText(screen.getByLabelText("Tier"), "large");
    expect(cp.asked).toHaveLength(1);

    await fireEvent(screen.getByLabelText("Tier"), "submitEditing");
    await settle();
    expect(cp.asked).toHaveLength(2);
    const q = cp.asked[1]!.searchParams;
    expect(q.get("repository")).toBe("acme/web");
    expect(q.get("tier")).toBe("large");
    expect(q.has("workflow")).toBe(false);
    expect(q.get("since")).toBe("2026-11-30T12:00:00Z");

    // THE DAYS APPLY AS THEY ARE PRESSED, with the fields as they were applied.
    await fireEvent.press(screen.getByRole("button", { name: "30d" }));
    await settle();
    expect(cp.asked).toHaveLength(3);
    expect(cp.asked[2]!.searchParams.get("since")).toBe("2026-11-07T12:00:00Z");
    expect(cp.asked[2]!.searchParams.get("repository")).toBe("acme/web");

    // A FIELD LEFT CHANGED APPLIES IT.
    await fireEvent.changeText(screen.getByLabelText("Workflow"), "acme/web/.github/workflows/ci.yml");
    await fireEvent(screen.getByLabelText("Workflow"), "blur");
    await settle();
    expect(cp.asked).toHaveLength(4);
    expect(cp.asked[3]!.searchParams.get("workflow")).toBe("acme/web/.github/workflows/ci.yml");

    // A FIELD LEFT AS IT WAS APPLIED ASKS NOTHING AGAIN.
    await fireEvent(screen.getByLabelText("Repository"), "blur");
    await settle();
    expect(cp.asked).toHaveLength(4);

    // CLEAR ASKS FOR EVERY JOB OF THE WINDOW AGAIN, the window as it was chosen.
    await fireEvent.press(screen.getByText("Clear"));
    await settle();
    expect(cp.asked).toHaveLength(5);
    expect(cp.asked[4]!.searchParams.has("repository")).toBe(false);
    expect(cp.asked[4]!.searchParams.has("workflow")).toBe(false);
    expect(cp.asked[4]!.searchParams.get("since")).toBe("2026-11-07T12:00:00Z");
  });

  it("reads further by the cursor over the same window, and says a short page with a cursor may not be all", async () => {
    const cp = aControlPlane();
    cp.stage(list, 200, { jobs: [], next_cursor: "" });
    cp.stage((u) => list(u) && u.searchParams.has("tier") && !u.searchParams.has("cursor"), 200, {
      jobs: [aJob({ job_name: "first" })],
      next_cursor: "c1",
    });
    cp.stage((u) => list(u) && u.searchParams.get("cursor") === "c1", 200, {
      jobs: [aJob({ lease: "2".repeat(32), job_name: "second" })],
      next_cursor: "",
    });
    let t = now;
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => t} />);
    await screen.findByText("No jobs you may see in this window.");
    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/web");
    await fireEvent.changeText(screen.getByLabelText("Tier"), "small");
    await fireEvent(screen.getByLabelText("Tier"), "submitEditing");
    await screen.findByText("first");
    expect(screen.getByText("More may exist: the control plane stopped before this page filled.")).toBeTruthy();

    t = new Date("2026-12-08T00:00:00Z");
    await fireEvent.press(screen.getByRole("button", { name: "More" }));
    await screen.findByText("second");
    expect(screen.getByText("first")).toBeTruthy();
    const one = cp.asked[1]!.searchParams;
    const two = cp.asked[2]!.searchParams;
    expect(two.get("cursor")).toBe("c1");
    expect(two.get("repository")).toBe("acme/web");
    expect(two.get("tier")).toBe("small");
    expect(two.get("limit")).toBe(String(pageSize));
    expect(two.get("since")).toBe(one.get("since"));
    expect(two.get("until")).toBe(one.get("until"));
    expect(screen.queryByRole("button", { name: "More" })).toBeNull();
  });

  it.each([
    [200, { jobs: [aJob({ lease: "2".repeat(32), job_name: "stale" })], next_cursor: "" }],
    [503, { error: { code: "unavailable", message: "the jobs could not be read; try again" } }],
  ])("drops an answer (%i) to More asked of a list since shown with other filters", async (status, body) => {
    const cp = aControlPlane();
    cp.stage(list, 200, { jobs: [aJob({ job_name: "first" })], next_cursor: "c1" });
    const release = cp.hold((u) => list(u) && u.searchParams.get("cursor") === "c1", status, body);
    let answered = 0;
    const ask = <T,>(c: Promise<{ data?: T; error?: unknown; response: Response }>) =>
      answer(c).finally(() => {
        answered++;
      });
    await render(<JobsScreen api={cp.api} ask={ask} now={() => now} />);
    await screen.findByText("first");

    await fireEvent.press(screen.getByRole("button", { name: "More" }));
    cp.stage((u) => list(u) && u.searchParams.get("tier") === "large", 200, {
      jobs: [aJob({ lease: "3".repeat(32), job_name: "large one" })],
      next_cursor: "c2",
    });
    cp.stage((u) => list(u) && u.searchParams.get("cursor") === "c2", 200, {
      jobs: [aJob({ lease: "4".repeat(32), job_name: "large two" })],
      next_cursor: "",
    });
    await fireEvent.changeText(screen.getByLabelText("Tier"), "large");
    await fireEvent(screen.getByLabelText("Tier"), "submitEditing");
    await screen.findByText("large one");

    const last = cp.asked[cp.asked.length - 1]!.searchParams;
    expect(last.get("tier")).toBe("large");
    expect(last.has("cursor")).toBe(false);

    release();
    // THE LIST'S THREE ANSWERS, beside each of the counts read with its two loads.
    await waitFor(() => expect(answered).toBe(3 + cp.counted.length));
    expect(cp.counted).toHaveLength(2);
    await settle();
    expect(screen.queryByText("stale")).toBeNull();
    expect(screen.queryByText("Could not tell")).toBeNull();
    expect(screen.queryByText("first")).toBeNull();
    expect(screen.getByText("large one")).toBeTruthy();

    // ITS MORE IS NOT LEFT BUSY by the answer it dropped.
    await fireEvent.press(screen.getByRole("button", { name: "More" }));
    await screen.findByText("large two");
    expect(cp.asked[cp.asked.length - 1]!.searchParams.get("cursor")).toBe("c2");
  });

  it("says the counts are being read until they are, and shows the list meanwhile", async () => {
    const cp = aControlPlane();
    cp.stage(list, 200, { jobs: [aJob({ job_name: "first" })], next_cursor: "" });
    const release = cp.hold(counts, 200, { window: "7d", since: "", until: "", partial: false, jobs: 4, states: [{ state: "waiting", result: "", jobs: 4 }] });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("first");
    expect(screen.getByText("Counting…")).toBeTruthy();

    release();
    await screen.findByText("4 jobs");
    expect(screen.getByText("in 7d")).toBeTruthy();
    expect(screen.queryByText("Counting…")).toBeNull();
  });

  it("reads its newest page again every 30 s over the window moved on to now, and its counts every minute", async () => {
    jest.useFakeTimers();
    try {
      let t = now;
      const cp = aControlPlane();
      cp.stage(list, 200, { jobs: [aJob({ job_name: "first" })], next_cursor: "" });
      await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => t} />);
      await screen.findByText("first");
      expect(screen.getByText("Live")).toBeTruthy();
      expect(cp.asked).toHaveLength(1);
      expect(cp.counted).toHaveLength(1);

      t = new Date(now.getTime() + 30_000);
      await act(async () => {
        jest.advanceTimersByTime(livePeriod);
      });
      expect(cp.asked).toHaveLength(2);
      expect(cp.asked[1]!.searchParams.get("until")).toBe("2026-12-07T12:00:30Z");
      expect(cp.asked[1]!.searchParams.get("since")).toBe("2026-11-30T12:00:30Z");
      expect(cp.counted).toHaveLength(1);

      t = new Date(now.getTime() + 60_000);
      await act(async () => {
        jest.advanceTimersByTime(livePeriod);
      });
      expect(cp.asked).toHaveLength(3);
      expect(cp.counted).toHaveLength(2);
    } finally {
      jest.useRealTimers();
    }
  });

  it("never reads its newest page over a read still unanswered, whatever renders meanwhile and with no clock given", async () => {
    jest.useFakeTimers();
    try {
      const cp = aControlPlane();
      cp.stage(list, 200, { jobs: [aJob({ job_name: "first" })], next_cursor: "" });
      await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} />);
      await screen.findByText("first");

      const release = cp.hold(list, 200, { jobs: [aJob({ job_name: "fresh" })], next_cursor: "" });
      await act(async () => {
        jest.advanceTimersByTime(livePeriod);
      });
      expect(cp.asked).toHaveLength(2);

      // A RENDER WHILE IT IS UNANSWERED, and another period after it, asks nothing more.
      await fireEvent.changeText(screen.getByLabelText("Tier"), "sm");
      await act(async () => {
        jest.advanceTimersByTime(livePeriod * 2);
      });
      expect(cp.asked).toHaveLength(2);

      release();
      await screen.findByText("fresh");
      await act(async () => {
        jest.advanceTimersByTime(livePeriod);
      });
      expect(cp.asked).toHaveLength(3);
    } finally {
      jest.useRealTimers();
    }
  });

  it("reads further over the window of the page it shows, after a read of the newest failed", async () => {
    jest.useFakeTimers();
    try {
      let t = now;
      const full = Array.from({ length: pageSize }, (_, i) => aJob({ lease: i.toString(16).padStart(32, "0"), job_name: `job ${i}` }));
      const cp = aControlPlane();
      cp.stage(list, 200, { jobs: full, next_cursor: "c1" });
      await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => t} />);
      await screen.findByText("job 0");

      t = new Date(now.getTime() + 30_000);
      cp.stage(list, 503, { error: { code: "unavailable", message: "the jobs could not be read; try again" } });
      await act(async () => {
        jest.advanceTimersByTime(livePeriod);
      });
      await screen.findByText("Not live");

      cp.stage((u) => list(u) && u.searchParams.get("cursor") === "c1", 200, { jobs: [aJob({ lease: "f".repeat(32), job_name: "older" })], next_cursor: "" });
      await fireEvent.press(screen.getByRole("button", { name: "More" }));
      await screen.findByText("older");
      const more = cp.asked[cp.asked.length - 1]!.searchParams;
      expect(more.get("cursor")).toBe("c1");
      expect(more.get("until")).toBe(cp.asked[0]!.searchParams.get("until"));
    } finally {
      jest.useRealTimers();
    }
  });

  it("keeps the list it shows when a read of the newest page fails, says it is not live, and reads again", async () => {
    jest.useFakeTimers();
    try {
      const cp = aControlPlane();
      cp.stage(list, 200, { jobs: [aJob({ job_name: "first" })], next_cursor: "" });
      await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
      await screen.findByText("first");

      cp.stage(list, 429, { error: { code: "too_many_requests", message: "too many requests just now" } });
      await act(async () => {
        jest.advanceTimersByTime(livePeriod);
      });
      await screen.findByText("Not live");
      expect(screen.getByText("first")).toBeTruthy();
      expect(screen.queryByText("Could not tell")).toBeNull();
      await fireEvent.press(screen.getByRole("button", { name: "About why it is not live" }));
      expect(screen.getByText(/too many requests just now/)).toBeTruthy();

      cp.stage(list, 200, { jobs: [aJob({ job_name: "fresh" })], next_cursor: "" });
      await act(async () => {
        jest.advanceTimersByTime(livePeriod);
      });
      await screen.findByText("fresh");
      expect(screen.getByText("Live")).toBeTruthy();
      expect(cp.asked).toHaveLength(3);
    } finally {
      jest.useRealTimers();
    }
  });

  it("reads no newest page while More is reading, and More reads over its page's own window", async () => {
    jest.useFakeTimers();
    try {
      let t = now;
      const full = Array.from({ length: pageSize }, (_, i) => aJob({ lease: i.toString(16).padStart(32, "0"), job_name: `job ${i}` }));
      const cp = aControlPlane();
      cp.stage(list, 200, { jobs: full, next_cursor: "c1" });
      await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => t} />);
      await screen.findByText("job 0");

      const release = cp.hold((u) => list(u) && u.searchParams.get("cursor") === "c1", 200, {
        jobs: [aJob({ lease: "f".repeat(32), job_name: "older" })],
        next_cursor: "",
      });
      t = new Date(now.getTime() + 60_000);
      await fireEvent.press(screen.getByRole("button", { name: "More" }));
      await act(async () => {
        jest.advanceTimersByTime(livePeriod * 2);
      });
      expect(cp.asked).toHaveLength(2);
      expect(cp.asked[1]!.searchParams.get("until")).toBe(cp.asked[0]!.searchParams.get("until"));

      release();
      await screen.findByText("older");
      expect(screen.getByText("job 0")).toBeTruthy();
    } finally {
      jest.useRealTimers();
    }
  });

  it("is no longer live once More has read an older page, so the newest never mixes with it", async () => {
    jest.useFakeTimers();
    try {
      const full = Array.from({ length: pageSize }, (_, i) => aJob({ lease: i.toString(16).padStart(32, "0"), job_name: `job ${i}` }));
      const cp = aControlPlane();
      cp.stage(list, 200, { jobs: full, next_cursor: "c1" });
      cp.stage((u) => list(u) && u.searchParams.get("cursor") === "c1", 200, { jobs: [aJob({ lease: "f".repeat(32), job_name: "older" })], next_cursor: "" });
      await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
      await screen.findByText("job 0");
      await fireEvent.press(screen.getByRole("button", { name: "More" }));
      await screen.findByText("older");
      expect(cp.asked).toHaveLength(2);
      expect(screen.queryByText("Live")).toBeNull();

      await act(async () => {
        jest.advanceTimersByTime(livePeriod * 3);
      });
      expect(cp.asked).toHaveLength(2);
      expect(screen.getByText("older")).toBeTruthy();
    } finally {
      jest.useRealTimers();
    }
  });

  it("says nothing of more on a full page with a cursor, and offers More", async () => {
    const cp = aControlPlane();
    const full = Array.from({ length: pageSize }, (_, i) => aJob({ lease: i.toString(16).padStart(32, "0"), job_name: `job ${i}` }));
    cp.stage(list, 200, { jobs: full, next_cursor: "c1" });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("job 0");

    expect(screen.getByRole("button", { name: "More" })).toBeTruthy();
    expect(screen.queryByText("More may exist: the control plane stopped before this page filled.")).toBeNull();
  });

  it("says a further page it could not read as could-not-tell, keeping what it read and asking it again", async () => {
    const cp = aControlPlane();
    cp.stage(list, 200, { jobs: [aJob({ job_name: "first" })], next_cursor: "c1" });
    cp.stage((u) => list(u) && u.searchParams.get("cursor") === "c1", 503, {
      error: { code: "unavailable", message: "the jobs could not be read; try again" },
    });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("first");

    await fireEvent.press(screen.getByRole("button", { name: "More" }));
    await screen.findByText("Could not tell");
    expect(screen.getByText("first")).toBeTruthy();
    expect(screen.getByRole("button", { name: "More" })).toBeTruthy();

    cp.stage((u) => list(u) && u.searchParams.get("cursor") === "c1", 200, {
      jobs: [aJob({ lease: "2".repeat(32), job_name: "second" })],
      next_cursor: "",
    });
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("second");
    expect(cp.asked.filter((u) => u.searchParams.get("cursor") === "c1")).toHaveLength(2);
    expect(screen.queryByText("Could not tell")).toBeNull();
  });

  it("says a list it could not read as could-not-tell with a way to ask again, never as no jobs", async () => {
    const cp = aControlPlane();
    cp.stage(list, 503, { error: { code: "unavailable", message: "the jobs could not be read; try again" } });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("Could not tell");

    expect(screen.getByText("the jobs could not be read; try again")).toBeTruthy();
    expect(screen.queryByText("No job you may see was assigned in this window.")).toBeNull();

    cp.stage(list, 200, { jobs: [aJob()], next_cursor: "" });
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("build");
  });

  it("says a filter the API refuses in the API's words", async () => {
    const cp = aControlPlane();
    cp.stage(list, 400, { error: { code: "bad_request", message: "repository must be owner/name" } });
    await render(<JobsScreen api={cp.api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("repository must be owner/name");
    expect(screen.getByText("Refused")).toBeTruthy();
  });
});

describe("a job's page", () => {
  const lease = aJobRecord().lease;
  const one = (u: URL) => u.pathname === `/api/v1/jobs/${lease}`;

  it("shows its record, its run on GitHub, and its tests under its VM's own label", async () => {
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord({
      disruption: "node_lost",
      tests: {
        notice: "Reported by the job's own VM. billet does not act on it.",
        results: {
          suites: [
            {
              name: "unit",
              tests: 3,
              failures: 1,
              errors: 0,
              skipped: 1,
              complete: true,
              cases: [
                { name: "a passes", status: "passed", duration_ms: 5 },
                { name: "b fails", status: "failed", duration_ms: 1500 },
              ],
            },
          ],
          dropped: { suites: 0, cases: 2 },
        },
      },
    }));
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("build");

    expect(cp.asked[0]!.pathname).toBe(`/api/v1/jobs/${lease}`);
    expect(screen.getByText("failed")).toBeTruthy();
    expect(screen.getByText("node_lost")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Run 4242, attempt 2 on GitHub" }).props.href).toBe(
      "https://github.com/acme/web/actions/runs/4242/attempts/2",
    );
    expect(screen.getByText("GitHub's result: failed")).toBeTruthy();
    // ITS MARK IS THE RESULT'S, the failure's, beside its name.
    expect(JSON.stringify(screen.toJSON())).toContain('"type":"svg","props":{"width":18');
    expect(screen.getByText("Its host recorded no usage for this job.")).toBeTruthy();
    expect(screen.getByText("No report from its VM was recorded.")).toBeTruthy();
    // THE TESTS ARE A TAB OF THEIR OWN, marked with how many failed, in the failure's colour.
    expect(screen.queryByText("failed: b fails (1s)")).toBeNull();
    const tab = screen.getByTestId("tab-tests");
    const count = within(tab).getByText("1");
    expect(screen.getByRole("tab", { name: "Tests, 1 failed or errored, by its VM's report" })).toBe(tab);
    expect(JSON.stringify(count.props.style)).toContain("var(--b-bad)");

    await fireEvent.press(tab);
    expect(screen.getByText("Reported by the job's own VM. billet does not act on it.")).toBeTruthy();
    expect(screen.getByText("3 tests in 1 suite: 1 failed, 0 errored, 1 skipped")).toBeTruthy();
    expect(screen.getByText("3 tests, 1 failed, 0 errored, 1 skipped")).toBeTruthy();
    expect(screen.getByText("failed: b fails (1s)")).toBeTruthy();
    expect(screen.queryByText(/a passes/)).toBeNull();
    expect(screen.getByText("Left out past the bounds: 0 suites and 2 cases.")).toBeTruthy();
    expect(screen.queryByText("No report from its VM was recorded.")).toBeNull();
    expect(caseTime(812)).toBe("812 ms");
    expect(caseTime(1500)).toBe("1s");
  });

  it("counts the cases that failed and those that errored, and lists the failing suites first", async () => {
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord({
      tests: {
        notice: "Reported by the job's own VM.",
        results: {
          suites: [
            { name: "passing", tests: 4, failures: 0, errors: 0, skipped: 0, complete: true, cases: [] },
            { name: "erroring", tests: 5, failures: 1, errors: 2, skipped: 0, complete: true, cases: [] },
          ],
          dropped: { suites: 0, cases: 0 },
        },
      },
    }));
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("build");

    expect(within(screen.getByTestId("tab-tests")).getByText("3")).toBeTruthy();
    await fireEvent.press(screen.getByTestId("tab-tests"));
    const tree = JSON.stringify(screen.toJSON());
    expect(tree.indexOf('"erroring"')).toBeGreaterThan(-1);
    expect(tree.indexOf('"erroring"')).toBeLessThan(tree.indexOf('"passing"'));
  });

  it("marks the tests' tab with no count where none failed, or where its bounds left out a suite that may have", async () => {
    const suite = { name: "unit", tests: 4, failures: 0, errors: 0, skipped: 0, complete: true, cases: [] };
    for (const dropped of [0, 2]) {
      const cp = aControlPlane();
      cp.stage(one, 200, aJobRecord({ tests: { notice: "n", results: { suites: [suite], dropped: { suites: dropped, cases: 0 } } } }));
      await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
      await screen.findByText("build");

      expect(within(screen.getByTestId("tab-tests")).queryByText(/^\d+$/)).toBeNull();
      await fireEvent.press(screen.getByTestId("tab-tests"));
      expect(screen.getByText(`4 tests in 1 suite${dropped ? " listed" : ""}: 0 failed, 0 errored, 0 skipped`)).toBeTruthy();
    }
  });

  it("marks the tests' tab with at least what failed where its bounds left suites out", async () => {
    const suite = { name: "unit", tests: 4, failures: 2, errors: 0, skipped: 0, complete: true, cases: [] };
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord({ tests: { notice: "n", results: { suites: [suite], dropped: { suites: 1, cases: 0 } } } }));
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("build");

    const tab = screen.getByTestId("tab-tests");
    expect(within(tab).getByText("2+")).toBeTruthy();
    expect(screen.getByRole("tab", { name: "Tests, at least 2 failed or errored, by its VM's report" })).toBe(tab);
  });

  it("reads its log only once its tab is first shown", async () => {
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord());
    cp.stage((u) => u.pathname === `/api/v1/jobs/${lease}/logs`, 200, { notice: "n", cut: false, incomplete: false, steps: [] });
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("build");
    const logs = () => cp.asked.filter((u) => u.pathname.endsWith("/logs"));
    expect(logs()).toHaveLength(0);

    await fireEvent.press(screen.getByTestId("tab-log"));
    await screen.findByText("No line of this job's log is held here.");
    expect(logs()).toHaveLength(1);
  });

  it("marks the job by GitHub's result alone, and says none while there is none", async () => {
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord({ result: "", conclusion: "" }));
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("build");

    expect(screen.getByText("No result from GitHub yet")).toBeTruthy();
    expect(JSON.stringify(screen.toJSON())).not.toContain('"type":"svg","props":{"width":18');
  });

  it("says why there are no tests, and its VM's report as its VM's", async () => {
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord({
      guest: { notice: "Reported by the job's own VM.", verdict: "never_contacted", why: "the agent never said hello", channel: null, report: null },
    }));
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("build");

    expect(screen.getByText("its VM never reported")).toBeTruthy();
    expect(screen.getByText("the agent never said hello")).toBeTruthy();
    // WITH NO RESULTS, the tests' tab is marked with no count.
    expect(within(screen.getByTestId("tab-tests")).queryByText(/^\d+$/)).toBeNull();
    await fireEvent.press(screen.getByTestId("tab-tests"));
    expect(screen.getByText("no test cases recorded")).toBeTruthy();
  });

  it("says a report deleted past the retention as deleted, never as never sent", async () => {
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord({ detail_retired_at: "2026-12-07T00:00:00Z" }));
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("build");

    expect(
      screen.getByText(/^Anything its VM reported was deleted at .+, past the deployment's retention, so billet cannot say now whether it reported\.$/),
    ).toBeTruthy();
    expect(screen.queryByText("No report from its VM was recorded.")).toBeNull();
  });

  it("reads a job again while GitHub's result or its usage report is not recorded, and stops once both are", async () => {
    jest.useFakeTimers();
    try {
      const cp = aControlPlane();
      cp.stage(one, 200, aJobRecord({ result: "", conclusion: "" }));
      await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
      await screen.findByText("build");
      expect(cp.asked.filter(one)).toHaveLength(1);

      await act(async () => {
        jest.advanceTimersByTime(10_000);
      });
      expect(cp.asked.filter(one)).toHaveLength(2);

      cp.stage(one, 200, aJobRecord({ result: "succeeded", conclusion: "done" }));
      await act(async () => {
        jest.advanceTimersByTime(10_000);
      });
      expect(cp.asked.filter(one)).toHaveLength(3);
      await screen.findByText("succeeded");

      // ITS NODE REPORTS ITS USAGE AS IT TEARS IT DOWN, after its result (#1765): read again,
      // seldom, until the report is recorded.
      await act(async () => {
        jest.advanceTimersByTime(60_000);
      });
      expect(cp.asked.filter(one)).toHaveLength(4);

      const reported = { recorded_at: "2026-12-08T09:05:00Z" } as unknown as ReturnType<typeof aJobRecord>["usage"];
      cp.stage(one, 200, aJobRecord({ result: "succeeded", conclusion: "done", usage: reported }));
      await act(async () => {
        jest.advanceTimersByTime(60_000);
      });
      expect(cp.asked.filter(one)).toHaveLength(5);

      await act(async () => {
        jest.advanceTimersByTime(120_000);
      });
      expect(cp.asked.filter(one)).toHaveLength(5);
    } finally {
      jest.useRealTimers();
    }
  });

  it("says of a job GitHub took back before a machine was started for it that it was, not that billet failed", async () => {
    const cp = aControlPlane();
    cp.stage(one, 200, aJobRecord({ result: "", conclusion: "withdrawn", failure_reason: "billet:launch-failed" }));
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);

    expect(await screen.findByText("GitHub took the job back before a machine was started for it")).toBeTruthy();
    expect(screen.queryByText("Why billet failed its lease")).toBeNull();
    expect(screen.queryByText("billet:launch-failed")).toBeNull();
  });

  it("reads a job whose lease ended with no result again, seldom", async () => {
    jest.useFakeTimers();
    try {
      const cp = aControlPlane();
      cp.stage(one, 200, aJobRecord({ result: "", conclusion: "done" }));
      await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
      await screen.findByText("build");

      await act(async () => {
        jest.advanceTimersByTime(59_999);
      });
      expect(cp.asked.filter(one)).toHaveLength(1);
      await act(async () => {
        jest.advanceTimersByTime(1);
      });
      expect(cp.asked.filter(one)).toHaveLength(2);
    } finally {
      jest.useRealTimers();
    }
  });

  it("reads a job seldom from the answer that says its lease ended, never on the old interval", async () => {
    jest.useFakeTimers();
    try {
      const cp = aControlPlane();
      cp.stage(one, 200, aJobRecord({ result: "", conclusion: "" }));
      await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
      await screen.findByText("build");

      cp.stage(one, 200, aJobRecord({ result: "", conclusion: "done" }));
      await act(async () => {
        jest.advanceTimersByTime(10_000);
      });
      expect(cp.asked.filter(one)).toHaveLength(2);
      await screen.findByText("done");

      await act(async () => {
        jest.advanceTimersByTime(59_999);
      });
      expect(cp.asked.filter(one)).toHaveLength(2);
      await act(async () => {
        jest.advanceTimersByTime(1);
      });
      expect(cp.asked.filter(one)).toHaveLength(3);
    } finally {
      jest.useRealTimers();
    }
  });

  it("says a job it could not read as could-not-tell, and asks again", async () => {
    const cp = aControlPlane();
    cp.stage(one, 503, { error: { code: "unavailable", message: "the job could not be read; try again" } });
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Could not tell");

    cp.stage(one, 200, aJobRecord());
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("build");
  });

  it("says a job the person may not see in the API's own words", async () => {
    const cp = aControlPlane();
    cp.stage(one, 404, { error: { code: "not_found", message: "no job you may see has that lease" } });
    await render(<JobScreen lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("no job you may see has that lease");
    expect(screen.getByText("Refused")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  });
});

describe("a job's words", () => {
  it("says a state it does not know in the API's word", () => {
    expect(stateWord("finished")).toBe("Finished");
    expect(stateWord("orbiting")).toBe("orbiting");
  });

  it("says durations, null as not recorded and a wait below zero with its sign", () => {
    expect(durationWords(null)).toBe("not recorded");
    expect(durationWords(undefined)).toBe("not recorded");
    expect(durationWords(0)).toBe("0s");
    expect(durationWords(59_999)).toBe("59s");
    expect(durationWords(61_000)).toBe("1m 1s");
    expect(durationWords(3_725_000)).toBe("1h 2m");
    expect(durationWords(-1500)).toBe("-1s");
    expect(durationWords(-400)).toBe("0s");
  });

  it("names a workflow's file and ref, and a run only where one is known", () => {
    expect(workflowOf("acme/web/.github/workflows/ci.yml@refs/heads/main")).toEqual({
      file: ".github/workflows/ci.yml",
      ref: "refs/heads/main",
    });
    expect(workflowOf("")).toEqual({ file: "", ref: "" });
    expect(runUrl("acme/web", 0, 1)).toBe("");
    expect(runUrl("", 5, 1)).toBe("");
    expect(runUrl("acme/web", 5, 0)).toBe("https://github.com/acme/web/actions/runs/5");
  });

  it("fixes a window to the second, as the API's since and until read it", () => {
    expect(windowOf(1, now)).toEqual({ since: "2026-12-06T12:00:00Z", until: "2026-12-07T12:00:00Z" });
  });
});

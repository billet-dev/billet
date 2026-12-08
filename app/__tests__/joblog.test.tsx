import { act, fireEvent, render, screen, waitFor } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { plainText } from "../src/jobs/words";
import { JobLogView, matching, maxLines, readsOf, stepTitle } from "../src/screens/joblog";

const lease = "0123456789abcdef0123456789abcdef";
const notice = "What the job wrote to its log. A job can write anything there; billet does not act on it.";

// A control plane answering a job's steps and its lines, saying what it was asked.
function aControlPlane(steps: { status: number; body: unknown }) {
  const asked: URL[] = [];
  const lines = new Map<string, { status: number; body: unknown }>();
  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    asked.push(url);
    const out = url.pathname.endsWith("/lines")
      ? (lines.get(`${url.searchParams.get("first")}-${url.searchParams.get("last")}`) ?? {
          status: 404,
          body: { error: { code: "not_found", message: "nothing staged" } },
        })
      : steps;

    return new Response(JSON.stringify(out.body), { status: out.status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return {
    asked,
    lines: (first: number, last: number, status: number, body: unknown) => lines.set(`${first}-${last}`, { status, body }),
    linesAsked: () => asked.filter((u) => u.pathname.endsWith("/lines")).map((u) => `${u.searchParams.get("first")}-${u.searchParams.get("last")}`),
    api: newApi("https://billet.example.com", fetchImpl),
  };
}

const someSteps = {
  notice,
  cut: false,
  incomplete: false,
  steps: [
    { step: 0, name: "", first_line: 0, last_line: 3, lines: 4, ranges: [{ first: 0, last: 3 }] },
    {
      step: 1,
      name: "Run tests",
      first_line: 4,
      last_line: 4 + maxLines + 9,
      lines: maxLines + 10,
      ranges: [{ first: 4, last: 4 + maxLines + 9 }],
    },
  ],
};

const someLines = (first: number, n: number, over: object = {}) => ({
  notice,
  held: true,
  cut: false,
  unreadable: 0,
  lines: Array.from({ length: n }, (_, i) => ({ line: first + i, at_ms: null, text: `line ${first + i}` })),
  ...over,
});

const mount = async (cp: ReturnType<typeof aControlPlane>) => {
  await render(<JobLogView lease={lease} api={cp.api} ask={(c) => answer(c)} />);
};

describe("a job's log", () => {
  it("lists its steps under the notice that the job wrote them, reading no line until one is opened", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    await mount(cp);
    await screen.findByText(notice);

    expect(cp.asked.map((u) => u.pathname)).toEqual([`/api/v1/jobs/${lease}/logs`]);
    expect(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" })).toBeTruthy();
    expect(screen.getByRole("button", { name: `Run tests (${maxLines + 10} lines)` })).toBeTruthy();
  });

  it("reads a step's lines when it is opened, at most the API's bound at a time, and the rest when asked", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(4, 4 + maxLines - 1, 200, someLines(4, 3, { lines: [
      { line: 4, at_ms: 1, text: "\u001b[32mok\u001b[0m <b>bold</b>" },
      { line: 5, at_ms: null, text: "second" },
    ] }));
    cp.lines(4 + maxLines, 4 + maxLines + 9, 200, someLines(4 + maxLines, 10));
    await mount(cp);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByRole("button", { name: `Run tests (${maxLines + 10} lines)` }));
    await screen.findByText("4  ok <b>bold</b>");
    expect(screen.getByText("5  second")).toBeTruthy();
    expect(cp.linesAsked()).toEqual([`4-${4 + maxLines - 1}`]);

    await fireEvent.press(screen.getByRole("button", { name: "More lines" }));
    await screen.findByText(`${4 + maxLines + 9}  line ${4 + maxLines + 9}`);
    expect(cp.linesAsked()).toEqual([`4-${4 + maxLines - 1}`, `${4 + maxLines}-${4 + maxLines + 9}`]);
    expect(screen.getByText("4  ok <b>bold</b>")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "More lines" })).toBeNull();
  });

  it("goes on from the line after the last one a read the node cut short gave", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(0, 3, 200, someLines(0, 2, { cut: true }));
    cp.lines(2, 3, 200, someLines(2, 2));
    await mount(cp);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }));
    await screen.findByText("1  line 1");
    await fireEvent.press(screen.getByRole("button", { name: "More lines" }));
    await screen.findByText("3  line 3");
    expect(cp.linesAsked()).toEqual(["0-3", "2-3"]);
  });

  it("says a node that no longer keeps the lines, and parts it could not read, never as no lines", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(0, 3, 200, someLines(0, 0, { held: false }));
    await mount(cp);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }));
    await screen.findByText("The node that ran this job no longer keeps these lines.");
    expect(screen.queryByRole("button", { name: "More lines" })).toBeNull();
  });

  it("keeps the lines it read when the node says, later, it no longer keeps the rest", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(4, 4 + maxLines - 1, 200, someLines(4, 2));
    cp.lines(4 + maxLines, 4 + maxLines + 9, 200, someLines(0, 0, { held: false }));
    await mount(cp);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByRole("button", { name: `Run tests (${maxLines + 10} lines)` }));
    await screen.findByText("5  line 5");
    await fireEvent.press(screen.getByRole("button", { name: "More lines" }));
    await screen.findByText("The node that ran this job no longer keeps these lines.");
    expect(screen.getByText("4  line 4")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "More lines" })).toBeNull();
  });

  it("says lines it could not read as could-not-tell, and asks the same lines again", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(0, 3, 503, { error: { code: "unavailable", message: "the node that ran this job cannot be asked for its log now; try again" } });
    await mount(cp);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }));
    await screen.findByText("Could not tell");
    cp.lines(0, 3, 200, someLines(0, 4, { unreadable: 1 }));
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("3  line 3");
    expect(cp.linesAsked()).toEqual(["0-3", "0-3"]);
    expect(screen.getByText("The node could not read back 1 of its parts of this log.")).toBeTruthy();
  });

  it("says a control plane that reads no log in its own words, and a job with none held as none", async () => {
    const none = aControlPlane({ status: 501, body: { error: { code: "not_offered", message: "this control plane's edge reads no job's log" } } });
    await mount(none);
    await screen.findByText("this control plane's edge reads no job's log");
    expect(screen.queryByText("Refused")).toBeNull();
    await screen.unmount();

    const empty = aControlPlane({ status: 200, body: { notice, cut: true, incomplete: true, steps: [] } });
    await mount(empty);
    await screen.findByText("No line of this job's log is held here.");
    expect(screen.getByText("The log holds more than one answer names; its last steps are left out.")).toBeTruthy();
    expect(
      screen.getByText("The control plane holds only part of this log's lines, so a step may be missing or shown in part."),
    ).toBeTruthy();
  });

  it("reads only a step's own ranges, never the lines of another step that run between them", async () => {
    const cp = aControlPlane({
      status: 200,
      body: {
        notice,
        cut: false,
        incomplete: false,
        steps: [
          { step: 1, name: "Run tests", first_line: 0, last_line: 9, lines: 6, ranges: [{ first: 0, last: 2 }, { first: 7, last: 9 }] },
          { step: 2, name: "Upload", first_line: 3, last_line: 6, lines: 4, ranges: [{ first: 3, last: 6 }] },
        ],
      },
    });
    cp.lines(0, 2, 200, someLines(0, 3));
    cp.lines(7, 9, 200, someLines(7, 3));
    await mount(cp);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByRole("button", { name: "Run tests (6 lines)" }));
    await screen.findByText("2  line 2");
    await fireEvent.press(screen.getByRole("button", { name: "More lines" }));
    await screen.findByText("9  line 9");
    expect(cp.linesAsked()).toEqual(["0-2", "7-9"]);
    expect(screen.queryByText("3  line 3")).toBeNull();
  });

  it("says a read the node cut short before any line as could-not-tell, and asks the same lines again", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(0, 3, 200, someLines(0, 0, { cut: true }));
    await mount(cp);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }));
    await screen.findByText("The node stopped before it sent any of these lines; try again.");
    expect(screen.getByText("Could not tell")).toBeTruthy();

    cp.lines(0, 3, 200, someLines(0, 4));
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("3  line 3");
    expect(cp.linesAsked()).toEqual(["0-3", "0-3"]);
  });

  it("reads a running job's steps again when asked", async () => {
    const cp = aControlPlane({ status: 200, body: { notice, cut: false, incomplete: false, steps: [] } });
    await mount(cp);
    await screen.findByText("No line of this job's log is held here.");
    await fireEvent.press(screen.getByRole("button", { name: "Read the steps again" }));
    await screen.findByText("No line of this job's log is held here.");
    expect(cp.asked.filter((u) => u.pathname.endsWith("/logs"))).toHaveLength(2);
  });

  it("shows a line's text without the terminal's escape sequences, and nothing else taken out", () => {
    expect(plainText("\u001b[1;31merror\u001b[0m: x")).toBe("error: x");
    expect(plainText("\u001b]0;title\u0007after")).toBe("after");
    expect(plainText("a\tb\rc\u0000d")).toBe("a\tbcd");
    expect(plainText("<script>alert(1)</script> & ünïcode")).toBe("<script>alert(1)</script> & ünïcode");
    expect(stepTitle({ step: 2, name: "Build", first_line: 0, last_line: 0, lines: 1, ranges: [] })).toBe("Build (1 lines)");
    expect(stepTitle({ step: 2, name: "\u001b[31mBuild\u0007", first_line: 0, last_line: 0, lines: 1, ranges: [] })).toBe(
      "Build (1 lines)",
    );
    expect(readsOf({ step: 1, name: "", first_line: 0, last_line: 5000, lines: 5001, ranges: [{ first: 0, last: 5000 }] })).toEqual([
      { first: 0, last: maxLines - 1 },
      { first: maxLines, last: 2 * maxLines - 1 },
      { first: 2 * maxLines, last: 5000 },
    ]);
  });
});

describe("a job's log, by its bar and its search", () => {
  it("opens a step from the bar, as wide as the lines it wrote, and closes it again", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(0, 3, 200, someLines(0, 4));
    await mount(cp);
    await screen.findByText(notice);

    // THE BAR IS A PICTURE OF THE STEPS' BUTTONS, hidden from assistive technology and the tab
    // order, so a step is heard and reached once.
    expect(screen.queryByTestId("segment-0")).toBeNull();
    const segment = screen.getByTestId("segment-0", { includeHiddenElements: true });
    expect(segment.props["aria-hidden"]).toBe(true);
    expect(segment.props.focusable).toBe(false);
    const bar = JSON.stringify(screen.getByTestId("segment-1", { includeHiddenElements: true }));
    expect(bar).toContain(`"flexGrow":${maxLines + 10}`);
    expect(JSON.stringify(screen.getByTestId("segment-0", { includeHiddenElements: true }))).toContain('"flexGrow":4');
    expect(screen.queryByText(`Each step as wide as the lines it wrote, of ${maxLines + 14} in all; press one to open it.`)).toBeNull();
    expect(screen.getByText(`Each step as wide as the lines it wrote, of ${maxLines + 14} in all; press one to open it.`, { includeHiddenElements: true })).toBeTruthy();

    await fireEvent.press(screen.getByTestId("segment-0", { includeHiddenElements: true }));
    await screen.findByText("2  line 2");
    expect(cp.linesAsked()).toEqual(["0-3"]);
    expect(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }).props["aria-pressed"]).toBe(true);

    await fireEvent.press(screen.getByTestId("segment-0", { includeHiddenElements: true }));
    expect(screen.queryByText("2  line 2")).toBeNull();

    // EACH PART OPENS ITS OWN STEP, and its button says so while its lines are still unread: none
    // is staged for this one, so its read is refused and nothing of it is shown.
    await fireEvent.press(screen.getByTestId("segment-1", { includeHiddenElements: true }));
    await screen.findByText("Refused");
    expect(screen.getByRole("button", { name: `Run tests (${maxLines + 10} lines)` }).props["aria-pressed"]).toBe(true);
    expect(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }).props["aria-pressed"]).toBe(false);
    expect(cp.linesAsked()).toEqual(["0-3", `4-${4 + maxLines - 1}`]);
  });

  it("finds the lines read that hold what was typed, without case, and says how many", async () => {
    const cp = aControlPlane({ status: 200, body: someSteps });
    cp.lines(0, 3, 200, { ...someLines(0, 4), lines: ["setting up", "PASS a", "fail b", "Pass c"].map((text, i) => ({ line: i, at_ms: null, text })) });
    await mount(cp);
    await screen.findByText(notice);
    await fireEvent.press(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }));
    await screen.findByText("0  setting up");

    await fireEvent.changeText(screen.getByLabelText("Find in the lines read"), "pass");
    expect(screen.getByText("2 of the 4 lines read hold it.")).toBeTruthy();
    expect(screen.getByText("1  PASS a")).toBeTruthy();
    expect(screen.getByText("3  Pass c")).toBeTruthy();
    expect(screen.queryByText("0  setting up")).toBeNull();
    expect(screen.getByText("Only the lines of the steps opened are searched, and only those read so far.")).toBeTruthy();

    // ONLY SPACES SEARCH NOTHING, and say nothing of a search.
    await fireEvent.changeText(screen.getByLabelText("Find in the lines read"), "   ");
    expect(screen.getByText("0  setting up")).toBeTruthy();
    expect(screen.queryByText(/lines read hold it/)).toBeNull();
    expect(screen.queryByText("Only the lines of the steps opened are searched, and only those read so far.")).toBeNull();

    expect(matching([{ line: 0, at_ms: null, text: "\u001b[31mERROR\u001b[0m x" }], "error x")).toHaveLength(1);
  });
});

describe("a job's log, closed while it reads", () => {
  it("drops the answer to a read of a step closed since, and shows nothing below a closed step", async () => {
    let delivered = 0;
    let release = () => {};
    const held = new Promise<void>((r) => {
      release = r;
    });
    const fetchImpl = (async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname.endsWith("/lines")) {
        await held;
        delivered++;

        return new Response(JSON.stringify(someLines(0, 4)), { status: 200, headers: { "Content-Type": "application/json" } });
      }

      return new Response(JSON.stringify(someSteps), { status: 200, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
    await render(<JobLogView lease={lease} api={newApi("https://billet.example.com", fetchImpl)} ask={(c) => answer(c)} />);
    await screen.findByText(notice);

    await fireEvent.press(screen.getByTestId("segment-0", { includeHiddenElements: true }));
    await fireEvent.press(screen.getByTestId("segment-0", { includeHiddenElements: true }));
    release();
    // THE LATE ANSWER HAS LANDED before anything is looked at.
    await waitFor(() => expect(delivered).toBe(1));
    await act(async () => {});

    expect(screen.queryByText("2  line 2")).toBeNull();
    expect(screen.queryByText("2  line 2", { includeHiddenElements: true })).toBeNull();
    expect(screen.getByRole("button", { name: "The runner's own setup or cleanup (4 lines)" }).props["aria-pressed"]).toBe(false);
  });
});

describe("a job's log, opened again while it reads", () => {
  it("drops the late answer to a read asked before the step was closed and opened again", async () => {
    let release = () => {};
    const held = new Promise<void>((r) => {
      release = r;
    });
    let reads = 0;
    let lateAsked = false;
    let late = 0;
    const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    const fetchImpl = (async (req: Request) => {
      const url = new URL(req.url);
      if (!url.pathname.endsWith("/lines")) {
        return json(200, someSteps);
      }
      reads++;
      if (reads === 1) {
        lateAsked = true;
        // THE FIRST READ ANSWERS LATE, and refuses: its step was closed and opened since.
        await held;
        late++;

        return json(503, { error: { code: "unavailable", message: "the node could not be asked" } });
      }

      return json(200, someLines(0, 4));
    }) as unknown as typeof fetch;
    await render(<JobLogView lease={lease} api={newApi("https://billet.example.com", fetchImpl)} ask={(c) => answer(c)} />);
    await screen.findByText(notice);

    const segment = () => screen.getByTestId("segment-0", { includeHiddenElements: true });
    await fireEvent.press(segment());
    await fireEvent.press(segment());
    await fireEvent.press(segment());
    await screen.findByText("2  line 2");

    release();
    // THE LATE ANSWER HAS LANDED before anything is looked at.
    await waitFor(() => expect(late).toBe(1));
    await act(async () => {});
    expect(reads).toBe(2);
    expect(lateAsked).toBe(true);
    expect(screen.queryByText("the node could not be asked")).toBeNull();
    expect(screen.getByText("2  line 2")).toBeTruthy();
  });
});

describe("a job's log, opened again while it reads, its late lines", () => {
  it("drops the late lines of a read asked before the step was closed and opened again", async () => {
    let release = () => {};
    const held = new Promise<void>((r) => {
      release = r;
    });
    let reads = 0;
    let lateAsked = false;
    let late = 0;
    const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    const fetchImpl = (async (req: Request) => {
      const url = new URL(req.url);
      if (!url.pathname.endsWith("/lines")) {
        return json(200, someSteps);
      }
      reads++;
      if (reads === 1) {
        lateAsked = true;
        // THE FIRST READ ANSWERS LATE, with lines of its own: its step was closed and opened since.
        await held;
        late++;

        return json(200, { ...someLines(0, 4), lines: [{ line: 0, at_ms: null, text: "stale" }] });
      }

      return json(200, someLines(0, 4));
    }) as unknown as typeof fetch;
    await render(<JobLogView lease={lease} api={newApi("https://billet.example.com", fetchImpl)} ask={(c) => answer(c)} />);
    await screen.findByText(notice);

    const segment = () => screen.getByTestId("segment-0", { includeHiddenElements: true });
    await fireEvent.press(segment());
    await fireEvent.press(segment());
    await fireEvent.press(segment());
    await screen.findByText("2  line 2");

    release();
    // THE LATE ANSWER HAS LANDED before anything is looked at.
    await waitFor(() => expect(late).toBe(1));
    await act(async () => {});
    expect(reads).toBe(2);
    expect(lateAsked).toBe(true);
    expect(screen.queryByText("0  stale")).toBeNull();
    expect(screen.getByText("2  line 2")).toBeTruthy();
  });
});

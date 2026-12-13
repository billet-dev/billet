import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { stretchWords } from "../src/screens/overview";
import { busiestWords, LogSearchScreen, matchWords, unreadWords, type LogSearch, type LogSearchLine } from "../src/screens/logsearch";

const lease = (n: number) => n.toString(16).padStart(32, "0");
const at = new Date("2026-12-08T12:00:00Z");

function aLine(over: Partial<LogSearchLine> = {}): LogSearchLine {
  return {
    lease: lease(1),
    repository: "acme/web",
    workflow: "acme/web/.github/workflows/ci.yml",
    job: "test",
    line: 42,
    level: "error",
    step: 3,
    step_name: "Run tests",
    received_at: "2026-12-08T11:55:00Z",
    text: "\u001b[31merror: connection reset\u001b[0m",
    unread: "",
    ...over,
  };
}

function aSearch(over: Partial<LogSearch> = {}): LogSearch {
  return {
    notice: "What the job wrote to its log. A job can write anything there; billet does not act on it.",
    window: "24h",
    since: "2026-12-07T12:00:00Z",
    until: "2026-12-08T12:00:00Z",
    matches: 2,
    at_least: false,
    matches_inexact: false,
    partial: false,
    histogram: { bucket_ms: 3_600_000, counts: [...Array(23).fill(0), 2] },
    lines: [aLine(), aLine({ lease: lease(2), job: "build", line: 7, text: "", unread: "node_away", level: "warning" })],
    ...over,
  };
}

function aControlPlane(status: number, body: unknown) {
  const asked: URL[] = [];
  let answerWith = { status, body };
  const fetchImpl = (async (req: Request) => {
    asked.push(new URL(req.url));

    return new Response(JSON.stringify(answerWith.body), { status: answerWith.status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return {
    asked,
    answer: (s: number, b: unknown) => {
      answerWith = { status: s, body: b };
    },
    api: newApi("https://billet.example.com", fetchImpl),
  };
}

async function searchFor(q: string, asked?: URL[]) {
  const before = asked?.length;
  await fireEvent.changeText(screen.getByLabelText("Search the logs"), q);
  // NOTHING IS ASKED AS IT IS TYPED.
  if (asked) {
    expect(asked.length).toBe(before);
  }
  await fireEvent(screen.getByLabelText("Search the logs"), "submitEditing");
}

describe("the search of jobs' logs", () => {
  it("asks nothing until a query is given, then shows each line as the job wrote it, or why not", async () => {
    const cp = aControlPlane(200, aSearch());
    await render(<LogSearchScreen api={cp.api} ask={(c) => answer(c)} now={() => at} />);
    expect(cp.asked).toHaveLength(0);
    expect(screen.getByText("Search for a term the lines of your jobs' logs hold.")).toBeTruthy();

    await searchFor('  error "exit code" ', cp.asked);
    await screen.findByText("error: connection reset");
    expect(cp.asked[0]!.pathname).toBe("/api/v1/logs/search");
    expect(Object.fromEntries(cp.asked[0]!.searchParams)).toEqual({ q: 'error "exit code"', window: "24h" });
    expect(screen.getByText("2 lines · last 24h")).toBeTruthy();
    expect(screen.getByText("acme/web · Run tests · line 42 · 5m")).toBeTruthy();
    expect(screen.getByText("text not read: its node cannot be asked now")).toBeTruthy();
    expect(screen.getByRole("link", { name: "test" }).props.href).toBe(`/jobs/${lease(1)}`);
    expect(screen.queryByText("partial")).toBeNull();

    // THE SAME SEARCH, applied again, is not asked for again.
    await fireEvent(screen.getByLabelText("Search the logs"), "blur");
    await fireEvent.press(screen.getByRole("button", { name: "Search" }));
    expect(cp.asked).toHaveLength(1);
  });

  it("narrows as chosen, a chosen chip asked once, and says a partial search and a count past its bound", async () => {
    const cp = aControlPlane(200, aSearch());
    await render(<LogSearchScreen api={cp.api} ask={(c) => answer(c)} now={() => at} />);
    await searchFor("error");
    await screen.findByText("error: connection reset");

    cp.answer(200, aSearch({ matches: 10000, at_least: true, partial: true, window: "7d", lines: [] }));
    await fireEvent.press(screen.getByRole("button", { name: "Errors" }));
    await act(async () => {});
    await fireEvent.press(screen.getByRole("button", { name: "Errors" }));
    await fireEvent.press(screen.getByRole("button", { name: "7d" }));
    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/web");
    await fireEvent(screen.getByLabelText("Repository"), "submitEditing");
    await screen.findByText("10,000+ lines · last 7d");

    expect(cp.asked).toHaveLength(4);
    expect(Object.fromEntries(cp.asked[1]!.searchParams)).toEqual({ q: "error", window: "24h", level: "error" });
    expect(Object.fromEntries(cp.asked[3]!.searchParams)).toEqual({ q: "error", window: "7d", level: "error", repository: "acme/web" });
    expect(screen.getByText("partial")).toBeTruthy();
    expect(screen.getByText("No line of a job you may see matched.")).toBeTruthy();
  });

  it("says a query the index cannot search in the API's words, and could-not-tell with a retry", async () => {
    const cp = aControlPlane(400, { error: { code: "bad_request", message: 'a query the log index cannot search: "ab" is under 3 characters' } });
    await render(<LogSearchScreen api={cp.api} ask={(c) => answer(c)} now={() => at} />);
    await searchFor("ab");
    await screen.findByText('a query the log index cannot search: "ab" is under 3 characters');

    cp.answer(503, { error: { code: "unavailable", message: "the jobs' logs could not be searched; try again" } });
    await searchFor("abc");
    await screen.findByText("Could not tell");
    cp.answer(200, aSearch());
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("error: connection reset");
  });

  it("words its count and every reason a line was not read", () => {
    expect(matchWords({ matches: 1, at_least: false, matches_inexact: false })).toBe("1 line");
    expect(matchWords({ matches: 0, at_least: false, matches_inexact: false })).toBe("0 lines");
    expect(matchWords({ matches: 10000, at_least: true, matches_inexact: false })).toBe("10,000+ lines");
    expect(matchWords({ matches: 3, at_least: false, matches_inexact: true })).toBe(
      "3 lines, count may be inexact",
    );
    expect(unreadWords("not_held")).toBe("text not read: its node no longer keeps this job's log");
    expect(unreadWords("not_in_time")).toBe("text not read in time");
    expect(unreadWords("unreadable")).toBe("text could not be read");
  });
});

// parts is each drawn part of the histogram by name, with what draws it.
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

describe("the matches over time", () => {
  it("draws a bar for each stretch that matched, as tall as its share of the busiest, and none for one that did not", async () => {
    const counts = [...Array(24).fill(0)];
    counts[3] = 4;
    counts[20] = 2;
    const cp = aControlPlane(200, aSearch({ matches: 6, histogram: { bucket_ms: 3_600_000, counts } }));
    await render(<LogSearchScreen api={cp.api} ask={(c) => answer(c)} />);
    await searchFor("error");
    await screen.findByText(/when they reached billet, in stretches of an hour · top 4/);

    const height = (part: string) => Number(parts().get(part)?.height);
    expect(height("stretch-20") / height("stretch-3")).toBeCloseTo(0.5);
    expect(parts().has("stretch-4")).toBe(false);
    // THE BUSIEST STRETCH BY ITS START, the window's fourth hour.
    const fourth = new Date(new Date("2026-12-07T12:00:00Z").getTime() + 3 * 3_600_000).toISOString();
    expect(
      screen.getByLabelText(
        `Matches over the window: most matches ${stretchWords(fourth, 3_600_000, "24h")}: 4. The last stretch also holds lines that arrived after the window ended.`,
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: "About a cut histogram" })).toBeNull();
  });

  it("says a cut count's earlier stretches may hold more, and draws nothing for no match", async () => {
    const cut = aControlPlane(200, aSearch({ matches: 10_000, at_least: true }));
    await render(<LogSearchScreen api={cut.api} ask={(c) => answer(c)} />);
    await searchFor("error");
    expect(await screen.findByRole("button", { name: "About a cut histogram" })).toBeTruthy();

    const none = aControlPlane(200, aSearch({ matches: 0, lines: [], histogram: { bucket_ms: 3_600_000, counts: Array(24).fill(0) } }));
    await render(<LogSearchScreen api={none.api} ask={(c) => answer(c)} />);
    await searchFor("error");
    await screen.findByText("No line of a job you may see matched.");
    expect(screen.queryByLabelText(/^Matches over the window/)).toBeNull();
  });

  it("draws a stretch that matched however few beside the busiest, and none for one that did not", async () => {
    const cp = aControlPlane(200, aSearch({ matches: 10_000, histogram: { bucket_ms: 3_600_000, counts: [9_999, 1, ...Array(22).fill(0)] } }));
    await render(<LogSearchScreen api={cp.api} ask={(c) => answer(c)} />);
    await searchFor("error");
    await screen.findByText(/top 9,999/);
    expect(Number(parts().get("stretch-1")?.height)).toBeGreaterThanOrEqual(1);
    expect(parts().has("stretch-2")).toBe(false);
  });

  it("says the busiest stretch, the last as holding later lines too, or none", () => {
    expect(busiestWords({ bucket_ms: 3_600_000, counts: [0, 3, 5, 4] }, "2026-12-12T00:00:00Z", "24h")).toMatch(/[^r]: 5$/);
    expect(busiestWords({ bucket_ms: 3_600_000, counts: [0, 3, 4, 5] }, "2026-12-12T00:00:00Z", "24h")).toMatch(/ and after: 5$/);
    expect(busiestWords({ bucket_ms: 3_600_000, counts: [0, 0] }, "2026-12-12T00:00:00Z", "24h")).toBe("no match in any stretch");
  });
});

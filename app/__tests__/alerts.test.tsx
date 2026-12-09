import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { partOf } from "../src/screens/jobscreen";
import { alertsPeriod, AlertsScreen, conditionWords, heldWords, matchWords, sinceWords, type Alerts } from "../src/screens/alerts";

const lease = "0123456789abcdef0123456789abcdef";
const other = "fedcba9876543210fedcba9876543210";
const none = { failed: false, cancelled: false, disrupted: false, stranded: false, running_longer_than: "", waited_longer_than: "" };
const at = new Date("2026-12-07T12:00:00Z");

function someAlerts(over: Partial<Alerts> = {}): Alerts {
  return {
    rules: [
      {
        name: "deploys",
        conditions: { ...none, failed: true, waited_longer_than: "10m" },
        in_a_row: 2,
        cooldown: "1h",
        match: { repository: "acme/api", workflow: "deploy.yml", job: "", step: "", branch: "", tier: "" },
        muted_until: "2026-12-07T13:00:00Z",
      },
      { name: "everything slow", conditions: { ...none, running_longer_than: "2h" }, in_a_row: 1, cooldown: "", match: null, muted_until: "" },
    ],
    notices: [
      { rule: "deploys", lease, condition: "failed", state: "failed", at: "2026-12-07T11:00:00Z", settled_at: "2026-12-07T11:01:00Z", held_until: "2026-12-07T12:23:30Z" },
      { rule: "deploys", lease: other, condition: "failed", state: "delivered", at: "2026-12-07T10:00:00Z", settled_at: "2026-12-07T10:00:05Z", held_until: "" },
      { rule: "slow", lease: other, condition: "waited", state: "pending", at: "2026-12-07T12:00:00Z", settled_at: "", held_until: "" },
    ],
    ...over,
  };
}

function aControlPlane(status: number, body: unknown) {
  const asked: URL[] = [];
  let out = { status, body };
  const fetchImpl = (async (req: Request) => {
    asked.push(new URL(req.url));

    return new Response(JSON.stringify(out.body), { status: out.status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return {
    asked,
    answer: (s: number, b: unknown) => {
      out = { status: s, body: b };
    },
    api: newApi("https://billet.example.com", fetchImpl),
  };
}

describe("the alerts", () => {
  it("shows the notices of jobs you may see, a held VM's time and its terminal, then every rule", async () => {
    const cp = aControlPlane(200, someAlerts());
    await render(<AlertsScreen api={cp.api} ask={(c) => answer(c)} now={() => at} />);
    await screen.findByText("everything slow");

    expect(cp.asked.map((u) => u.pathname + u.search)).toEqual(["/api/v1/alerts"]);
    expect(screen.getByText("failed · 1h ago")).toBeTruthy();
    expect(screen.getByText("failed · 2h ago")).toBeTruthy();
    expect(screen.getByText("waited · just now")).toBeTruthy();
    expect(screen.getAllByText("not sent")).toHaveLength(1);
    expect(screen.getAllByText("sent")).toHaveLength(1);
    expect(screen.getAllByText("sending")).toHaveLength(1);
    // ONE VM HELD, ITS TERMINAL ONE PRESS AWAY; the other's notice offers none.
    expect(screen.getByText("VM held · 23m left")).toBeTruthy();
    const open = screen.getAllByText("Open terminal");
    expect(open).toHaveLength(1);
    expect(open[0]!.props.href).toBe(`/jobs/${lease}?tab=terminal`);
    expect(screen.getByRole("link", { name: "Open a terminal in the held VM of deploys's failed notice" })).toBeTruthy();
    expect(screen.getAllByText("Job").map((l) => l.props.href)).toEqual([`/jobs/${lease}`, `/jobs/${other}`, `/jobs/${other}`]);
    expect(screen.getByRole("link", { name: "The job of slow's waited notice" })).toBeTruthy();

    expect(screen.getByText("When a job fails, or a job waits longer than 10m.")).toBeTruthy();
    expect(screen.getByText("Jobs of repository acme/api, workflow deploy.yml. Only after 2 in a row. Then quiet about that job for 1h.")).toBeTruthy();
    expect(screen.getByText("muted · 60m left")).toBeTruthy();
    expect(screen.getByText("Its match is not shown: it can name repositories you may not see.")).toBeTruthy();
  });

  it("reads the alerts again once a minute while shown, so a hold's time left is never older", async () => {
    jest.useFakeTimers();
    try {
      const cp = aControlPlane(200, someAlerts());
      await render(<AlertsScreen api={cp.api} ask={(c) => answer(c)} now={() => at} />);
      await screen.findByText("everything slow");
      expect(alertsPeriod).toBe(60_000);
      await act(async () => {
        jest.advanceTimersByTime(59_000);
      });
      expect(cp.asked).toHaveLength(1);
      cp.answer(200, someAlerts({ notices: [] }));
      await act(async () => {
        jest.advanceTimersByTime(1_000);
      });
      await screen.findByText("No notice about a job you may see is kept.");
      expect(cp.asked).toHaveLength(2);
    } finally {
      jest.useRealTimers();
    }
  });

  it("says none of the newest notices is about a job you may see, never that there were none", async () => {
    const cp = aControlPlane(200, someAlerts({ notices: [], rules: [] }));
    await render(<AlertsScreen api={cp.api} ask={(c) => answer(c)} now={() => at} />);
    await screen.findByText("No notice about a job you may see is kept.");
    expect(screen.getByText("The deployment names no rule.")).toBeTruthy();
  });

  it("says a control plane with no rules in its own words, and alerts it could not read as could-not-tell", async () => {
    const off = aControlPlane(501, { error: { code: "not_offered", message: "this control plane has no alert rules" } });
    await render(<AlertsScreen api={off.api} ask={(c) => answer(c)} now={() => at} />);
    await screen.findByText("this control plane has no alert rules");
    expect(screen.queryByText("Refused")).toBeNull();
    await screen.unmount();

    const down = aControlPlane(503, { error: { code: "unavailable", message: "the alerts could not be read; try again" } });
    await render(<AlertsScreen api={down.api} ask={(c) => answer(c)} now={() => at} />);
    await screen.findByText("Could not tell");
    down.answer(200, someAlerts());
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("everything slow");
  });

  it("words conditions, matches and a hold, and a link names the tab it opens on", () => {
    expect(conditionWords(none)).toBe("nothing");
    expect(conditionWords({ ...none, cancelled: true, disrupted: true, stranded: true })).toBe(
      "a job is cancelled, or billet disrupts a job, or a job is stranded",
    );
    expect(matchWords({ name: "x", conditions: none, in_a_row: 1, cooldown: "", muted_until: "",
      match: { repository: "", workflow: "", job: "", step: "", branch: "", tier: "large" } })).toBe("Jobs of tier large.");
    expect(matchWords({ name: "x", conditions: none, in_a_row: 1, cooldown: "", muted_until: "",
      match: { repository: "", workflow: "", job: "", step: "", branch: "", tier: "" } })).toBe("Every job.");

    // A HOLD PAST ITS END, OR NONE, IS NO HOLD.
    expect(heldWords("2026-12-07T12:00:30Z", at)).toBe("VM held · under a minute left");
    expect(heldWords("2026-12-07T12:00:00Z", at)).toBe("");
    expect(heldWords("2026-12-07T11:00:00Z", at)).toBe("");
    expect(heldWords("", at)).toBe("");
    expect(heldWords("not a time", at)).toBe("");

    expect(sinceWords("2026-12-07T11:59:00Z", at)).toBe("1m ago");
    expect(sinceWords("2026-12-07T12:05:00Z", at)).toBe("just now");
    expect(sinceWords("not a time", at)).toBe("");

    expect(partOf("terminal")).toBe("terminal");
    expect(partOf("log")).toBe("log");
    expect(partOf("shell")).toBeUndefined();
    expect(partOf(["terminal"])).toBeUndefined();
    expect(partOf(undefined)).toBeUndefined();
  });
});

import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import type { Schedule } from "../src/schedules/form";
import { ScheduleScreen } from "../src/screens/schedulescreen";

const schedule: Schedule = {
  id: "s-1",
  name: "nightly",
  repository: "acme/web",
  prompt: "Fix the flaky test.",
  agent: "claude-code",
  permission_mode: "auto",
  time_limit: "1h0m0s",
  end: "destroy",
  rule: { interval: 1, unit: "day", days: ["monday"], at: "09:00" },
  description: "Every Monday at 9:00 AM",
  timezone: "UTC",
  paused: false,
  next_run_in: "in 14 hours",
  created_at: "2026-12-06T10:00:00Z",
  updated_at: "2026-12-06T10:00:00Z",
  made_by: { recorded: true, client: "billet-cli", own_hand: true, description: "through billet's command line, your own hand" },
  changed_by: { recorded: true, client: "session", own_hand: true, description: "through a browser session, your own hand" },
};

// A control plane that answers what a test stages, and says what it was asked.
function aControlPlane() {
  const asked: { method: string; path: string; body: string }[] = [];
  const staged = new Map<string, { status: number; body: unknown }>();
  const json = (status: number, body: unknown) =>
    new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    const key = `${req.method} ${url.pathname}`;
    asked.push({ method: req.method, path: url.pathname, body: req.method === "GET" ? "" : await req.text() });
    const answerOf = staged.get(key);
    if (answerOf) {
      return json(answerOf.status, answerOf.body);
    }
    if (key === "GET /api/v1/schedules/s-1/runs") {
      return json(200, { runs: [] });
    }

    return json(200, schedule);
  }) as unknown as typeof fetch;

  return {
    asked,
    stage: (key: string, status: number, body: unknown) => staged.set(key, { status, body }),
    count: (method: string, path: string) => asked.filter((a) => a.method === method && a.path === path).length,
    api: newApi("https://billet.example.com", fetchImpl, () => "__Host-billet-csrf=tok"),
  };
}

async function mount(cp: ReturnType<typeof aControlPlane>, leave = jest.fn()) {
  await render(<ScheduleScreen id="s-1" api={cp.api} ask={(call) => answer(call)} leave={leave} />);
  await screen.findByText("nightly");
  await screen.findByText("It has not run yet.");

  return leave;
}

const press = async (name: string) => {
  await fireEvent.press(screen.getByRole("button", { name }));
  await act(async () => {});
};

const patches = (cp: ReturnType<typeof aControlPlane>) =>
  cp.asked.filter((a) => a.method === "PATCH").map((a) => JSON.parse(a.body) as unknown);

describe("a schedule's screen with its asks", () => {
  it("saves only what was changed, and asks nothing when nothing was", async () => {
    const cp = aControlPlane();
    await mount(cp);

    await press("Edit");
    await press("Save");
    expect(patches(cp)).toEqual([]);
    expect(screen.getByRole("button", { name: "Edit" })).toBeTruthy();

    await press("Edit");
    await fireEvent.changeText(screen.getByLabelText("Prompt"), "Fix it twice.");
    await press("Save");
    expect(patches(cp)).toEqual([{ prompt: "Fix it twice." }]);
  });

  it("pauses through an edit of paused alone, and reads the schedule again", async () => {
    const cp = aControlPlane();
    await mount(cp);
    const before = cp.count("GET", "/api/v1/schedules/s-1");

    await press("Pause");
    expect(patches(cp)).toEqual([{ paused: true }]);
    expect(cp.count("GET", "/api/v1/schedules/s-1")).toBeGreaterThan(before);
  });

  it("reads the schedule and its runs again after a run now that could not tell, so it is never asked twice blind", async () => {
    const cp = aControlPlane();
    cp.stage("POST /api/v1/schedules/s-1/run", 503, { error: { code: "unavailable", message: "no answer" } });
    await mount(cp);
    const runsBefore = cp.count("GET", "/api/v1/schedules/s-1/runs");

    await press("Run now");
    expect(screen.getByText("Could not tell")).toBeTruthy();
    expect(cp.count("GET", "/api/v1/schedules/s-1/runs")).toBeGreaterThan(runsBefore);
  });

  it("says a refused run now in the API's words and reads nothing again", async () => {
    const cp = aControlPlane();
    cp.stage("POST /api/v1/schedules/s-1/run", 429, { error: { code: "quota", message: "runs per day reached" } });
    await mount(cp);
    const runsBefore = cp.count("GET", "/api/v1/schedules/s-1/runs");

    await press("Run now");
    expect(screen.getByText("runs per day reached")).toBeTruthy();
    expect(cp.count("GET", "/api/v1/schedules/s-1/runs")).toBe(runsBefore);
  });

  it("deletes only on a second press, then leaves", async () => {
    const cp = aControlPlane();
    const leave = await mount(cp);

    await press("Delete");
    expect(cp.count("DELETE", "/api/v1/schedules/s-1")).toBe(0);
    await press("Press again to delete");
    expect(cp.count("DELETE", "/api/v1/schedules/s-1")).toBe(1);
    expect(leave).toHaveBeenCalledTimes(1);
  });
});

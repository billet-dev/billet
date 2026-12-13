import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { followFor, runningEvery, WorkspaceScreen } from "../src/screens/workspacescreen";
import type { AgentState, Workspace } from "../src/workspaces/words";
import { aWorkspace } from "./fixtures";

// A control plane that answers what a test stages, and says what it was asked.
function aControlPlane() {
  const asked: { method: string; path: string; body: string }[] = [];
  let ws: Workspace = aWorkspace();
  const staged = new Map<string, { status: number; body: unknown }>();

  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    const key = `${req.method} ${url.pathname}${url.search}`;
    asked.push({ method: req.method, path: url.pathname + url.search, body: req.method === "GET" ? "" : await req.text() });
    const answerOf = staged.get(key);
    if (answerOf) {
      return new Response(JSON.stringify(answerOf.body), {
        status: answerOf.status,
        headers: { "Content-Type": "application/json" },
      });
    }
    if (req.method === "GET") {
      return new Response(JSON.stringify(ws), { status: 200, headers: { "Content-Type": "application/json" } });
    }

    return new Response(JSON.stringify(ws), { status: 202, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return {
    asked,
    stage: (key: string, status: number, body: unknown) => staged.set(key, { status, body }),
    set: (next: Partial<Workspace>) => {
      ws = { ...ws, ...next };
    },
    api: newApi("https://billet.example.com", fetchImpl, () => "__Host-billet-csrf=tok"),
  };
}

async function mount(cp: ReturnType<typeof aControlPlane>, open = jest.fn()) {
  await render(
    <WorkspaceScreen id={aWorkspace().id} api={cp.api} ask={(call) => answer(call)} open={open} />,
  );
  await screen.findByText("fix-login");

  return open;
}

const press = async (name: string) => {
  await fireEvent.press(screen.getByRole("button", { name }));
  await act(async () => {});
};

const removals = (cp: ReturnType<typeof aControlPlane>) => cp.asked.filter((a) => a.method === "DELETE").map((a) => a.path);

const path = `/api/v1/workspaces/${aWorkspace().id}`;

describe("a workspace's screen with its asks", () => {
  afterEach(() => jest.useRealTimers());

  it("offers a discard on the removal refused for unsaved work, and sends it only on a second press", async () => {
    const cp = aControlPlane();
    cp.stage(`DELETE ${path}`, 409, { error: { code: "unsaved_work", message: 'holds "a.go"' } });
    await mount(cp);

    await press("Remove");
    await press("Press again to remove");
    expect(removals(cp)).toEqual([path]);
    expect(screen.getByText('holds "a.go"')).toBeTruthy();

    await press("Discard and remove");
    expect(removals(cp)).toEqual([path]);
    await press("Press again to discard its work");
    expect(removals(cp)).toEqual([path, `${path}?discard=true`]);
  });

  it("offers a discard on a checkout that could not be read too, and on no other refusal", async () => {
    const unread = aControlPlane();
    unread.stage(`DELETE ${path}`, 503, { error: { code: "checkout_unread", message: "could not read it" } });
    await mount(unread);
    await press("Remove");
    await press("Press again to remove");
    expect(screen.getByRole("button", { name: "Discard and remove" })).toBeTruthy();
    await screen.unmount();

    for (const [status, code] of [
      [409, "conflict"],
      [503, "unavailable"],
      [400, "bad_request"],
    ] as const) {
      const cp = aControlPlane();
      cp.stage(`DELETE ${path}`, status, { error: { code, message: `refused ${code}` } });
      await mount(cp);
      await press("Remove");
      await press("Press again to remove");
      expect(screen.getByText(`refused ${code}`)).toBeTruthy();
      expect(screen.queryByRole("button", { name: "Discard and remove" })).toBeNull();
      await screen.unmount();
    }
  });

  it("withdraws the discard once anything else is asked", async () => {
    const cp = aControlPlane();
    cp.stage(`DELETE ${path}`, 409, { error: { code: "unsaved_work", message: "unsaved" } });
    await mount(cp);
    await press("Remove");
    await press("Press again to remove");
    expect(screen.getByRole("button", { name: "Discard and remove" })).toBeTruthy();

    await press("Suspend");
    expect(screen.queryByRole("button", { name: "Discard and remove" })).toBeNull();
  });

  it("forks with no branch when none is named, and opens the fork", async () => {
    const cp = aControlPlane();
    cp.stage(`POST ${path}/fork`, 202, aWorkspace({ id: "fffffffffffffffffffffffffffffff1", name: "fix-2" }));
    const open = await mount(cp);

    await press("Fork");
    await fireEvent.changeText(screen.getByLabelText("Name"), "fix-2");
    await press("Fork it");

    expect(cp.asked.find((a) => a.path === `${path}/fork`)?.body).toBe('{"name":"fix-2"}');
    expect(open).toHaveBeenCalledWith("fffffffffffffffffffffffffffffff1");
  });

  it("reads a running workspace again with nothing asked, so its node's closing it and restoring it are said", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "", egress_closed: "", egress_closed_since: "" });
    await mount(cp);
    expect(screen.queryByText("Network")).toBeNull();

    const closed = "closed by its node: its node could not read what its network rules should be";
    cp.set({ egress_closed: closed, egress_closed_since: "2026-12-13T09:30:00Z" });
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(screen.getByText("Network")).toBeTruthy();
    expect(screen.getByText(new RegExp(`^${closed} \\(since `))).toBeTruthy();

    cp.set({ egress_closed: "", egress_closed_since: "" });
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(screen.queryByText("Network")).toBeNull();
  });

  it("follows its own agent start until its guest says, and says a later start replaced it", async () => {
    jest.useFakeTimers();
    const started: AgentState = { read: "read", reported_by: "guest", start_request: "s-1", start_outcome: "starting" };
    const cp = aControlPlane();
    cp.set({ agent: { read: "read", reported_by: "guest", start_request: "s-0", start_outcome: "started" } });
    cp.stage(`POST ${path}/agent/start`, 202, { request: "s-1", restart: false, workspace: aWorkspace().id });
    await mount(cp);

    await press("Start the agent");
    expect(cp.asked.find((a) => a.path === `${path}/agent/start`)?.body).toBe("{}");
    expect(screen.getByText("starting")).toBeTruthy();

    // A READ SHARED FROM BEFORE THE START still names the start before it: no outcome yet.
    await act(async () => jest.advanceTimersByTime(3000));
    expect(screen.getByText("starting")).toBeTruthy();

    cp.set({ agent: started });
    await act(async () => jest.advanceTimersByTime(3000));
    expect(screen.getByText("starting")).toBeTruthy();

    cp.set({ agent: { ...started, start_outcome: "started" } });
    await act(async () => jest.advanceTimersByTime(3000));
    expect(screen.getByText("started")).toBeTruthy();
    await screen.unmount();

    const later = aControlPlane();
    later.stage(`POST ${path}/agent/start`, 202, { request: "s-1", restart: true, workspace: aWorkspace().id });
    await mount(later);
    await press("Restart the agent");
    expect(later.asked.find((a) => a.path === `${path}/agent/start`)?.body).toBe('{"restart":true}');
    later.set({ agent: { ...started, start_request: "s-2" } });
    await act(async () => jest.advanceTimersByTime(3000));
    expect(screen.getByText("replaced by a later start")).toBeTruthy();
  });

  it("gives its owner's task in the API's words and follows its start as a start's", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.stage(`POST ${path}/agent/task`, 202, {
      request: "t-1",
      workspace: aWorkspace().id,
      permission_mode: "auto",
      interrupt: false,
    });
    await mount(cp);

    await press("Give the agent a task");
    await fireEvent.changeText(screen.getByLabelText("Task"), "Fix the flaky test.");
    await press("Give it the task");

    expect(cp.asked.find((a) => a.path === `${path}/agent/task`)?.body).toBe(
      '{"prompt":"Fix the flaky test.","permission_mode":"auto"}',
    );
    expect(screen.getByText("starting")).toBeTruthy();

    cp.set({ agent: { read: "read", reported_by: "guest", start_request: "t-1", start_outcome: "started" } });
    await act(async () => jest.advanceTimersByTime(3000));
    expect(screen.getByText("started")).toBeTruthy();
  });

  it("says a task refused for a working agent in the API's words", async () => {
    const cp = aControlPlane();
    cp.stage(`POST ${path}/agent/task`, 409, {
      error: { code: "conflict", message: "this workspace's agent says it is working" },
    });
    await mount(cp);

    await press("Give the agent a task");
    await fireEvent.changeText(screen.getByLabelText("Task"), "Fix it.");
    await press("Give it the task");

    expect(screen.getByText("this workspace's agent says it is working")).toBeTruthy();
  });

  it("confirms an MCP client's task by its id, riding the first launch or followed as a start", async () => {
    const task = "cd".repeat(16);
    const cp = aControlPlane();
    cp.set({
      waiting_task: {
        id: task,
        prompt: "Fix it.",
        permission_mode: "auto",
        asked_by: "a client",
        asked_at: "2026-12-06T10:00:00Z",
        state: "waiting",
      },
    });
    cp.stage(`POST ${path}/tasks/${task}/confirm`, 202, {
      workspace: aWorkspace().id,
      task,
      rode: true,
      request: "",
      permission_mode: "auto",
    });
    await mount(cp);

    await press("Confirm the task");
    expect(cp.asked.find((a) => a.path === `${path}/tasks/${task}/confirm`)?.body).toBe("{}");
    expect(screen.getByText("rides its first launch")).toBeTruthy();
  });

  it("stops following a start its guest never answers, by its own clock", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.stage(`POST ${path}/agent/start`, 202, { request: "s-9", restart: false, workspace: aWorkspace().id });
    await mount(cp);

    await press("Start the agent");
    await act(async () => jest.advanceTimersByTime(followFor + 1000));

    expect(screen.getByText("not said by its guest within three and a half minutes")).toBeTruthy();
  });
});

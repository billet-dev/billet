import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { followFor, runningEvery, WorkspaceScreen } from "../src/screens/workspacescreen";
import type { AgentState, Workspace } from "../src/workspaces/words";
import { aWorkspace } from "./fixtures";

// THE BROWSER'S TERMINAL, AS A STUB that counts its mounts and unmounts: xterm draws only in a browser.
const mockTerminalLife = { mounts: 0, unmounts: 0 };
jest.mock("../src/ui/terminal", () => {
  const { Text: T } = jest.requireActual<typeof import("react-native")>("react-native");
  const { useEffect } = jest.requireActual<typeof import("react")>("react");

  return {
    terminalOffered: true,
    Terminal: ({ path }: { path: string }) => {
      useEffect(() => {
        mockTerminalLife.mounts++;

        return () => {
          mockTerminalLife.unmounts++;
        };
      }, []);

      return <T>{`a terminal at ${path}`}</T>;
    },
  };
});

// A control plane that answers what a test stages, and says what it was asked.
function aControlPlane() {
  const asked: { method: string; path: string; body: string }[] = [];
  let ws: Workspace = aWorkspace();
  const staged = new Map<string, { status: number; body: unknown }>();
  // held is a request kept unanswered until the test lets it go.
  const held = new Map<string, Promise<void>>();
  // as runs as a request is sent, before anything of it is answered.
  const as = new Map<string, () => void>();

  const fetchImpl = (async (req: Request) => {
    const url = new URL(req.url);
    const key = `${req.method} ${url.pathname}${url.search}`;
    const hook = as.get(key);
    if (hook) {
      as.delete(key);
      hook();
    }
    asked.push({ method: req.method, path: url.pathname + url.search, body: req.method === "GET" ? "" : await req.text() });
    const gate = held.get(key);
    if (gate) {
      held.delete(key);
      await gate;
    }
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
    unstage: (key: string) => staged.delete(key),
    as: (key: string, hook: () => void) => as.set(key, hook),
    hold: (key: string) => {
      let release = () => {};
      held.set(key, new Promise<void>((r) => (release = r)));

      return () => release();
    },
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

  it("reads a running workspace again every thirty seconds with nothing asked, so its node's closing it and restoring it are said", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "", egress_closed: "", egress_closed_since: "" });
    await mount(cp);
    const reads = () => cp.asked.filter((a) => a.method === "GET").length;
    const mounted = reads();
    expect(screen.queryByText("Network")).toBeNull();

    const closed = "closed by its node: its node could not read what its network rules should be; it reaches nothing until its node can serve its rules again, and is not ended for it";
    cp.set({ egress_closed: closed, egress_closed_since: "2026-12-13T09:30:00Z" });
    // NOT A READ BEFORE THIRTY SECONDS, and one at them.
    await act(async () => jest.advanceTimersByTime(29_999));
    expect(reads()).toBe(mounted);
    await act(async () => jest.advanceTimersByTime(1));
    expect(reads()).toBe(mounted + 1);
    expect(screen.getByText("Network")).toBeTruthy();

    cp.set({ egress_closed: "", egress_closed_since: "" });
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(screen.queryByText("Network")).toBeNull();
  });

  it("keeps the page when a timed read fails, saying it may be out of date, and shows it no longer on a 404", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    await mount(cp);

    cp.stage(`GET ${path}`, 503, { error: { code: "unavailable", message: "the workspace could not be read" } });
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(screen.getByText("fix-login")).toBeTruthy();
    expect(screen.getByText(/could not be read again just now/)).toBeTruthy();

    cp.stage(`GET ${path}`, 404, { error: { code: "not_found", message: "no workspace you may see has that id" } });
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(screen.queryByText("fix-login")).toBeNull();
    expect(screen.getByText(/no workspace you may see has that id/)).toBeTruthy();

    // GONE STAYS GONE: no read on its own after it, so a later failure never shows the old workspace again.
    const after = cp.asked.length;
    cp.stage(`GET ${path}`, 503, { error: { code: "unavailable", message: "the workspace could not be read" } });
    await act(async () => jest.advanceTimersByTime(runningEvery * 2));
    expect(cp.asked.length).toBe(after);
    expect(screen.queryByText("fix-login")).toBeNull();
  });

  it("shows a workspace no longer once a timed read says its reader may not see it (403)", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    await mount(cp);
    cp.stage(`GET ${path}`, 403, { error: { code: "forbidden", message: "you may no longer see it" } });
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(screen.queryByText("fix-login")).toBeNull();
    expect(screen.getByText(/you may no longer see it/)).toBeTruthy();
  });

  it("starts no timed read while an action, or the read after it, is in flight", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    await mount(cp);
    const reads = () => cp.asked.filter((x) => x.method === "GET").length;

    // THE SUSPEND HELD across a timed read's deadline: no read starts.
    const sent = cp.hold(`POST ${path}/suspend`);
    await press("Suspend");
    const before = reads();
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(reads()).toBe(before);

    // ITS OWN READ HELD across the next deadline: still only that one read.
    const followed = cp.hold(`GET ${path}`);
    await act(async () => {
      sent();
    });
    expect(reads()).toBe(before + 1);
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(reads()).toBe(before + 1);
    await act(async () => {
      followed();
    });
  });

  it("counts a denial from a read whose answer another read replaced", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    await mount(cp);

    // A TIMED READ HELD, then an action and its own read answered over it.
    const poll = cp.hold(`GET ${path}`);
    await act(async () => jest.advanceTimersByTime(runningEvery));
    cp.set({ name: "fix-login-later" });
    await press("Suspend");
    expect(screen.getByText("fix-login-later")).toBeTruthy();

    // THE HELD READ ANSWERS 403 after the later one: the page is gone all the same.
    cp.stage(`GET ${path}`, 403, { error: { code: "forbidden", message: "you may no longer see it" } });
    await act(async () => {
      poll();
    });
    expect(screen.queryByText("fix-login-later")).toBeNull();
    expect(screen.getByText(/you may no longer see it/)).toBeTruthy();
  });

  it("reads nothing after an action once a read said the workspace is gone, until asked again", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    await mount(cp);
    const reads = () => cp.asked.filter((x) => x.method === "GET").length;

    const poll = cp.hold(`GET ${path}`);
    await act(async () => jest.advanceTimersByTime(runningEvery));
    const sent = cp.hold(`POST ${path}/suspend`);
    await press("Suspend");
    cp.stage(`GET ${path}`, 404, { error: { code: "not_found", message: "no workspace you may see has that id" } });
    await act(async () => {
      poll();
    });
    expect(screen.getByText(/no workspace you may see has that id/)).toBeTruthy();

    // THE ACTION'S ANSWER COMES AFTER: no read follows it, and none on a timer.
    const before = reads();
    await act(async () => {
      sent();
    });
    await act(async () => jest.advanceTimersByTime(runningEvery * 2));
    expect(reads()).toBe(before);

    // ASKED AGAIN AND DENIED AGAIN, it stays gone, with the way to ask once more.
    await press("Read it again");
    expect(reads()).toBe(before + 1);
    expect(screen.getByRole("button", { name: "Read it again" })).toBeTruthy();

    // ASKED AGAIN AND UNANSWERED, it says so, and shows nothing of the workspace it was denied.
    cp.stage(`GET ${path}`, 503, { error: { code: "unavailable", message: "the workspace could not be read" } });
    await press("Read it again");
    expect(screen.getByText(/the workspace could not be read/)).toBeTruthy();
    expect(screen.queryByText("fix-login")).toBeNull();

    // ASKED AGAIN AND ANSWERED, the page is back on that read's own answer.
    cp.unstage(`GET ${path}`);
    await press("Try again");
    expect(reads()).toBe(before + 3);
    expect(screen.getByText("fix-login")).toBeTruthy();
  });

  it("starts no timed read between an action's send and its render", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    await mount(cp);
    const reads = () => cp.asked.filter((x) => x.method === "GET").length;
    const before = reads();

    // THE DEADLINE PASSES AS THE SUSPEND IS SENT, before React has rendered it busy; counted once all it
    // began has drained, the suspend still unanswered.
    let fired = false;
    cp.as(`POST ${path}/suspend`, () => {
      jest.advanceTimersByTime(runningEvery);
      fired = true;
    });
    const sent = cp.hold(`POST ${path}/suspend`);
    await press("Suspend");
    await act(async () => {});
    expect(fired).toBe(true);
    expect(reads()).toBe(before);
    await act(async () => {
      sent();
    });
  });

  it("asks nothing on its own while another screen covers it", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    await render(<WorkspaceScreen id={aWorkspace().id} api={cp.api} ask={(call) => answer(call)} open={jest.fn()} active={false} />);
    await screen.findByText("fix-login");
    const reads = cp.asked.length;
    await act(async () => jest.advanceTimersByTime(runningEvery * 3));
    expect(cp.asked.length).toBe(reads);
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

describe("an open terminal on a workspace's page", () => {
  it("is kept open when the read after an action could not be made", async () => {
    mockTerminalLife.mounts = 0;
    mockTerminalLife.unmounts = 0;
    const cp = aControlPlane();
    cp.stage(`GET ${path}/terminal`, 200, { attach: `${path}/attach` });
    await mount(cp);
    await press("Open a terminal");
    expect(await screen.findByText(`a terminal at ${path}/attach`)).toBeTruthy();

    // THE ACTION IS ANSWERED, AND THE READ AFTER IT IS NOT.
    cp.stage(`POST ${path}/agent/start`, 202, { request: "r-1" });
    cp.stage(`GET ${path}`, 503, { error: { code: "unavailable", message: "could not be read just now" } });
    const reads = cp.asked.filter((x) => x.method === "GET" && x.path === path).length;
    await press("Start the agent");

    expect(cp.asked.filter((x) => x.method === "GET" && x.path === path).length).toBe(reads + 1);
    expect(screen.getByText(/could not be read again just now/)).toBeTruthy();
    expect(screen.getByText(`a terminal at ${path}/attach`)).toBeTruthy();
    expect(mockTerminalLife).toEqual({ mounts: 1, unmounts: 0 });
  });

  it("asks again when the workspace moved as it was asked", async () => {
    const cp = aControlPlane();
    cp.stage(`GET ${path}/terminal`, 409, {
      error: { code: "conflict", message: "the workspace moved while its terminal opened; try again" },
    });
    await mount(cp);
    await press("Open a terminal");
    expect(screen.getByText("the workspace moved while its terminal opened; try again")).toBeTruthy();

    cp.stage(`GET ${path}/terminal`, 200, { attach: `${path}/attach` });
    await press("Ask again");
    expect(await screen.findByText(`a terminal at ${path}/attach`)).toBeTruthy();
  });
});

describe("a workspace's page after a failed read", () => {
  it("reads a stale page again on its own, whatever state it showed", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "suspended", request: "" });
    await mount(cp);
    cp.stage(`GET ${path}`, 503, { error: { code: "unavailable", message: "could not be read just now" } });
    await press("Resume");
    expect(screen.getByText(/could not be read again just now/)).toBeTruthy();

    cp.unstage(`GET ${path}`);
    cp.set({ state: "resuming", request: "resume" });
    const reads = cp.asked.filter((x) => x.method === "GET" && x.path === path).length;
    await act(async () => jest.advanceTimersByTime(runningEvery));
    expect(cp.asked.filter((x) => x.method === "GET" && x.path === path).length).toBeGreaterThan(reads);
    expect(screen.queryByText(/could not be read again just now/)).toBeNull();
  });

  it("opens no fork once a read said the workspace may no longer be seen", async () => {
    jest.useFakeTimers();
    const cp = aControlPlane();
    cp.set({ state: "running", request: "" });
    cp.stage(`POST ${path}/fork`, 202, aWorkspace({ id: "fffffffffffffffffffffffffffffff1", name: "fix-2" }));
    const open = await mount(cp);

    // A TIMED READ IS IN FLIGHT AS THE FORK IS ASKED, and says the workspace is gone before the fork's
    // answer comes.
    const poll = cp.hold(`GET ${path}`);
    await act(async () => jest.advanceTimersByTime(runningEvery));
    await press("Fork");
    await fireEvent.changeText(screen.getByLabelText("Name"), "fix-2");
    const sent = cp.hold(`POST ${path}/fork`);
    await press("Fork it");
    cp.stage(`GET ${path}`, 404, { error: { code: "not_found", message: "no workspace you may see has that id" } });
    await act(async () => {
      poll();
    });
    expect(screen.getByText(/no workspace you may see has that id/)).toBeTruthy();

    await act(async () => {
      sent();
    });
    expect(open).not.toHaveBeenCalled();
    expect(screen.getByText(/no workspace you may see has that id/)).toBeTruthy();
  });
});

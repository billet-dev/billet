import { fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import { notes, since, WorkspaceView, type WorkspaceActions } from "../src/screens/workspace";
import type { Workspace } from "../src/workspaces/words";
import { aWorkspace } from "./fixtures";

function actions(): WorkspaceActions & { [k: string]: jest.Mock } {
  return {
    onSuspend: jest.fn(),
    onResume: jest.fn(),
    onFork: jest.fn(),
    onRemove: jest.fn(),
    onStartAgent: jest.fn(),
    onGiveTask: jest.fn(),
    onConfirmTask: jest.fn(),
    onDiscardTask: jest.fn(),
    onShare: jest.fn(),
    onUnshare: jest.fn(),
  };
}

async function view(ws = aWorkspace(), over: Partial<Parameters<typeof WorkspaceView>[0]> = {}) {
  const a = actions();
  await render(
    <WorkspaceView ws={ws} busy="" refusal={null} offerDiscard={false} startOutcome="" actions={a} {...over} />,
  );

  return a;
}

const button = (name: string) => screen.queryByRole("button", { name });

describe("a workspace's screen", () => {
  it("offers its owner every ask of a running workspace, and asks each", async () => {
    const a = await view();

    for (const name of ["Start the agent", "Restart the agent", "Suspend", "Fork", "Remove"]) {
      expect(button(name)).toBeTruthy();
    }
    expect(button("Resume")).toBeNull();

    await fireEvent.press(button("Suspend")!);
    await fireEvent.press(button("Remove")!);
    expect(a.onRemove).not.toHaveBeenCalled();
    await fireEvent.press(button("Press again to remove")!);
    await fireEvent.press(button("Restart the agent")!);
    expect(a.onSuspend).toHaveBeenCalledTimes(1);
    expect(a.onRemove).toHaveBeenCalledWith(false);
    expect(a.onStartAgent).toHaveBeenCalledWith(true);
    await fireEvent.press(button("Start the agent")!);
    expect(a.onStartAgent).toHaveBeenLastCalledWith(false);
  });

  it("offers a suspended workspace's owner its resume, and no ask of a running one", async () => {
    const a = await view(aWorkspace({ state: "suspended" }));

    expect(button("Suspend")).toBeNull();
    expect(button("Start the agent")).toBeNull();
    await fireEvent.press(button("Resume")!);
    expect(a.onResume).toHaveBeenCalledTimes(1);
  });

  it("offers a collaborator the agent alone, and a viewer nothing", async () => {
    await view(aWorkspace({ role: "collaborator" }));
    expect(button("Start the agent")).toBeTruthy();
    for (const name of ["Suspend", "Fork", "Remove", "Give the agent a task"]) {
      expect(button(name)).toBeNull();
    }
    await screen.unmount();

    await view(aWorkspace({ role: "viewer" }));
    for (const name of ["Start the agent", "Suspend", "Fork", "Remove"]) {
      expect(button(name)).toBeNull();
    }
    expect(screen.getByText("octocat (you are a viewer)")).toBeTruthy();
  });

  it("offers to discard only after a removal was refused, saying what it deletes", async () => {
    const refusal = new Refusal(409, "conflict", 'its checkout holds changes not committed: "a.go"');
    const a = await view(aWorkspace(), { refusal, offerDiscard: true });

    expect(screen.getByText('its checkout holds changes not committed: "a.go"')).toBeTruthy();
    expect(screen.getByText(/nothing can bring it back/)).toBeTruthy();
    expect(button("Remove")).toBeNull();
    await fireEvent.press(button("Discard and remove")!);
    expect(a.onRemove).not.toHaveBeenCalled();
    await fireEvent.press(button("Press again to discard its work")!);
    expect(a.onRemove).toHaveBeenCalledWith(true);
  });

  it("opens its previews while it runs, and only says where they are otherwise", async () => {
    await view();
    expect(screen.getByRole("link", { name: "Port 3000" }).props.href).toBe(
      "https://p3000-0123456789abcdef0123456789abcdef.previews.example.net",
    );
    await screen.unmount();

    await view(aWorkspace({ state: "suspended" }));
    expect(screen.queryByRole("link", { name: "Port 3000" })).toBeNull();
    expect(screen.getByText("Its previews are served while it runs.")).toBeTruthy();
  });

  it("labels its agent as its guest's report, and links its pull requests as a search", async () => {
    await view(aWorkspace({ ref: "fix/login", agent: { read: "read", reported_by: "guest", session: "up", state: "working" } }));

    expect(screen.getByText("Agent (as its guest reports it)")).toBeTruthy();
    expect(screen.getByText("running, working")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Search GitHub for fix/login's pull requests" }).props.href).toBe(
      "https://github.com/acme/web/pulls?q=is%3Apr%20head%3Afix%2Flogin",
    );
  });

  it("tells its owner what their home's storage did, as its guest reports it, and nothing otherwise", async () => {
    const at = "2026-12-23T15:02:54Z";

    await view(aWorkspace({ home_storage: { read: "read", reported_by: "guest", state: "not_answering", at } }));
    expect(screen.getByText("Home storage (as its guest reports it)")).toBeTruthy();
    expect(
      screen.getByText(
        "Your home storage isn't answering. Work that needs it is paused and will go on when it's back.",
      ),
    ).toBeTruthy();
    await screen.unmount();

    await view(aWorkspace({ home_storage: { read: "read", reported_by: "guest", state: "reconnected", at } }));
    expect(
      screen.getByText(
        `Your home storage reconnected at ${new Date(at).toLocaleString()}. The last few seconds of work may be ` +
          "missing. If the agent reports file errors, restart it. If it asks you to sign in, do that.",
      ),
    ).toBeTruthy();
    await screen.unmount();

    for (const home_storage of [
      undefined,
      { read: "read", reported_by: "guest", state: "answering" } as const,
      { read: "unknown", reported_by: "guest", why: "node_too_old" } as const,
    ]) {
      await view(aWorkspace({ home_storage }));
      expect(screen.queryByText("Home storage (as its guest reports it)")).toBeNull();
      await screen.unmount();
    }
  });

  it("forks under the name and branch given", async () => {
    const a = await view();

    await fireEvent.press(button("Fork")!);
    await fireEvent.changeText(screen.getByLabelText("Name"), " fix-login-2 ");
    await fireEvent.changeText(screen.getByLabelText("Branch (optional)"), "");
    await fireEvent.press(button("Fork it")!);
    expect(a.onFork).toHaveBeenCalledWith("fix-login-2", "");
  });

  it("says each refusal the API recorded on it in its words", async () => {
    await view(aWorkspace({ token_refusal: "GitHub refused its owner", recovery: "its VMM was lost" }));

    expect(screen.getByText("GitHub refused its owner")).toBeTruthy();
    expect(screen.getByText("its VMM was lost")).toBeTruthy();
  });

  it("says what its start waits for, its node's closing it and its last suspend's refusal, each under its own label with when it began", async () => {
    const waitAt = "2026-12-13T09:30:00Z";
    const closedAt = "2026-12-13T11:45:00Z";
    // THE CONTROLLER'S OWN WORDS (internal/workspacectl's startWaitingWords, internal/workspace's
    // EgressRecordUnread), as the API answers them.
    const wait = "its host has not taken it, which happens while the host has no room for its scratch or takes no work; it is asked again, less often, and never given up";
    const closed = "closed by its node: its node could not read what its network rules should be; it reaches nothing until its node can serve its rules again, and is not ended for it";
    const refused = "its host no longer suspends a workspace; ask again once it does";

    // A RESUMING WORKSPACE WAITS; a running one may be closed and refused a suspend: never both at once.
    expect(notes(aWorkspace({ state: "resuming", start_waiting: wait, start_waiting_since: waitAt }))).toEqual([
      ["Waiting to start", `${wait} (since ${new Date(waitAt).toLocaleString()})`],
    ]);
    expect(
      notes(aWorkspace({ state: "running", egress_closed: closed, egress_closed_since: closedAt, suspend_refusal: refused })),
    ).toEqual([
      ["Network", `${closed} (since ${new Date(closedAt).toLocaleString()})`],
      ["Last suspend", refused],
    ]);

    await view(aWorkspace({ state: "resuming", start_waiting: wait, start_waiting_since: waitAt }));
    expect(screen.getByText("Waiting to start")).toBeTruthy();
    expect(screen.getByText(`${wait} (since ${new Date(waitAt).toLocaleString()})`)).toBeTruthy();
    await screen.unmount();

    await view(aWorkspace({ state: "running", egress_closed: closed, egress_closed_since: closedAt, suspend_refusal: refused }));
    expect(screen.getByText("Network")).toBeTruthy();
    expect(screen.getByText(`${closed} (since ${new Date(closedAt).toLocaleString()})`)).toBeTruthy();
    expect(screen.getByText("Last suspend")).toBeTruthy();
    expect(screen.queryByText("Waiting to start")).toBeNull();
  });

  it("says nothing of a wait, a closure or a refusal the API did not record, and words without a time alone", () => {
    expect(notes(aWorkspace({}))).toEqual([]);
    expect(since("held", undefined)).toBe("held");
    expect(since(undefined, "2026-12-13T09:30:00Z")).toBeUndefined();
  });

  it("gives its owner's task in the mode chosen, interrupting only when asked", async () => {
    const a = await view();

    await fireEvent.press(button("Give the agent a task")!);
    expect(button("Give it the task")).toBeTruthy();
    await fireEvent.press(button("Give it the task")!);
    expect(a.onGiveTask).not.toHaveBeenCalled();

    await fireEvent.changeText(screen.getByLabelText("Task"), "Fix the flaky test.\n");
    await fireEvent.press(button("acceptEdits")!);
    await fireEvent.press(button("Give it the task")!);
    expect(a.onGiveTask).toHaveBeenLastCalledWith("Fix the flaky test.\n", "acceptEdits", false);

    await fireEvent.press(button("Give the agent a task")!);
    await fireEvent.changeText(screen.getByLabelText("Task"), "Stop and do this.");
    await fireEvent.press(button("Interrupt what it is doing")!);
    await fireEvent.press(button("Give it the task")!);
    expect(a.onGiveTask).toHaveBeenLastCalledWith("Stop and do this.", "acceptEdits", true);
  });

  it("says plainly that a task a crash cut short is not continued", async () => {
    await view(aWorkspace({ agent: { read: "read", reported_by: "guest", session: "up", state: "none", restarts: 1 } }));
    expect(screen.getByText(/is not continued/)).toBeTruthy();
    await screen.unmount();

    await view(aWorkspace({ agent: { read: "read", reported_by: "guest", session: "up", state: "none" } }));
    expect(screen.queryByText(/is not continued/)).toBeNull();
    await screen.unmount();

    // LEFT EXITED BY A CRASH, never said to be started again.
    await view(
      aWorkspace({ agent: { read: "read", reported_by: "guest", session: "exited", state: "none", exit: "crashed" } }),
    );
    expect(screen.getByText(/crashed and was not started again/)).toBeTruthy();
    expect(screen.queryByText(/was started again/)).toBeNull();
    await screen.unmount();

    // A COLLABORATOR GIVES NO TASK, and is told nothing of one.
    await view(
      aWorkspace({
        role: "collaborator",
        agent: { read: "read", reported_by: "guest", session: "up", state: "none", restarts: 1 },
      }),
    );
    expect(screen.getByText(/was started again after a crash/)).toBeTruthy();
    expect(screen.queryByText(/is not continued/)).toBeNull();
  });

  const waitingTask = {
    id: "ab".repeat(16),
    prompt: "Fix the flaky test.",
    permission_mode: "auto" as const,
    asked_by: "Claude Desktop",
    asked_at: "2026-12-06T10:00:00Z",
    state: "waiting" as const,
  };

  it("shows its owner an MCP client's task in the client's words, and asks it only on their confirm", async () => {
    const a = await view(aWorkspace({ waiting_task: waitingTask }));

    expect(screen.getByText("Fix the flaky test.")).toBeTruthy();
    expect(screen.getByText(/calls itself "Claude Desktop"/)).toBeTruthy();

    await fireEvent.press(button("Confirm the task")!);
    expect(a.onConfirmTask).toHaveBeenCalledWith(waitingTask.id, false);

    await fireEvent.press(button("Discard the task")!);
    expect(a.onDiscardTask).not.toHaveBeenCalled();
    await fireEvent.press(button("Press again to discard")!);
    expect(a.onDiscardTask).toHaveBeenCalledWith(waitingTask.id);
  });

  it("asks its owner to confirm only a task that waits, and offers no action for any other", async () => {
    for (const state of ["delivering", "delivered"] as const) {
      await view(aWorkspace({ waiting_task: { ...waitingTask, state } }));

      expect(screen.queryByText("A task waiting for you")).toBeNull();
      expect(screen.getByText("A task an MCP client asked")).toBeTruthy();
      expect(screen.queryByText(/Nothing is asked of the agent until you confirm it here/)).toBeNull();
      expect(button("Confirm the task")).toBeFalsy();
      expect(button("Discard the task")).toBeFalsy();
    }
  });

  it("shows a collaborator nothing of a task an MCP client asked", async () => {
    await view(aWorkspace({ role: "collaborator", waiting_task: waitingTask }));

    expect(screen.queryByText("Fix the flaky test.")).toBeNull();
    expect(button("Confirm the task")).toBeNull();
  });
});

describe("a waiting task's controls", () => {
  it("carry nothing armed for one task to the next a read shows", async () => {
    const task = (id: string) => ({
      id,
      prompt: `do ${id}`,
      asked_by: "client",
      asked_at: "2026-12-13T09:30:00Z",
      permission_mode: "auto",
      state: "waiting",
    });
    const a = actions();
    const ws = aWorkspace({ state: "running", waiting_task: task("t-1") as Workspace["waiting_task"] });
    const { rerender } = await render(<WorkspaceView ws={ws} busy="" refusal={null} offerDiscard={false} startOutcome="" actions={a} />);
    await fireEvent.press(screen.getByRole("button", { name: "Discard the task" }));
    expect(screen.getByRole("button", { name: "Press again to discard" })).toBeTruthy();

    await rerender(
      <WorkspaceView
        ws={{ ...ws, waiting_task: task("t-2") as Workspace["waiting_task"] }}
        busy=""
        refusal={null}
        offerDiscard={false}
        startOutcome=""
        actions={a}
      />,
    );
    expect(screen.queryByRole("button", { name: "Press again to discard" })).toBeNull();
    await fireEvent.press(screen.getByRole("button", { name: "Discard the task" }));
    expect(a.onDiscardTask).not.toHaveBeenCalled();
  });

  it("send an interrupt chosen for one task with that task alone", async () => {
    const task = (id: string) => ({
      id,
      prompt: `do ${id}`,
      asked_by: "client",
      asked_at: "2026-12-13T09:30:00Z",
      permission_mode: "auto",
      state: "waiting",
    });
    const a = actions();
    const ws = aWorkspace({ state: "running", waiting_task: task("t-1") as Workspace["waiting_task"] });
    const { rerender } = await render(<WorkspaceView ws={ws} busy="" refusal={null} offerDiscard={false} startOutcome="" actions={a} />);
    await fireEvent.press(screen.getByRole("button", { name: "Interrupt what it is doing" }));
    await fireEvent.press(screen.getByRole("button", { name: "Confirm the task" }));
    expect(a.onConfirmTask).toHaveBeenCalledWith("t-1", true);
    await fireEvent.press(screen.getByRole("button", { name: "Interrupt what it is doing" }));

    await rerender(
      <WorkspaceView
        ws={{ ...ws, waiting_task: task("t-2") as Workspace["waiting_task"] }}
        busy=""
        refusal={null}
        offerDiscard={false}
        startOutcome=""
        actions={a}
      />,
    );
    await fireEvent.press(screen.getByRole("button", { name: "Confirm the task" }));
    expect(a.onConfirmTask).toHaveBeenCalledWith("t-2", false);
  });
});

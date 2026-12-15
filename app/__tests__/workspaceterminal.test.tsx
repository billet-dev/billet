import { fireEvent, render, screen } from "@testing-library/react-native";
import { useEffect } from "react";
import { Text } from "react-native";

import { answer, newApi } from "../src/api/client";
import { WorkspaceView, type WorkspaceActions } from "../src/screens/workspace";
import { WorkspaceTerminalView } from "../src/screens/workspaceterminal";
import { aWorkspace } from "./fixtures";

// THE BROWSER'S TERMINAL, AS A STUB that says where it was opened: xterm draws only in a browser.
jest.mock("../src/ui/terminal", () => ({
  terminalOffered: true,
  Terminal: ({ path }: { path: string }) => {
    const { Text: T } = jest.requireActual<typeof import("react-native")>("react-native");

    return <T>{`a terminal at ${path}`}</T>;
  },
}));

const id = "0123456789abcdef0123456789abcdef";

// A control plane answering the terminal's preflight, counting its asks.
function aControlPlane(status: number, body: unknown) {
  const asked: string[] = [];
  const fetchImpl = (async (req: Request) => {
    asked.push(new URL(req.url).pathname);

    return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return { asked, api: newApi("https://billet.example.com", fetchImpl) };
}

function actions(): WorkspaceActions {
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

describe("a workspace's terminal", () => {
  it("asks the API only when the person asks for one, then opens it where the API says", async () => {
    const cp = aControlPlane(200, { attach: `/api/v1/workspaces/${id}/attach` });
    await render(<WorkspaceTerminalView id={id} api={cp.api} ask={(c) => answer(c)} />);
    expect(cp.asked).toEqual([]);

    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText(`a terminal at /api/v1/workspaces/${id}/attach`)).toBeTruthy();
    expect(cp.asked).toEqual([`/api/v1/workspaces/${id}/terminal`]);
  });

  it("says the API's refusal in its words, and a deployment that offers none says no more", async () => {
    const refused = aControlPlane(409, { error: { code: "conflict", message: "the workspace is not running" } });
    await render(<WorkspaceTerminalView id={id} api={refused.api} ask={(c) => answer(c)} />);
    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("the workspace is not running")).toBeTruthy();

    const none = aControlPlane(501, {
      error: { code: "not_offered", message: "this deployment offers no terminal in a workspace" },
    });
    await render(<WorkspaceTerminalView id={id} api={none.api} ask={(c) => answer(c)} />);
    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("this deployment offers no terminal in a workspace")).toBeTruthy();
    // SAID PLAINLY, never as a refusal to act on.
    expect(screen.queryByText("Refused")).toBeNull();
    expect(screen.queryByText("Not offered")).toBeNull();
    expect(screen.queryByText("Try again")).toBeNull();

    const unsure = aControlPlane(503, { error: { code: "unavailable", message: "could not be told just now; try again" } });
    await render(<WorkspaceTerminalView id={id} api={unsure.api} ask={(c) => answer(c)} />);
    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("Could not tell")).toBeTruthy();
    await fireEvent.press(screen.getByText("Try again"));
    expect(unsure.asked.length).toBe(2);
  });

  it("asks again after a refusal for asking too often, when the person asks", async () => {
    let status = 429;
    const asked: string[] = [];
    const fetchImpl = (async (req: Request) => {
      asked.push(new URL(req.url).pathname);
      const body =
        status === 429
          ? { error: { code: "too_many_requests", message: "you asked about terminals too often; try again in a minute" } }
          : { attach: `/api/v1/workspaces/${id}/attach` };

      return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
    const api = newApi("https://billet.example.com", fetchImpl);
    await render(<WorkspaceTerminalView id={id} api={api} ask={(c) => answer(c)} />);
    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("you asked about terminals too often; try again in a minute")).toBeTruthy();

    status = 200;
    await fireEvent.press(screen.getByText("Ask again"));
    expect(await screen.findByText(`a terminal at /api/v1/workspaces/${id}/attach`)).toBeTruthy();
    expect(asked.length).toBe(2);
  });
});

describe("a workspace's page offers its terminal", () => {
  const page = (ws = aWorkspace(), terminal = <Text>the terminal</Text>) => (
    <WorkspaceView ws={ws} busy="" refusal={null} offerDiscard={false} startOutcome="" actions={actions()} terminal={terminal} />
  );

  it("to its owner and a collaborator while it runs, and to nobody else", async () => {
    for (const role of ["owner", "collaborator"] as const) {
      await render(page(aWorkspace({ role })));
      expect(screen.getByText("the terminal")).toBeTruthy();
    }
    await render(page(aWorkspace({ role: "viewer" })));
    expect(screen.queryByText("the terminal")).toBeNull();
    await render(page(aWorkspace({ state: "suspended" })));
    expect(screen.queryByText("the terminal")).toBeNull();
  });

  it("keeps an open terminal mounted across a read that changes what is shown above it", async () => {
    let mounts = 0;
    function Counted() {
      useEffect(() => {
        mounts++;
      }, []);

      return <Text>the terminal</Text>;
    }
    const counted = <Counted />;
    const shown = await render(page(aWorkspace(), counted));
    // A READ THAT ADDS A NOTE, AN AGENT AND A WAITING TASK above the terminal, as a timed read might.
    await shown.rerender(
      page(
        aWorkspace({
          token_refusal: "GitHub refused its owner",
          agent: { read: "read", reported_by: "guest", session: "up", state: "working" },
        }),
        counted,
      ),
    );
    expect(screen.getByText("the terminal")).toBeTruthy();
    expect(mounts).toBe(1);
  });
});

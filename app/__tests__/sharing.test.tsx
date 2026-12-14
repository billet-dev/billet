import { fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { SharingView } from "../src/screens/sharing";
import { WorkspaceView, type WorkspaceActions } from "../src/screens/workspace";
import { WorkspaceScreen } from "../src/screens/workspacescreen";
import { shareNotice } from "../src/workspaces/sharenotice";
import { aWorkspace } from "./fixtures";

const button = (name: string) => screen.getByRole("button", { name });

const octo = { grantee: "person", login: "octo", github_id: 42, role: "viewer", granted_at: "", granted_by: "", updated_at: "" };
const everyone = { grantee: "writers", role: "collaborator", granted_at: "", granted_by: "", updated_at: "" };

describe("a workspace's sharing", () => {
  it("lists who it is shared with, and revokes each by GitHub's id or as the writers' share, once confirmed", async () => {
    const onUnshare = jest.fn();
    await render(
      <SharingView shares={[octo, everyone]} repository="acme/web" busy={false} onShare={jest.fn()} onUnshare={onUnshare} />,
    );
    expect(screen.getByText("octo, as viewer")).toBeTruthy();
    expect(screen.getByText("Everyone who may write acme/web, as collaborator")).toBeTruthy();

    await fireEvent.press(screen.getAllByRole("button", { name: "Stop sharing" })[0]!);
    expect(onUnshare).not.toHaveBeenCalled();
    await fireEvent.press(button("Press again to stop sharing"));
    expect(onUnshare).toHaveBeenCalledWith({ githubID: 42 });

    await fireEvent.press(screen.getAllByRole("button", { name: "Stop sharing" })[1]!);
    await fireEvent.press(button("Press again to stop sharing"));
    expect(onUnshare).toHaveBeenLastCalledWith({ writers: true });
  });

  it("shares with a person as a viewer with nothing to acknowledge", async () => {
    const onShare = jest.fn();
    await render(<SharingView shares={[]} repository="acme/web" busy={false} onShare={onShare} onUnshare={jest.fn()} />);
    expect(screen.getByText("Shared with nobody.")).toBeTruthy();
    expect(screen.queryByText(shareNotice)).toBeNull();

    await fireEvent.changeText(screen.getByLabelText("GitHub login"), " octo ");
    await fireEvent.press(button("Share"));
    expect(onShare).toHaveBeenCalledWith({ login: "octo", role: "viewer", acknowledge: false });
  });

  it("says what a collaborator reaches, and shares as one only once its owner says they understand", async () => {
    const onShare = jest.fn();
    await render(<SharingView shares={[]} repository="acme/web" busy={false} onShare={onShare} onUnshare={jest.fn()} />);
    await fireEvent.changeText(screen.getByLabelText("GitHub login"), "octo");
    await fireEvent.press(button("collaborator"));
    expect(screen.getByText(shareNotice)).toBeTruthy();

    await fireEvent.press(button("Share"));
    expect(onShare).not.toHaveBeenCalled();

    await fireEvent.press(button("I understand"));
    await fireEvent.press(button("Share"));
    expect(onShare).toHaveBeenCalledWith({ login: "octo", role: "collaborator", acknowledge: true });

    // ANOTHER SHARE ASKS AGAIN: the acknowledgement is for the one it was given for.
    onShare.mockClear();
    await fireEvent.press(button("Share"));
    expect(onShare).not.toHaveBeenCalled();
  });

  it("shares with everyone who may write its repository, naming nobody", async () => {
    const onShare = jest.fn();
    await render(<SharingView shares={[]} repository="acme/web" busy={false} onShare={onShare} onUnshare={jest.fn()} />);
    await fireEvent.press(button("everyone who may write it"));
    expect(screen.queryByLabelText("GitHub login")).toBeNull();
    await fireEvent.press(button("Share"));
    expect(onShare).toHaveBeenCalledWith({ writers: true, role: "viewer", acknowledge: false });
  });
});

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

describe("a workspace's page offers sharing", () => {
  it("to its owner alone, while it is not ended", async () => {
    const page = (role: string, state = "running") => (
      <WorkspaceView ws={aWorkspace({ role, state })} busy="" refusal={null} offerDiscard={false} startOutcome="" actions={actions()} />
    );
    await render(page("owner"));
    expect(screen.getByText("Sharing")).toBeTruthy();
    for (const role of ["collaborator", "viewer"]) {
      await render(page(role));
      expect(screen.queryByText("Sharing")).toBeNull();
    }
    await render(page("owner", "destroyed"));
    expect(screen.queryByText("Sharing")).toBeNull();
  });
});

describe("a workspace's screen shares through the API", () => {
  it("asks a share with its acknowledgement, and a revocation by GitHub's id", async () => {
    const asked: { method: string; path: string; body: string }[] = [];
    const ws = aWorkspace({ shares: [octo] });
    const fetchImpl = (async (req: Request) => {
      const url = new URL(req.url);
      asked.push({ method: req.method, path: url.pathname + url.search, body: req.method === "GET" ? "" : await req.text() });

      return new Response(JSON.stringify(ws), { status: 200, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
    const api = newApi("https://billet.example.com", fetchImpl, () => "__Host-billet-csrf=tok");
    await render(<WorkspaceScreen id={ws.id} api={api} ask={(c) => answer(c)} open={jest.fn()} />);
    await screen.findByText("fix-login");

    await fireEvent.changeText(screen.getByLabelText("GitHub login"), "hubot");
    await fireEvent.press(button("collaborator"));
    await fireEvent.press(button("I understand"));
    await fireEvent.press(button("Share"));
    const put = asked.find((a) => a.method === "PUT");
    expect(put?.path).toBe(`/api/v1/workspaces/${ws.id}/shares`);
    expect(JSON.parse(put?.body ?? "{}")).toEqual({ role: "collaborator", login: "hubot", acknowledge_owner_access: true });

    await fireEvent.press(button("Stop sharing"));
    await fireEvent.press(button("Press again to stop sharing"));
    await screen.findByText("fix-login");
    expect(asked.find((a) => a.method === "DELETE")?.path).toBe(`/api/v1/workspaces/${ws.id}/shares?github_id=42`);
  });
});

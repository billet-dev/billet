import { fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { SharingView } from "../src/screens/sharing";
import { WorkspaceView, type WorkspaceActions } from "../src/screens/workspace";
import type { Workspace } from "../src/workspaces/words";
import { WorkspaceScreen } from "../src/screens/workspacescreen";
import notice from "../src/workspaces/sharenotice.json";
import { aWorkspace } from "./fixtures";

const button = (name: string) => screen.getByRole("button", { name });

const octo = { grantee: "person", login: "octo", github_id: 42, role: "viewer", granted_at: "", granted_by: "", updated_at: "" } as const;
const everyone = { grantee: "writers", role: "collaborator", granted_at: "", granted_by: "", updated_at: "" } as const;

describe("a workspace's sharing", () => {
  it("lists who it is shared with, and revokes each by GitHub's id or as the writers' share, once confirmed", async () => {
    const onUnshare = jest.fn();
    await render(
      <SharingView shares={[octo, everyone]} repository="acme/web" busy={false} onShare={jest.fn()} onUnshare={onUnshare} />,
    );
    // A PERSON BY THE LOGIN IT WAS MADE FOR AND THE GITHUB ID THAT DECIDES.
    expect(screen.getByText("octo (GitHub id 42), as viewer")).toBeTruthy();
    expect(screen.getByText("Everyone who may write acme/web, as collaborator")).toBeTruthy();

    await fireEvent.press(screen.getAllByRole("button", { name: "Stop sharing" })[0]!);
    expect(onUnshare).not.toHaveBeenCalled();
    await fireEvent.press(button("Press again to stop sharing with octo (GitHub id 42)"));
    expect(onUnshare).toHaveBeenCalledWith({ githubID: 42 });

    await fireEvent.press(screen.getAllByRole("button", { name: "Stop sharing" })[1]!);
    await fireEvent.press(button("Press again to stop sharing with Everyone who may write acme/web"));
    expect(onUnshare).toHaveBeenLastCalledWith({ writers: true });
  });

  it("offers no revocation of a person's share whose GitHub id it cannot ask exactly", async () => {
    for (const id of [undefined, 0, 9007199254740993]) {
      await render(
        <SharingView
          shares={[{ ...octo, github_id: id }]}
          repository="acme/web"
          busy={false}
          onShare={jest.fn()}
          onUnshare={jest.fn()}
        />,
      );
      expect(screen.queryByRole("button", { name: "Stop sharing" })).toBeNull();
      expect(screen.getByText(/billet ws unshare --github-id/)).toBeTruthy();
      // NO ROUNDED ID IS SHOWN, which would name another account.
      expect(screen.queryByText(/9007199254740992/)).toBeNull();
      expect(screen.getByText("octo (GitHub id not shown here), as viewer")).toBeTruthy();
    }
  });

  it("shares with a person as a viewer with nothing to acknowledge", async () => {
    const onShare = jest.fn();
    await render(<SharingView shares={[]} repository="acme/web" busy={false} onShare={onShare} onUnshare={jest.fn()} />);
    expect(screen.getByText("Shared with nobody.")).toBeTruthy();
    expect(screen.queryByText(notice)).toBeNull();

    await fireEvent.changeText(screen.getByLabelText("GitHub login"), " octo ");
    await fireEvent.press(button("Share"));
    expect(onShare).toHaveBeenCalledWith({ login: "octo", role: "viewer", acknowledge: false });
  });

  it("says what a collaborator reaches, and shares as one only once its owner says they understand", async () => {
    const onShare = jest.fn();
    await render(<SharingView shares={[]} repository="acme/web" busy={false} onShare={onShare} onUnshare={jest.fn()} />);
    await fireEvent.changeText(screen.getByLabelText("GitHub login"), "octo");
    await fireEvent.press(button("collaborator"));
    expect(screen.getByText(notice)).toBeTruthy();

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

  it("asks the acknowledgement again for a new recipient, a person's or the writers'", async () => {
    const onShare = jest.fn();
    await render(<SharingView shares={[]} repository="acme/web" busy={false} onShare={onShare} onUnshare={jest.fn()} />);
    await fireEvent.press(button("collaborator"));
    // NOBODY NAMED YET: nothing to acknowledge.
    expect(screen.getByRole("button", { name: "I understand" }).props.accessibilityState?.disabled ??
      screen.getByRole("button", { name: "I understand" }).props["aria-disabled"]).toBeTruthy();

    await fireEvent.changeText(screen.getByLabelText("GitHub login"), "octo");
    await fireEvent.press(button("I understand"));
    await fireEvent.changeText(screen.getByLabelText("GitHub login"), "mallory");
    await fireEvent.press(button("Share"));
    expect(onShare).not.toHaveBeenCalled();

    await fireEvent.press(button("I understand"));
    await fireEvent.press(button("everyone who may write it"));
    await fireEvent.press(button("Share"));
    expect(onShare).not.toHaveBeenCalled();

    await fireEvent.press(button("I understand"));
    await fireEvent.press(button("Share"));
    expect(onShare).toHaveBeenCalledWith({ writers: true, role: "collaborator", acknowledge: true });
  });

  it("asks the acknowledgement again after the role changes and changes back", async () => {
    const onShare = jest.fn();
    await render(<SharingView shares={[]} repository="acme/web" busy={false} onShare={onShare} onUnshare={jest.fn()} />);
    await fireEvent.changeText(screen.getByLabelText("GitHub login"), "octo");
    await fireEvent.press(button("collaborator"));
    await fireEvent.press(button("I understand"));
    await fireEvent.press(button("viewer"));
    await fireEvent.press(button("collaborator"));
    await fireEvent.press(button("Share"));
    expect(onShare).not.toHaveBeenCalled();

    await fireEvent.press(button("I understand"));
    await fireEvent.press(button("Share"));
    expect(onShare).toHaveBeenCalledTimes(1);
    expect(onShare).toHaveBeenCalledWith({ login: "octo", role: "collaborator", acknowledge: true });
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
    const page = (role: Workspace["role"], state: Workspace["state"] = "running") => (
      <WorkspaceView ws={aWorkspace({ role, state })} busy="" refusal={null} offerDiscard={false} startOutcome="" actions={actions()} />
    );
    await render(page("owner"));
    expect(screen.getByText("Sharing")).toBeTruthy();
    for (const role of ["collaborator", "viewer"] as const) {
      await render(page(role));
      expect(screen.queryByText("Sharing")).toBeNull();
    }
    await render(page("owner", "destroyed"));
    expect(screen.queryByText("Sharing")).toBeNull();
  });
});

describe("a workspace's screen shares through the API", () => {
  function aControlPlane() {
    const asked: { method: string; path: string; body: string }[] = [];
    let ws = aWorkspace({ shares: [octo, everyone] });
    let putAnswer: { status: number; body: unknown } | undefined;
    const fetchImpl = (async (req: Request) => {
      const url = new URL(req.url);
      asked.push({ method: req.method, path: url.pathname + url.search, body: req.method === "GET" ? "" : await req.text() });
      const json = (status: number, body: unknown) =>
        new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
      if (req.method === "PUT") {
        if (putAnswer) {
          return json(putAnswer.status, putAnswer.body);
        }
        ws = { ...ws, shares: [...(ws.shares ?? []), { ...octo, login: "hubot", github_id: 77, role: "collaborator" }] };

        return json(200, { workspace: ws.id, revoked: false, share: octo });
      }
      if (req.method === "DELETE") {
        ws = {
          ...ws,
          shares: (ws.shares ?? []).filter((s) =>
            url.searchParams.get("writers") === "true" ? s.grantee !== "writers" : s.github_id !== 42,
          ),
        };

        return json(200, { workspace: ws.id, revoked: true, share: octo });
      }

      return json(200, ws);
    }) as unknown as typeof fetch;

    return {
      asked,
      refusePut: (status: number, body: unknown) => (putAnswer = { status, body }),
      api: newApi("https://billet.example.com", fetchImpl, () => "__Host-billet-csrf=tok"),
    };
  }

  const shareAsCollaborator = async (login: string) => {
    await fireEvent.changeText(screen.getByLabelText("GitHub login"), login);
    await fireEvent.press(button("collaborator"));
    await fireEvent.press(button("I understand"));
    await fireEvent.press(button("Share"));
  };

  it("asks a share with its acknowledgement and a revocation by GitHub's id, and shows each once read again", async () => {
    const cp = aControlPlane();
    await render(<WorkspaceScreen id={aWorkspace().id} api={cp.api} ask={(c) => answer(c)} open={jest.fn()} />);
    await screen.findByText("octo (GitHub id 42), as viewer");

    await shareAsCollaborator("hubot");
    const put = cp.asked.find((a) => a.method === "PUT");
    expect(put?.path).toBe(`/api/v1/workspaces/${aWorkspace().id}/shares`);
    expect(JSON.parse(put?.body ?? "{}")).toEqual({ role: "collaborator", login: "hubot", acknowledge_owner_access: true });
    expect(await screen.findByText("hubot (GitHub id 77), as collaborator")).toBeTruthy();

    await fireEvent.press(screen.getAllByRole("button", { name: "Stop sharing" })[0]!);
    await fireEvent.press(button("Press again to stop sharing with octo (GitHub id 42)"));
    await screen.findByText("hubot (GitHub id 77), as collaborator");
    expect(screen.queryByText("octo (GitHub id 42), as viewer")).toBeNull();

    await fireEvent.press(screen.getAllByRole("button", { name: "Stop sharing" })[0]!);
    await fireEvent.press(button("Press again to stop sharing with Everyone who may write acme/web"));
    await screen.findByText("hubot (GitHub id 77), as collaborator");
    expect(screen.queryByText(/Everyone who may write acme\/web, as/)).toBeNull();
    expect(cp.asked.filter((a) => a.method === "DELETE").map((a) => a.path)).toEqual([
      `/api/v1/workspaces/${aWorkspace().id}/shares?github_id=42`,
      `/api/v1/workspaces/${aWorkspace().id}/shares?writers=true`,
    ]);
  });

  it("says a refused share in the API's words, and asks the acknowledgement again for another try", async () => {
    const cp = aControlPlane();
    cp.refusePut(403, { error: { code: "forbidden", message: "GitHub does not let hubot write acme/web" } });
    await render(<WorkspaceScreen id={aWorkspace().id} api={cp.api} ask={(c) => answer(c)} open={jest.fn()} />);
    await screen.findByText("octo (GitHub id 42), as viewer");

    await shareAsCollaborator("hubot");
    expect(await screen.findByText("GitHub does not let hubot write acme/web")).toBeTruthy();

    const puts = () => cp.asked.filter((a) => a.method === "PUT").length;
    await fireEvent.press(button("Share"));
    expect(puts()).toBe(1);
  });
});

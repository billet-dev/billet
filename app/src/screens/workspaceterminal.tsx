// A terminal in a running workspace (ADR-040, #519), for its owner or a collaborator it is shared
// with, GitHub asked again whether they may write its repository. The API decides that and says it:
// the page asks GET /api/v1/workspaces/{id}/terminal when the person asks for a terminal.
import type { Api } from "../api/client";
import { TerminalAsk } from "./terminalask";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export function WorkspaceTerminalView({ id, api, ask }: { id: string; api: Api; ask: Ask }) {
  return (
    <TerminalAsk
      preflight={() => ask(api.GET("/api/v1/workspaces/{id}/terminal", { params: { path: { id } } }))}
      intro={
        "A shell in this workspace while it runs, for its owner and a collaborator it is shared with, each " +
        "while GitHub lets them write its repository; a collaborator's shell reaches what its owner's does. What " +
        "the workspace sends is shown here and nowhere else."
      }
    />
  );
}

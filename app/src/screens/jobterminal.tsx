// A terminal in a running job's VM (#533, ADR-038), for the person who triggered its run, with
// write access to its repository now, on a tier that offers one. The API decides that and says
// it: the page asks GET /api/v1/jobs/{lease}/terminal when the person asks for a terminal.
import type { Api } from "../api/client";
import { TerminalAsk } from "./terminalask";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export function JobTerminalView({ lease, api, ask }: { lease: string; api: Api; ask: Ask }) {
  return (
    <TerminalAsk
      preflight={() => ask(api.GET("/api/v1/jobs/{lease}/terminal", { params: { path: { lease } } }))}
      intro={
        "The person who triggered this job's run, with write access to its repository, can open a shell in its VM while it " +
        "runs, or while its tier holds its VM after it failed, on a tier that offers one. What the VM sends is shown here and nowhere else."
      }
    />
  );
}

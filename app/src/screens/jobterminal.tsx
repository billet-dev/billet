// A terminal in a running job's VM (#533, ADR-038), for the person who triggered its run, with
// write access to its repository now, on a tier that offers one. The API decides that and says
// it: the page asks GET /api/v1/jobs/{lease}/terminal when the person asks for a terminal, since
// a browser cannot read why a WebSocket's upgrade was refused, and shows the API's refusal in its
// own words. A deployment or a tier that offers none says nothing more than that.
import { useState } from "react";

import type { Api, Refusal } from "../api/client";
import { Terminal, terminalOffered } from "../ui/terminal";
import type { Ending } from "../terminal/session";
import { Body, Button, Refused } from "../ui/kit";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

type State =
  | { at: "idle" }
  | { at: "asking" }
  | { at: "open"; path: string; opened: number }
  | { at: "ended"; ending: Ending }
  | { at: "refused"; refusal: Refusal };

// notOffered says a refusal is one that no ask again would change for anyone: the deployment
// or the job's tier offers no terminal.
function notOffered(r: Refusal): boolean {
  return r.status === 501;
}

export function JobTerminalView({ lease, api, ask }: { lease: string; api: Api; ask: Ask }) {
  const [state, setState] = useState<State>({ at: "idle" });

  if (!terminalOffered) {
    return <Terminal path="" onEnded={() => {}} />;
  }

  const open = async () => {
    setState({ at: "asking" });
    try {
      const got = await ask(api.GET("/api/v1/jobs/{lease}/terminal", { params: { path: { lease } } }));
      setState({ at: "open", path: got.attach, opened: Date.now() });
    } catch (e) {
      setState({ at: "refused", refusal: e as Refusal });
    }
  };

  switch (state.at) {
    case "idle":
      return (
        <>
          <Body muted>
            The person who triggered this job's run, with write access to its repository, can open a shell in its VM while it
            runs, or while its tier holds its VM after it failed, on a tier that offers one. What the VM sends is shown here and nowhere else.
          </Body>
          <Button title="Open a terminal" onPress={open} />
        </>
      );
    case "asking":
      return <Body muted>Asking whether you may open a terminal…</Body>;
    case "open":
      return (
        <>
          <Terminal key={state.opened} path={state.path} onEnded={(ending) => setState({ at: "ended", ending })} />
          <Button title="Close the terminal" onPress={() => setState({ at: "idle" })} />
        </>
      );
    case "ended":
      return (
        <>
          <Body>{state.ending.words}</Body>
          <Button title="Open a terminal again" onPress={open} />
        </>
      );
    case "refused":
      if (notOffered(state.refusal)) {
        return <Body muted>{state.refusal.message}</Body>;
      }

      return <Refused refusal={state.refusal} retry={open} />;
  }
}

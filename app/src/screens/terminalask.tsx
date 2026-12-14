// A terminal opened on the API's word: the page asks the API's preflight when the person asks for a
// terminal, since a browser cannot read why a WebSocket's upgrade was refused, and shows the API's
// refusal in its own words; a deployment or a tier that offers none says nothing more than that. A
// job's VM's (#533) and a workspace's (ADR-040) share it.
import { useState } from "react";

import type { Refusal } from "../api/client";
import { Terminal, terminalOffered } from "../ui/terminal";
import type { Ending } from "../terminal/session";
import { Body, Button, Refused } from "../ui/kit";

type State =
  | { at: "idle" }
  | { at: "asking" }
  | { at: "open"; path: string; opened: number }
  | { at: "ended"; ending: Ending }
  | { at: "refused"; refusal: Refusal };

// notOffered says a refusal is one that no ask again would change for anyone: the deployment, or
// what the terminal would reach, offers none.
function notOffered(r: Refusal): boolean {
  return r.status === 501;
}

export function TerminalAsk({ preflight, intro }: { preflight: () => Promise<{ attach: string }>; intro: string }) {
  const [state, setState] = useState<State>({ at: "idle" });

  if (!terminalOffered) {
    return <Terminal path="" onEnded={() => {}} />;
  }

  const open = async () => {
    setState({ at: "asking" });
    try {
      const got = await preflight();
      setState({ at: "open", path: got.attach, opened: Date.now() });
    } catch (e) {
      setState({ at: "refused", refusal: e as Refusal });
    }
  };

  switch (state.at) {
    case "idle":
      return (
        <>
          <Body muted>{intro}</Body>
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
      // ASKED TOO OFTEN, OR THE WORKSPACE MOVED OR STOPPED AS IT WAS ASKED: said, and asked again by the
      // person when they choose.
      if (state.refusal.status === 429 || state.refusal.status === 409) {
        return (
          <>
            <Refused refusal={state.refusal} />
            <Button title="Ask again" onPress={open} />
          </>
        );
      }

      return <Refused refusal={state.refusal} retry={open} />;
  }
}

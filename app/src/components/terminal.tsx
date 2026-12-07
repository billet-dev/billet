// A terminal outside a browser: the app's native builds open none (#533), and say where one
// opens. The browser's is terminal.web.tsx, which the web build takes instead of this file.
import { Body } from "../ui/kit";
import type { Ending } from "../terminal/session";

export const terminalOffered = false;

export function Terminal(_: { path: string; onEnded: (ending: Ending) => void }) {
  return <Body muted>A terminal in a job's VM opens in the web app, in a browser.</Body>;
}

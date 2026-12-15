// The app's one client of the control plane's API (#519). Every route, body and answer is
// the API's own, typed from internal/api/openapi.json (schema.ts, generated); nothing here
// decides anything the API does not. What this file adds is what a browser must carry and
// how a refusal reads: the session's CSRF token on every request that is not a read
// (ADR-035), a refusal kept apart from an answer, and could-not-tell never shown as empty.
import createClient, { type Middleware } from "openapi-fetch";

import type { components, paths } from "./schema";

export type ErrorBody = components["schemas"]["api.ErrorBody"];

// The header a cookie-authenticated mutation carries its session's CSRF token in.
export const csrfHeader = "X-Billet-CSRF";

// csrfCookieName is the one cookie the edge hands a session's CSRF token to the app in, by the
// origin's scheme as webauth.Cookies names it: `__Host-billet-csrf` on an https origin, which no
// other host can set, and `billet-csrf` on a loopback http one. The other name is never read:
// on https a bare `billet-csrf` is what a sibling host could plant.
export function csrfCookieName(secure: boolean): string {
  return secure ? "__Host-billet-csrf" : "billet-csrf";
}

// trimmed is s without the spaces and tabs a cookie header separates its pairs with, and
// nothing else: the edge reads a cookie's name as written, so this does too.
function trimmed(s: string): string {
  return s.replace(/^[ \t]+|[ \t]+$/g, "");
}

// csrfToken is the session's CSRF token from a document's cookies, or undefined where the
// browser holds none, or more than one: two are what a cookie planted beside the real one
// looks like, and sending either could be sending the planter's.
export function csrfToken(cookies: string, secure: boolean): string | undefined {
  const name = csrfCookieName(secure);
  const found: string[] = [];
  for (const part of cookies.split(";")) {
    const eq = part.indexOf("=");
    if (eq < 0) {
      continue;
    }
    if (trimmed(part.slice(0, eq)) === name) {
      found.push(trimmed(part.slice(eq + 1)));
    }
  }

  return found.length === 1 && found[0] !== "" ? found[0] : undefined;
}

const reads = new Set(["GET", "HEAD", "OPTIONS"]);

// csrf puts the session's CSRF token on every request that is not a read. The browser
// writes Origin itself on such a fetch to this origin; a request it cannot carry a token on
// goes without one, and the edge refuses it in its own words.
export function csrf(cookies: () => string, secure: boolean): Middleware {
  return {
    onRequest({ request }) {
      if (!reads.has(request.method)) {
        const token = csrfToken(cookies(), secure);
        if (token !== undefined) {
          request.headers.set(csrfHeader, token);
        }
      }

      return request;
    },
  };
}

// Refusal is an answer that is not the one asked for: the edge's or the API's refusal in
// billet's own words, or what the app could tell of an answer it could not read.
export class Refusal extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "Refusal";
    this.status = status;
    this.code = code;
  }

  // couldNotTell says nothing is known to have been decided: the control plane could not tell, could
  // not be reached, or could not encode an answer it had (500 internal, after what was asked may have
  // been done), so what is shown is read again and trying again may answer.
  get couldNotTell(): boolean {
    return this.status === 0 || this.status === 503 || (this.status === 500 && this.code === "internal");
  }
}

// isErrorBody says v is an error body: its code a string, which an older control plane may spell outside the
// closed set this build names, so it is read as a string and never narrowed.
function isErrorBody(v: unknown): v is { error: { code: string; message: string } } {
  if (typeof v !== "object" || v === null || !("error" in v)) {
    return false;
  }
  const e = (v as { error: unknown }).error;

  return (
    typeof e === "object" &&
    e !== null &&
    typeof (e as { code: unknown }).code === "string" &&
    typeof (e as { message: unknown }).message === "string"
  );
}

// refusalOf reads a refusal's answer: its own words where it carries the API's error body,
// else what its status alone says.
export function refusalOf(status: number, body: unknown): Refusal {
  if (isErrorBody(body)) {
    return new Refusal(status, body.error.code, body.error.message);
  }
  if (status === 503) {
    return new Refusal(status, "unavailable", "The control plane could not tell; try again.");
  }

  return new Refusal(status, "unreadable", `The control plane answered ${status} in a form this app does not read.`);
}

// Where a browser is, and how it is sent somewhere else: the window, or a stand-in in a test.
export interface Place {
  pathname: string;
  search: string;
  assign(url: string): void;
}

// A memory of the last time this tab was sent to sign in, so a 401 the edge's own sign-in
// cannot mend shows its refusal instead of sending the browser round and round.
export interface Memory {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
}

const sentKey = "billet.signin.sent";
const sentWithin = 30_000;

// signInAgain loads again the path a browser whose session the edge no longer takes is on: the
// edge sends a browser holding no session from any of the app's paths to sign in, and back to
// that path afterwards. It answers false, loading nothing, where it sent this tab within the
// last thirty seconds, so a refusal a sign-in cannot mend is shown rather than gone round.
export function signInAgain(place: Place, memory: Memory, now: number): boolean {
  const last = Number(memory.getItem(sentKey) ?? "0");
  if (Number.isFinite(last) && now - last >= 0 && now - last < sentWithin) {
    return false;
  }
  memory.setItem(sentKey, String(now));
  place.assign(place.pathname + place.search);

  return true;
}

export type Api = ReturnType<typeof createClient<paths>>;

// newApi is the client, on this origin, sending the session cookie and nothing else.
export function newApi(origin: string, fetchImpl?: typeof fetch, cookies: () => string = () => ""): Api {
  const api = createClient<paths>({
    baseUrl: origin,
    credentials: "same-origin",
    ...(fetchImpl ? { fetch: fetchImpl } : {}),
  });
  api.use(csrf(cookies, origin.startsWith("https:")));

  return api;
}

// answer is an API call's answer, or its refusal thrown: a 401 first sends the browser to
// sign in again (signInAgain), once, and a fetch that never reached the control plane is a
// could-not-tell of its own.
export async function answer<T>(
  call: Promise<{ data?: T; error?: unknown; response: Response }>,
  onUnauthenticated: () => void = () => {},
): Promise<T> {
  let result: { data?: T; error?: unknown; response: Response };
  try {
    result = await call;
  } catch {
    throw new Refusal(0, "unreachable", "The control plane could not be reached; try again.");
  }

  const { data, error, response } = result;
  if (response.ok && error === undefined) {
    return data as T;
  }
  if (response.status === 401) {
    onUnauthenticated();
  }

  throw refusalOf(response.status, error);
}

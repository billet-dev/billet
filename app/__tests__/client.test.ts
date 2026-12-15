/**
 * @jest-environment node
 */
import { answer, csrfHeader, csrfToken, newApi, Refusal, refusalOf, signInAgain, type Memory } from "../src/api/client";

function memory(): Memory & { items: Map<string, string> } {
  const items = new Map<string, string>();

  return { items, getItem: (k) => items.get(k) ?? null, setItem: (k, v) => void items.set(k, v) };
}

function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

describe("csrfToken", () => {
  it("reads the one cookie the origin's scheme names", () => {
    expect(csrfToken("a=1; __Host-billet-csrf=tok; b=2", true)).toBe("tok");
    expect(csrfToken("a=1; billet-csrf=tok; b=2", false)).toBe("tok");
  });

  it("never reads the other name: on https a bare one is what a sibling host could plant", () => {
    expect(csrfToken("billet-csrf=planted", true)).toBeUndefined();
    expect(csrfToken("billet-csrf=planted; __Host-billet-csrf=tok", true)).toBe("tok");
    expect(csrfToken("__Host-billet-csrf=tok", false)).toBeUndefined();
  });

  it("sends nothing for no cookie, an empty one, or two of its name (one planted beside the real one)", () => {
    expect(csrfToken("a=1", true)).toBeUndefined();
    expect(csrfToken("__Host-billet-csrf=", true)).toBeUndefined();
    expect(csrfToken("__Host-billet-csrf=one; __Host-billet-csrf=two", true)).toBeUndefined();
  });

  it("does not take a cookie whose name only looks like the edge's", () => {
    expect(csrfToken("xbillet-csrf=tok", false)).toBeUndefined();
    expect(csrfToken(" billet-csrf=tok", false)).toBeUndefined();
  });
});

describe("the client", () => {
  function recording() {
    const seen: Request[] = [];
    const fetchImpl = (async (input: Request) => {
      seen.push(input);

      return json(200, { ok: true });
    }) as unknown as typeof fetch;

    return { seen, api: newApi("https://billet.example.com", fetchImpl, () => "billet-csrf=planted; __Host-billet-csrf=tok") };
  }

  it("carries the session's CSRF token on a mutation", async () => {
    const { seen, api } = recording();
    await (api.POST as (p: string, o: object) => Promise<unknown>)("/api/v1/workspaces", { body: { name: "w" } });
    expect(seen).toHaveLength(1);
    expect(seen[0]!.method).toBe("POST");
    expect(seen[0]!.headers.get(csrfHeader)).toBe("tok");
    expect(seen[0]!.credentials).toBe("same-origin");
  });

  it("carries no token on a read", async () => {
    const { seen, api } = recording();
    await api.GET("/api/v1/session");
    expect(seen[0]!.headers.get(csrfHeader)).toBeNull();
    expect(seen[0]!.url).toBe("https://billet.example.com/api/v1/session");
  });
});

describe("answer", () => {
  const ok = (data: unknown) => Promise.resolve({ data, response: json(200, data) });
  const refused = (status: number, error: unknown) =>
    Promise.resolve({ error, response: json(status, error) });

  it("is the answer when the call succeeded", async () => {
    await expect(answer(ok({ a: 1 }))).resolves.toEqual({ a: 1 });
  });

  it("sends a 401 to sign in again, and throws its refusal", async () => {
    const sent = jest.fn();
    const err = { error: { code: "unauthenticated", message: "sign in" } };
    await expect(answer(refused(401, err), sent)).rejects.toMatchObject({ status: 401, code: "unauthenticated" });
    expect(sent).toHaveBeenCalledTimes(1);
  });

  it("sends nothing anywhere on another refusal", async () => {
    const sent = jest.fn();
    await expect(answer(refused(404, { error: { code: "not_found", message: "no such" } }), sent)).rejects.toThrow(
      "no such",
    );
    expect(sent).not.toHaveBeenCalled();
  });

  it("says could-not-tell for a 503 and for a control plane it could not reach", async () => {
    const r503 = await answer(refused(503, { error: { code: "unavailable", message: "GitHub did not answer" } })).catch(
      (e: unknown) => e,
    );
    expect(r503).toBeInstanceOf(Refusal);
    expect((r503 as Refusal).couldNotTell).toBe(true);

    const gone = await answer(Promise.reject(new TypeError("network"))).catch((e: unknown) => e);
    expect((gone as Refusal).status).toBe(0);
    expect((gone as Refusal).couldNotTell).toBe(true);
  });

  it("says could-not-tell for an answer that could not be encoded, and for no other 500", () => {
    expect(refusalOf(500, { error: { code: "internal", message: "the answer could not be encoded" } }).couldNotTell).toBe(true);
    expect(refusalOf(500, { error: { code: "bad_request", message: "x" } }).couldNotTell).toBe(false);
    expect(refusalOf(409, { error: { code: "internal", message: "x" } }).couldNotTell).toBe(false);
  });

  it("does not read a body that is not the API's error as its words", () => {
    expect(refusalOf(502, "<html>bad gateway</html>")).toMatchObject({ status: 502, code: "unreadable" });
    expect(refusalOf(503, null)).toMatchObject({ code: "unavailable" });
    expect(refusalOf(409, { error: { code: 7, message: "x" } })).toMatchObject({ code: "unreadable" });
  });
});

describe("signInAgain", () => {
  it("loads again the path it was on, which the edge signs in and returns to", () => {
    const assign = jest.fn();
    const m = memory();
    expect(signInAgain({ pathname: "/account", search: "?x=1", assign }, m, 1_000_000)).toBe(true);
    expect(assign).toHaveBeenCalledWith("/account?x=1");
  });

  it("does not send it round again within thirty seconds", () => {
    const assign = jest.fn();
    const m = memory();
    signInAgain({ pathname: "/", search: "", assign }, m, 1_000_000);
    expect(signInAgain({ pathname: "/", search: "", assign }, m, 1_029_999)).toBe(false);
    expect(signInAgain({ pathname: "/", search: "", assign }, m, 1_030_000)).toBe(true);
    expect(assign).toHaveBeenCalledTimes(2);
  });
});

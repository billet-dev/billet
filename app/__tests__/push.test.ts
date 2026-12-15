import { bodyOf, keepForThisPerson, keyBytes, turnOffHere, turnOn, type PushBrowser, type PushReg, type PushSub } from "../src/push/push";

// A browser holding sub (or none), its permission as given, recording what it was asked.
function aBrowser(over: Partial<PushBrowser> = {}, sub: PushSub | null = null) {
  const asked: string[] = [];
  let held = sub;
  const reg: PushReg = {
    pushManager: {
      getSubscription: async () => held,
      subscribe: async (o) => {
        asked.push(`subscribe ${Array.from(o.applicationServerKey).join(",")} ${o.userVisibleOnly}`);
        held = aSub("https://push.example.com/new");

        return held;
      },
    },
  };
  const b: PushBrowser = {
    supported: true,
    permission: () => "granted",
    requestPermission: async () => {
      asked.push("permission");

      return "granted";
    },
    register: async () => {
      asked.push("register");

      return reg;
    },
    registered: async () => reg,
    ...over,
  };

  return { b, asked };
}

function aSub(endpoint: string, unsubscribed: string[] = []): PushSub {
  return {
    toJSON: () => ({ endpoint, expirationTime: null, keys: { p256dh: "cG9pbnQ", auth: "c2VjcmV0" } }),
    unsubscribe: async () => {
      unsubscribed.push(endpoint);

      return true;
    },
  };
}

function anApi() {
  const sent: unknown[] = [];

  return { api: { key: async () => "AQID_w", subscribe: async (body: unknown) => void sent.push(body) }, sent };
}

describe("web push from the app", () => {
  it("turns this browser on: leave asked, the worker registered, subscribed with the deployment's key, and given to the control plane", async () => {
    const { b, asked } = aBrowser();
    const { api, sent } = anApi();

    expect(await turnOn(b, api)).toBe("on");
    // THE KEY'S BYTES, base64url read with its - and _.
    expect(asked).toEqual(["permission", "register", "subscribe 1,2,3,255 true"]);
    expect(sent).toEqual([{ endpoint: "https://push.example.com/new", keys: { p256dh: "cG9pbnQ", auth: "c2VjcmV0" }, expirationTime: null }]);
  });

  it("keeps the subscription this browser holds rather than making another", async () => {
    const { b, asked } = aBrowser({}, aSub("https://push.example.com/held"));
    const { api, sent } = anApi();

    expect(await turnOn(b, api)).toBe("on");
    expect(asked).toEqual(["permission", "register"]);
    expect(sent).toHaveLength(1);
  });

  it("says a browser that cannot, or was not allowed to, and subscribes nothing", async () => {
    const { api, sent } = anApi();

    expect(await turnOn(aBrowser({ supported: false }).b, api)).toBe("unsupported");
    for (const answer of ["denied", "default"] as const) {
      const { b, asked } = aBrowser({ requestPermission: async () => answer });
      expect(await turnOn(b, api)).toBe("refused");
      expect(asked).toEqual([]);
    }
    expect(sent).toEqual([]);
  });

  it("gives the subscription this browser holds to the person signed in now, and asks nothing", async () => {
    const { b, asked } = aBrowser({}, aSub("https://push.example.com/held"));
    const { api, sent } = anApi();

    expect(await keepForThisPerson(b, api)).toBe(true);
    expect(asked).toEqual([]);
    expect(sent).toHaveLength(1);
  });

  it("gives nothing where notifications were never turned on here, and says a failure rather than throwing", async () => {
    const { api, sent } = anApi();

    expect(await keepForThisPerson(aBrowser({ permission: () => "default" }, aSub("https://x/held")).b, api)).toBe(false);
    expect(await keepForThisPerson(aBrowser({ supported: false }, aSub("https://x/held")).b, api)).toBe(false);
    expect(await keepForThisPerson(aBrowser({ registered: async () => undefined }).b, api)).toBe(false);
    expect(await keepForThisPerson(aBrowser().b, api)).toBe(false);
    expect(sent).toEqual([]);

    const failing = { key: api.key, subscribe: async () => Promise.reject(new Error("503")) };
    expect(await keepForThisPerson(aBrowser({}, aSub("https://x/held")).b, failing)).toBe(false);
  });

  it("ends this browser's subscription at sign-out, and a failure keeps no sign-out", async () => {
    const unsubscribed: string[] = [];
    await turnOffHere(aBrowser({}, aSub("https://push.example.com/held", unsubscribed)).b);
    expect(unsubscribed).toEqual(["https://push.example.com/held"]);

    await expect(turnOffHere(aBrowser({ registered: async () => Promise.reject(new Error("gone")) }).b)).resolves.toBeUndefined();
    await expect(turnOffHere(aBrowser({ supported: false }).b)).resolves.toBeUndefined();
  });

  it("reads a key's base64url and refuses a subscription with no keys", () => {
    expect(Array.from(keyBytes("-_8"))).toEqual([251, 255]);
    expect(() => bodyOf({ toJSON: () => ({ endpoint: "https://x" }), unsubscribe: async () => true })).toThrow(/no endpoint or keys/);
  });
});

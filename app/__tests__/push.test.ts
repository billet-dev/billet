import { bodyOf, keyBytes, turnOffHere, turnOn, within, type PushBrowser, type PushReg, type PushSub } from "../src/push/push";

// A subscription to endpoint made with key, recording its own end.
function aSub(endpoint: string, ended: string[] = [], key: number[] = [1, 2, 3, 255]): PushSub {
  return {
    options: { applicationServerKey: new Uint8Array(key).buffer },
    toJSON: () => ({ endpoint, expirationTime: null, keys: { p256dh: "cG9pbnQ", auth: "c2VjcmV0" } }),
    unsubscribe: async () => {
      ended.push(endpoint);

      return true;
    },
  };
}

// A browser holding sub (or none), recording what it was asked and what it closed.
function aBrowser(over: Partial<PushBrowser> = {}, sub: PushSub | null = null) {
  const asked: string[] = [];
  const closed: string[] = [];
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
    getNotifications: async () => [{ close: () => void closed.push("shown") }],
  };
  const b: PushBrowser = {
    supported: true,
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

  return { b, reg, asked, closed };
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
    expect(asked).toEqual(["permission", "register", "subscribe 1,2,3,255 true"]);
    expect(sent).toEqual([{ endpoint: "https://push.example.com/new", keys: { p256dh: "cG9pbnQ", auth: "c2VjcmV0" }, expirationTime: null }]);
  });

  it("keeps a subscription made with the deployment's key, and replaces one made with another", async () => {
    const ended: string[] = [];
    const same = aBrowser({}, aSub("https://push.example.com/held", ended));
    const { api, sent } = anApi();

    expect(await turnOn(same.b, api)).toBe("on");
    expect(same.asked).toEqual(["permission", "register"]);
    expect(sent[0]).toMatchObject({ endpoint: "https://push.example.com/held" });

    const other = aBrowser({}, aSub("https://push.example.com/stale", ended, [1, 2, 3, 254]));
    expect(await turnOn(other.b, api)).toBe("on");
    expect(ended).toEqual(["https://push.example.com/stale"]);
    expect(other.asked).toEqual(["permission", "register", "subscribe 1,2,3,255 true"]);
    expect(sent[1]).toMatchObject({ endpoint: "https://push.example.com/new" });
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

  it("ends this browser's subscription and closes what it showed, each whatever became of the other", async () => {
    const ended: string[] = [];
    const both = aBrowser({}, aSub("https://push.example.com/held", ended));
    await turnOffHere(both.b);
    expect(ended).toEqual(["https://push.example.com/held"]);
    expect(both.closed).toEqual(["shown"]);

    const lost = aBrowser({}, aSub("https://push.example.com/held"));
    lost.reg.pushManager.getSubscription = () => Promise.reject(new Error("lost"));
    await turnOffHere(lost.b);
    expect(lost.closed).toEqual(["shown"]);

    const unlisted = aBrowser({}, aSub("https://push.example.com/other", ended));
    unlisted.reg.getNotifications = () => Promise.reject(new Error("unlisted"));
    await turnOffHere(unlisted.b);
    expect(ended).toEqual(["https://push.example.com/held", "https://push.example.com/other"]);
  });

  it("waits for the subscription's end though closing what it showed failed", async () => {
    let release = () => {};
    let done = false;
    const slow: PushSub = {
      toJSON: () => ({ endpoint: "https://push.example.com/slow" }),
      unsubscribe: () => new Promise<boolean>((resolve) => (release = () => resolve(true))),
    };
    const { b, reg } = aBrowser({}, slow);
    reg.getNotifications = () => Promise.reject(new Error("unlisted"));

    const off = turnOffHere(b).then(() => void (done = true));
    await new Promise((r) => setTimeout(r, 20));
    expect(done).toBe(false);
    release();
    await off;
    expect(done).toBe(true);
  });

  it("keeps no sign-out over a failure, and bounds a wait", async () => {
    await expect(turnOffHere(aBrowser({ registered: async () => Promise.reject(new Error("gone")) }).b)).resolves.toBeUndefined();
    await expect(turnOffHere(aBrowser({ registered: async () => undefined }).b)).resolves.toBeUndefined();
    await expect(turnOffHere(aBrowser({ supported: false }).b)).resolves.toBeUndefined();

    jest.useFakeTimers();
    try {
      const never = within(new Promise<string>(() => {}), 2000);
      jest.advanceTimersByTime(2000);
      await expect(never).resolves.toBeUndefined();
      await expect(within(Promise.resolve("done"), 2000)).resolves.toBe("done");
    } finally {
      jest.useRealTimers();
    }
  });

  it("reads a key's base64url and refuses a subscription with no keys", () => {
    expect(Array.from(keyBytes("-_8"))).toEqual([251, 255]);
    expect(() => bodyOf({ toJSON: () => ({ endpoint: "https://x" }), unsubscribe: async () => true })).toThrow(/no endpoint or keys/);
  });
});

import {
  bodyOf,
  forgetOthers,
  isThisBrowser,
  keyBytes,
  memoryOver,
  storageOf,
  turnOffHere,
  turnOn,
  within,
  type PushBrowser,
  type PushMemory,
  type PushReg,
  type PushSub,
  type Turned,
} from "../src/push/push";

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

  return { b, asked, closed };
}

function aMemory(start: Turned | null = null) {
  let held = start;
  const mem: PushMemory = { get: () => held, set: (t) => void (held = t), clear: () => void (held = null) };

  return { mem, held: () => held };
}

function anApi() {
  const sent: unknown[] = [];

  return { api: { key: async () => "AQID_w", subscribe: async (body: unknown) => (sent.push(body), { id: "dev-1" }) }, sent };
}

describe("web push from the app", () => {
  it("turns this browser on for its person: leave asked, the worker registered, subscribed with the deployment's key, given to the control plane and remembered", async () => {
    const { b, asked } = aBrowser();
    const { api, sent } = anApi();
    const m = aMemory();

    expect(await turnOn(b, api, m.mem, 42)).toBe("on");
    expect(asked).toEqual(["permission", "register", "subscribe 1,2,3,255 true"]);
    expect(sent).toEqual([{ endpoint: "https://push.example.com/new", keys: { p256dh: "cG9pbnQ", auth: "c2VjcmV0" }, expirationTime: null }]);
    expect(m.held()).toEqual({ owner: 42, device: "dev-1" });
  });

  it("keeps a subscription its person made with the deployment's key, and replaces one made with another", async () => {
    const ended: string[] = [];
    const same = aBrowser({}, aSub("https://push.example.com/held", ended));
    const { api, sent } = anApi();

    expect(await turnOn(same.b, api, aMemory({ owner: 42, device: "dev-0" }).mem, 42)).toBe("on");
    expect(same.asked).toEqual(["permission", "register"]);
    expect(sent[0]).toMatchObject({ endpoint: "https://push.example.com/held" });

    const other = aBrowser({}, aSub("https://push.example.com/stale", ended, [1, 2, 3, 254]));
    expect(await turnOn(other.b, api, aMemory({ owner: 42, device: "dev-0" }).mem, 42)).toBe("on");
    expect(ended).toEqual(["https://push.example.com/stale"]);
    expect(other.asked).toEqual(["permission", "register", "subscribe 1,2,3,255 true"]);
    expect(sent[1]).toMatchObject({ endpoint: "https://push.example.com/new" });
  });

  it("ends another person's subscription, or nobody's it knows of, and closes what it showed, before its person's is made", async () => {
    for (const start of [{ owner: 7, device: "dev-7" }, null]) {
      const ended: string[] = [];
      const { b, asked, closed } = aBrowser({}, aSub("https://push.example.com/theirs", ended));
      const { api, sent } = anApi();
      const m = aMemory(start);

      expect(await turnOn(b, api, m.mem, 42)).toBe("on");
      expect(ended).toEqual(["https://push.example.com/theirs"]);
      expect(closed).toEqual(["shown"]);
      expect(asked).toEqual(["permission", "register", "subscribe 1,2,3,255 true"]);
      expect(sent).toEqual([expect.objectContaining({ endpoint: "https://push.example.com/new" })]);
      expect(m.held()).toEqual({ owner: 42, device: "dev-1" });
    }
  });

  it("says a browser that cannot, or was not allowed to, and subscribes and remembers nothing", async () => {
    const { api, sent } = anApi();
    const m = aMemory();

    expect(await turnOn(aBrowser({ supported: false }).b, api, m.mem, 42)).toBe("unsupported");
    for (const answer of ["denied", "default"] as const) {
      const { b, asked } = aBrowser({ requestPermission: async () => answer });
      expect(await turnOn(b, api, m.mem, 42)).toBe("refused");
      expect(asked).toEqual([]);
    }
    expect(sent).toEqual([]);
    expect(m.held()).toBeNull();
  });

  it("leaves a browser its person turned on alone, and gives nothing to the control plane", async () => {
    const ended: string[] = [];
    const { b, closed } = aBrowser({}, aSub("https://push.example.com/held", ended));
    const m = aMemory({ owner: 42, device: "dev-1" });

    expect(await forgetOthers(b, m.mem, 42)).toBe(false);
    expect(ended).toEqual([]);
    expect(closed).toEqual([]);
    expect(m.held()).toEqual({ owner: 42, device: "dev-1" });
  });

  it("ends a subscription another person turned on, or nobody it knows of did, and closes what it showed", async () => {
    for (const start of [{ owner: 7, device: "dev-7" }, null]) {
      const ended: string[] = [];
      const { b, closed } = aBrowser({}, aSub("https://push.example.com/held", ended));
      const m = aMemory(start);

      expect(await forgetOthers(b, m.mem, 42)).toBe(true);
      expect(ended).toEqual(["https://push.example.com/held"]);
      expect(closed).toEqual(["shown"]);
      expect(m.held()).toBeNull();
    }
  });

  it("answers whether its cleanup was done, and says a failure rather than throwing", async () => {
    // NOTHING TO END is cleanup done; no registration, no support or a lookup that failed is not.
    expect(await forgetOthers(aBrowser().b, aMemory().mem, 42)).toBe(true);
    expect(await forgetOthers(aBrowser({ registered: async () => undefined }).b, aMemory().mem, 42)).toBe(false);
    expect(await forgetOthers(aBrowser({ supported: false }, aSub("https://x/held")).b, aMemory().mem, 42)).toBe(false);
    expect(await forgetOthers(aBrowser({ registered: async () => Promise.reject(new Error("gone")) }).b, aMemory().mem, 42)).toBe(false);
  });

  it("ends this browser's subscription, closes what it showed and forgets who turned it on, and a failure keeps no sign-out", async () => {
    const ended: string[] = [];
    const { b, closed } = aBrowser({}, aSub("https://push.example.com/held", ended));
    const m = aMemory({ owner: 42, device: "dev-1" });

    await turnOffHere(b, m.mem);
    expect(ended).toEqual(["https://push.example.com/held"]);
    expect(closed).toEqual(["shown"]);
    expect(m.held()).toBeNull();

    await expect(turnOffHere(aBrowser({ registered: async () => Promise.reject(new Error("gone")) }).b, aMemory().mem)).resolves.toBeUndefined();
    await expect(turnOffHere(aBrowser({ supported: false }).b, aMemory().mem)).resolves.toBeUndefined();
  });

  it("knows this browser's own device, and bounds a wait", async () => {
    const m = aMemory({ owner: 42, device: "dev-1" });
    expect(isThisBrowser(m.mem, "dev-1")).toBe(true);
    expect(isThisBrowser(m.mem, "dev-2")).toBe(false);
    expect(isThisBrowser(aMemory().mem, "dev-1")).toBe(false);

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

describe("web push's cleanup and memory", () => {
  it("closes what was shown though the subscription cannot be read, and ends it though what was shown cannot be listed", async () => {
    const lost = aBrowser();
    const reg = await lost.b.register();
    reg.pushManager.getSubscription = () => Promise.reject(new Error("lost"));
    expect(await forgetOthers({ ...lost.b, registered: async () => reg }, aMemory().mem, 42)).toBe(false);
    expect(lost.closed).toEqual(["shown"]);

    const ended: string[] = [];
    const unlisted = aBrowser({}, aSub("https://push.example.com/held", ended));
    const reg2 = await unlisted.b.register();
    reg2.getNotifications = () => Promise.reject(new Error("unlisted"));
    expect(await forgetOthers({ ...unlisted.b, registered: async () => reg2 }, aMemory().mem, 42)).toBe(false);
    expect(ended).toEqual(["https://push.example.com/held"]);
  });

  it("remembers in storage, which another tab may change, and in the page where storage refuses", () => {
    const items = new Map<string, string>();
    const storage = { getItem: (k: string) => items.get(k) ?? null, setItem: (k: string, v: string) => void items.set(k, v), removeItem: (k: string) => void items.delete(k) };
    const mem = memoryOver(storage);
    mem.set({ owner: 42, device: "dev-1" });
    expect(mem.get()).toEqual({ owner: 42, device: "dev-1" });
    // ANOTHER TAB'S WORD IS THE WORD.
    items.delete("billet.push");
    expect(mem.get()).toBeNull();
    items.set("billet.push", "not JSON");
    expect(mem.get()).toBeNull();

    const refusing = memoryOver({ getItem: () => null, setItem: () => { throw new Error("full"); }, removeItem: () => {} });
    refusing.set({ owner: 42, device: "dev-1" });
    expect(isThisBrowser(refusing, "dev-1")).toBe(true);
    refusing.clear();
    expect(refusing.get()).toBeNull();

    const none = memoryOver(undefined);
    none.set({ owner: 42, device: "dev-1" });
    expect(none.get()).toEqual({ owner: 42, device: "dev-1" });
  });
});

describe("web push's turning on, against another person and another tab", () => {
  it("clears what another person was shown though no subscription is left, and stops where it cannot", async () => {
    const { b, closed } = aBrowser();
    const { api, sent } = anApi();
    expect(await turnOn(b, api, aMemory({ owner: 7, device: "dev-7" }).mem, 42)).toBe("on");
    expect(closed).toEqual(["shown"]);
    expect(sent).toHaveLength(1);

    const stuck = aBrowser({}, aSub("https://push.example.com/theirs"));
    const reg = await stuck.b.register();
    reg.getNotifications = () => Promise.reject(new Error("unlisted"));
    const blocked = anApi();
    const m = aMemory({ owner: 7, device: "dev-7" });
    await expect(turnOn({ ...stuck.b, register: async () => reg }, blocked.api, m.mem, 42)).rejects.toThrow(/could not be cleared/);
    expect(blocked.sent).toEqual([]);
    expect(m.held()).toEqual({ owner: 7, device: "dev-7" });
  });

  it("knows its owner before the control plane answers, so another tab leaves the subscription, and a retry keeps it", async () => {
    const ended: string[] = [];
    const { b } = aBrowser({}, aSub("https://push.example.com/held", ended, [1, 2, 3, 255]));
    const m = aMemory();
    let answer: (v: { id: string }) => void = () => {};
    const posted: unknown[] = [];
    const api = {
      key: async () => "AQID_w",
      subscribe: (body: unknown) => (posted.push(body), new Promise<{ id: string }>((r) => (answer = r))),
    };

    const turning = turnOn(b, api, m.mem, 42);
    await new Promise((r) => setTimeout(r, 0));
    // ANOTHER TAB OPENS AS THE SAME PERSON WHILE THE ANSWER IS AWAITED.
    expect(m.held()).toEqual({ owner: 42, device: "" });
    expect(await forgetOthers(b, m.mem, 42)).toBe(false);
    expect(ended).toEqual(["https://push.example.com/held"]);

    answer({ id: "dev-1" });
    expect(await turning).toBe("on");
    expect(m.held()).toEqual({ owner: 42, device: "dev-1" });
    expect(isThisBrowser(aMemory({ owner: 42, device: "" }).mem, "")).toBe(false);
  });
});

describe("web push's memory where storage refuses", () => {
  it("keeps the page's copy over a record storage still holds from before, and reads no storage that throws", () => {
    const items = new Map<string, string>([["billet.push", JSON.stringify({ owner: 7, device: "old" })]]);
    const stale = memoryOver({
      getItem: (k: string) => items.get(k) ?? null,
      setItem: () => {
        throw new Error("full");
      },
      removeItem: () => {
        throw new Error("locked");
      },
    });
    stale.set({ owner: 42, device: "new" });
    expect(stale.get()).toEqual({ owner: 42, device: "new" });
    expect(isThisBrowser(stale, "new")).toBe(true);

    expect(
      storageOf(() => {
        throw new Error("denied");
      }),
    ).toBeUndefined();
    const store = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
    expect(storageOf(() => store)).toBe(store);
  });
});

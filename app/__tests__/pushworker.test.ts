// The push worker (public/install/push-worker.js) run against a stand-in for its global, as a browser runs it.
type Handler = (event: { waitUntil(p: Promise<unknown>): void; data?: unknown; notification?: unknown }) => void;

interface WorkerModule {
  pushWorker(scope: unknown, fetchFn: (url: string, init: unknown) => Promise<unknown>): void;
}

const ws = "0123456789abcdef0123456789abcdef";

function aWorker(session: () => Promise<unknown>) {
  const handlers: Record<string, Handler> = {};
  const shown: { title: string; options: Record<string, unknown> }[] = [];
  const opened: string[] = [];
  const asked: unknown[] = [];
  const looked: string[] = [];
  const scope = {
    addEventListener: (name: string, h: Handler) => {
      handlers[name] = h;
    },
    registration: {
      showNotification: async (title: string, options: Record<string, unknown>) => void shown.push({ title, options }),
      // A SUBSCRIPTION THAT WOULD SAY ITS END, so a worker that ended one on a push it drops is caught.
      pushManager: {
        getSubscription: async () => {
          looked.push("subscription");

          return { unsubscribe: async () => void looked.push("unsubscribed") };
        },
      },
    },
    clients: { openWindow: async (url: string) => void opened.push(url) },
  };
  const worker = jest.requireActual<WorkerModule>("../public/install/push-worker.js");
  worker.pushWorker(scope, async (url: string, init: unknown) => {
    asked.push([url, init]);

    return session();
  });

  // fire dispatches an event, which must hand its work to waitUntil, as a browser keeps a worker alive for it.
  async function fire(name: string, extra: Record<string, unknown>) {
    let waited: Promise<unknown> | undefined;
    handlers[name]!({ waitUntil: (p) => void (waited = p), ...extra });
    if (waited === undefined) {
      throw new Error(`the ${name} handler handed nothing to waitUntil`);
    }
    await waited;
  }

  return { fire, shown, opened, asked, looked };
}

const signedInAs = (id: unknown) => async () => ({ ok: true, json: async () => ({ github_id: id }) });
const push = (payload: unknown) => ({ data: { json: () => payload } });

describe("the push worker", () => {
  it("shows a push only once the edge says its owner is signed in here, in billet's words naming nothing of theirs", async () => {
    const w = aWorker(signedInAs(42));
    await w.fire("push", push({ workspace: ws, event: "finished", owner: 42 }));
    await w.fire("push", push({ workspace: ws, event: "waiting", owner: 42 }));

    // NOT EVEN THE WORKSPACE'S NAME, so one left on a shared browser tells the next person nothing.
    const options = { body: "Open it in billet", tag: `workspace:${ws}`, renotify: true, icon: "/install/icon-192.png", data: { workspace: ws } };
    expect(w.shown).toEqual([
      { title: "A workspace's agent finished", options },
      { title: "A workspace's agent is waiting for you", options },
    ]);
    // A NAME A PAYLOAD CARRIED IS NEVER SHOWN.
    const named = aWorker(signedInAs(42));
    await named.fire("push", push({ workspace: ws, name: "fix-login", event: "finished", owner: 42 }));
    expect(JSON.stringify(named.shown)).not.toContain("fix-login");
    // ASKED OF THE EDGE AS THIS BROWSER, never from a cache.
    expect(w.asked[0]).toEqual(["/api/v1/session", { credentials: "same-origin", cache: "no-store" }]);
  });

  it("asks who is signed in at every push: a push queued for one person, arriving once another signed in, is not shown", async () => {
    let id = 42;
    const w = aWorker(async () => ({ ok: true, json: async () => ({ github_id: id }) }));
    await w.fire("push", push({ workspace: ws, event: "finished", owner: 42 }));
    id = 7;
    await w.fire("push", push({ workspace: ws, event: "waiting", owner: 42 }));

    expect(w.asked).toHaveLength(2);
    expect(w.shown).toHaveLength(1);
  });

  it("drops a push for another person, or when it cannot tell who is signed in, and never ends the subscription", async () => {
    for (const session of [
      signedInAs(7),
      signedInAs(undefined),
      signedInAs("42"),
      async () => ({ ok: false, json: async () => ({ github_id: 42 }) }),
      async () => ({ ok: true, json: async () => null }),
      async () => ({ ok: true, json: async () => Promise.reject(new Error("not JSON")) }),
      async () => Promise.reject(new Error("offline")),
    ]) {
      const w = aWorker(session);
      await w.fire("push", push({ workspace: ws, event: "finished", owner: 42 }));
      expect(w.shown).toEqual([]);
      // NEVER THE SUBSCRIPTION, which may already be the next person's.
      expect(w.looked).toEqual([]);
    }
  });

  it("drops a push that is not one billet sends, before asking anyone", async () => {
    for (const p of [
      { data: null },
      { data: { json: () => { throw new Error("not JSON"); } } },
      push(null),
      push({ workspace: "ws-1", event: "finished", owner: 42 }),
      push({ workspace: ws, event: "started", owner: 42 }),
      push({ workspace: ws, event: "toString", owner: 42 }),
      push({ workspace: ws, event: ["finished"], owner: 42 }),
      push({ workspace: ws, event: "finished", owner: 1.5 }),
      push({ workspace: ws, event: "finished", owner: 0 }),
    ]) {
      const w = aWorker(signedInAs(42));
      await w.fire("push", p);
      expect(w.shown).toEqual([]);
      expect(w.asked).toEqual([]);
      expect(w.looked).toEqual([]);
    }
  });

  it("opens the workspace's page on a click, and nothing for a notification it did not show", async () => {
    const w = aWorker(signedInAs(42));
    const closed: string[] = [];
    const note = (data: unknown) => ({ notification: { data, close: () => void closed.push("closed") } });

    await w.fire("notificationclick", note({ workspace: ws }));
    await w.fire("notificationclick", note({ workspace: "../account" }));
    await w.fire("notificationclick", note(undefined));

    expect(w.opened).toEqual([`/workspaces/${ws}`]);
    expect(closed).toHaveLength(3);
  });
});

// THE SCRIPT LISTENS AS A BROWSER LOADS IT: in a worker's own global it registers both handlers, and anywhere
// else it registers nothing.
describe("the push worker's script", () => {
  const g = globalThis as unknown as Record<string, unknown>;

  afterEach(() => {
    delete g.ServiceWorkerGlobalScope;
    delete g.self;
  });

  it("listens for pushes and clicks in a service worker's global, and shows a push through its own fetch", async () => {
    class ServiceWorkerGlobalScope {
      listened: string[] = [];
      handlers: Record<string, Handler> = {};
      shown: string[] = [];
      registration = { showNotification: async (title: string) => void this.shown.push(title) };
      addEventListener(name: string, h: Handler) {
        this.listened.push(name);
        this.handlers[name] = h;
      }
      fetch(this: ServiceWorkerGlobalScope) {
        // BOUND TO ITS GLOBAL, as a browser's fetch must be.
        if (!(this instanceof ServiceWorkerGlobalScope)) {
          return Promise.reject(new TypeError("Illegal invocation"));
        }

        return Promise.resolve({ ok: true, json: async () => ({ github_id: 42 }) });
      }
    }
    const scope = new ServiceWorkerGlobalScope();
    g.ServiceWorkerGlobalScope = ServiceWorkerGlobalScope;
    g.self = scope;

    jest.isolateModules(() => {
      jest.requireActual("../public/install/push-worker.js");
    });
    expect(scope.listened).toEqual(["push", "notificationclick"]);

    let waited: Promise<unknown> = Promise.resolve();
    scope.handlers.push!({ waitUntil: (p) => void (waited = p), ...push({ workspace: ws, event: "finished", owner: 42 }) });
    await waited;
    expect(scope.shown).toEqual(["A workspace's agent finished"]);
  });

  it("listens to nothing outside one", () => {
    const listened: string[] = [];
    g.self = { addEventListener: (name: string) => void listened.push(name) };

    jest.isolateModules(() => {
      jest.requireActual("../public/install/push-worker.js");
    });
    expect(listened).toEqual([]);
  });
});

// THE WORK HANDED TO waitUntil COVERS THE LAST OF IT: the event stays open until the notification is shown and
// until the window is opened, so a browser never ends the worker before either.
describe("the push worker's events", () => {
  it("stays open until the notification is shown, and until the window is opened", async () => {
    let release = () => {};
    const handlers: Record<string, Handler> = {};
    const scope = {
      addEventListener: (name: string, h: Handler) => void (handlers[name] = h),
      registration: { showNotification: () => new Promise<void>((resolve) => (release = resolve)) },
      clients: { openWindow: () => new Promise<void>((resolve) => (release = resolve)) },
    };
    jest.requireActual<WorkerModule>("../public/install/push-worker.js").pushWorker(scope, async () => ({
      ok: true,
      json: async () => ({ github_id: 42 }),
    }));

    for (const [name, extra] of [
      ["push", push({ workspace: ws, event: "finished", owner: 42 })],
      ["notificationclick", { notification: { data: { workspace: ws }, close: () => {} } }],
    ] as const) {
      let settled = false;
      let waited: Promise<unknown> = Promise.resolve();
      handlers[name]!({ waitUntil: (p) => void (waited = p.then(() => void (settled = true))), ...extra });
      await new Promise((r) => setTimeout(r, 20));
      expect(settled).toBe(false);
      release();
      await waited;
      expect(settled).toBe(true);
    }
  });
});

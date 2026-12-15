// This browser's parts web push uses, and the control plane's push routes, for push.ts.
import { api, ask } from "../api/browser";
import { workerScope, workerScript, type PushApi, type PushBrowser, type PushMemory, type PushReg, type Turned } from "./push";

const nav: Navigator | undefined = typeof navigator === "undefined" ? undefined : navigator;
const win: (Window & typeof globalThis) | undefined = typeof window === "undefined" ? undefined : window;

// ours says reg is billet's worker's own: its exact scope, and its script where it has one, never another
// worker's whose scope merely covers the address asked.
function ours(reg: ServiceWorkerRegistration | undefined): reg is ServiceWorkerRegistration {
  if (!reg || !win) {
    return false;
  }
  const origin = win.location.origin;
  const worker = reg.active ?? reg.waiting ?? reg.installing;

  return reg.scope === origin + workerScope && (!worker || worker.scriptURL === origin + workerScript);
}

// active is reg once its worker is active, refused if the worker it installs goes redundant.
function active(reg: ServiceWorkerRegistration): Promise<ServiceWorkerRegistration> {
  if (reg.active) {
    return Promise.resolve(reg);
  }
  const worker = reg.installing ?? reg.waiting;
  if (!worker) {
    return Promise.reject(new Error("the push worker has no worker installing"));
  }

  return new Promise((resolve, reject) => {
    worker.addEventListener("statechange", () => {
      if (worker.state === "activated") {
        resolve(reg);
      } else if (worker.state === "redundant") {
        reject(new Error("the push worker did not install"));
      }
    });
  });
}

export const browserPush: PushBrowser = {
  supported: !!nav && "serviceWorker" in nav && !!win && "PushManager" in win && "Notification" in win,
  requestPermission: () => Notification.requestPermission(),
  register: async () => {
    // THE REGISTRATION REGISTER ANSWERS, never one a second lookup finds.
    const reg = await navigator.serviceWorker.register(workerScript, { scope: workerScope });
    if (!ours(reg)) {
      throw new Error("the browser registered the push worker at another scope");
    }

    return (await active(reg)) as unknown as PushReg;
  },
  registered: async () => {
    const reg = await navigator.serviceWorker.getRegistration(workerScope);

    return ours(reg) ? (reg as unknown as PushReg) : undefined;
  },
};

const memoryKey = "billet.push";

// pushMemory keeps who turned this browser on in its local storage; one it cannot read is none.
export const pushMemory: PushMemory = {
  get: () => {
    try {
      const v = JSON.parse(win?.localStorage.getItem(memoryKey) ?? "null") as Partial<Turned> | null;

      return v && typeof v.owner === "number" && typeof v.device === "string" ? { owner: v.owner, device: v.device } : null;
    } catch {
      return null;
    }
  },
  set: (t) => {
    try {
      win?.localStorage.setItem(memoryKey, JSON.stringify(t));
    } catch {
      // A BROWSER THAT KEEPS NOTHING forgets who turned it on, and is ended at its next open: never kept on.
    }
  },
  clear: () => {
    try {
      win?.localStorage.removeItem(memoryKey);
    } catch {
      // NOTHING KEPT, NOTHING TO CLEAR.
    }
  },
};

export const pushApi: PushApi = {
  key: async () => (await ask(api.GET("/api/v1/push/key"))).key,
  subscribe: (body) => ask(api.POST("/api/v1/push/subscriptions", { body })),
};

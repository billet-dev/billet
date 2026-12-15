// This browser's parts web push uses, and the control plane's push routes, for push.ts.
import { api, ask } from "../api/browser";
import { memoryOver, storageOf, workerScope, workerScript, type PushApi, type PushBrowser, type PushReg } from "./push";

const nav: Navigator | undefined = typeof navigator === "undefined" ? undefined : navigator;
const win: (Window & typeof globalThis) | undefined = typeof window === "undefined" ? undefined : window;

// ours says reg is billet's worker's own: its exact scope, and its script where it has one, never another
// worker's whose scope merely covers the address asked.
function ours(reg: ServiceWorkerRegistration | undefined): reg is ServiceWorkerRegistration {
  if (!reg || !win) {
    return false;
  }
  const origin = win.location.origin;
  const workers = [reg.active, reg.waiting, reg.installing].filter((w) => w !== null);

  return reg.scope === origin + workerScope && workers.length > 0 && workers.every((w) => w.scriptURL === origin + workerScript);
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
    // ANOTHER WORKER AT THE SCOPE IS REFUSED BEFORE ANYTHING REPLACES IT.
    const before = await navigator.serviceWorker.getRegistration(workerScope);
    if (before && before.scope === (win?.location.origin ?? "") + workerScope && !ours(before)) {
      throw new Error("another worker holds the push worker's scope");
    }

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

export const pushMemory = memoryOver(storageOf(() => win?.localStorage));

export const pushApi: PushApi = {
  key: async () => (await ask(api.GET("/api/v1/push/key"))).key,
  subscribe: (body) => ask(api.POST("/api/v1/push/subscriptions", { body })),
};

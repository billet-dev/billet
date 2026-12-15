// This browser's parts web push uses, and the control plane's push routes, for push.ts.
import { api, ask } from "../api/browser";
import { workerScope, workerScript, type PushApi, type PushBrowser, type PushReg } from "./push";

const nav: Navigator | undefined = typeof navigator === "undefined" ? undefined : navigator;
const win: (Window & typeof globalThis) | undefined = typeof window === "undefined" ? undefined : window;

export const browserPush: PushBrowser = {
  supported: !!nav && "serviceWorker" in nav && !!win && "PushManager" in win && "Notification" in win,
  permission: () => Notification.permission,
  requestPermission: () => Notification.requestPermission(),
  register: async () => {
    await navigator.serviceWorker.register(workerScript, { scope: workerScope });

    // READY ONCE ACTIVE: a subscription is made through an active worker's registration.
    const reg = await navigator.serviceWorker.getRegistration(workerScope);
    if (!reg) {
      throw new Error("the browser holds no registration for the push worker");
    }

    return (reg.active ? reg : await waitActive(reg)) as unknown as PushReg;
  },
  registered: async () => (await navigator.serviceWorker.getRegistration(workerScope)) as unknown as PushReg | undefined,
};

// waitActive is reg once its worker is active.
function waitActive(reg: ServiceWorkerRegistration): Promise<ServiceWorkerRegistration> {
  const worker = reg.installing ?? reg.waiting;
  if (!worker) {
    return Promise.resolve(reg);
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

export const pushApi: PushApi = {
  key: async () => (await ask(api.GET("/api/v1/push/key"))).key,
  subscribe: (body) => ask(api.POST("/api/v1/push/subscriptions", { body })),
};

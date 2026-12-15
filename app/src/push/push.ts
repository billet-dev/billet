// Web push from the app (#519, ADR-063): this browser's subscription to hear when one of the signed-in
// person's workspaces' coding agent finishes or waits. The control plane decides what is sent; the worker
// (public/install/push-worker.js) shows a push only to the person signed in here, in words that name nothing of
// theirs, so a notification left on a shared browser tells the next person nothing. This file is the
// subscription's life in the page, over the few parts of the browser it uses, so a test hands it stand-ins.
import type { components } from "../api/schema";

export type SubscribeBody = components["schemas"]["api.PushSubscribeRequest"];

// The worker's script and its scope: beside the app's manifest, controlling no page.
export const workerScript = "/install/push-worker.js";
export const workerScope = "/install/";

// A subscription as this file uses one: the Push API's PushSubscription, as far as it reads it.
export interface PushSub {
  options?: { applicationServerKey?: ArrayBuffer | null };
  toJSON(): { endpoint?: string; expirationTime?: number | null; keys?: Record<string, string> };
  unsubscribe(): Promise<boolean>;
}

// A worker's registration as this file uses one.
export interface PushReg {
  pushManager: {
    getSubscription(): Promise<PushSub | null>;
    subscribe(options: { userVisibleOnly: true; applicationServerKey: Uint8Array }): Promise<PushSub>;
  };
  getNotifications(): Promise<{ close(): void }[]>;
}

// The browser as this file uses it.
export interface PushBrowser {
  // supported says the browser holds service workers, the Push API and notifications.
  supported: boolean;
  requestPermission(): Promise<"default" | "granted" | "denied">;
  // register registers the worker at its scope, answering its registration once its worker is active.
  register(): Promise<PushReg>;
  // registered is billet's worker's registration where it is registered already: its exact scope and script,
  // never another worker's whose scope covers the same address.
  registered(): Promise<PushReg | undefined>;
}

// The control plane as this file asks it.
export interface PushApi {
  key(): Promise<string>;
  subscribe(body: SubscribeBody): Promise<unknown>;
}

// What turning notifications on here came to.
export type TurnedOn = "on" | "unsupported" | "refused";

// keyBytes is a base64url key as the bytes the Push API takes.
export function keyBytes(key: string): Uint8Array {
  const padded = key.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (key.length % 4)) % 4);
  const raw = atob(padded);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) {
    out[i] = raw.charCodeAt(i);
  }

  return out;
}

// sameKey says a subscription was made with key, as far as the browser says: one that says nothing is not.
function sameKey(sub: PushSub, key: Uint8Array): boolean {
  const held = sub.options?.applicationServerKey;
  if (!held) {
    return false;
  }
  const bytes = new Uint8Array(held);

  return bytes.length === key.length && bytes.every((b, i) => b === key[i]);
}

// bodyOf is a subscription as the API takes it, the browser's own serialisation.
export function bodyOf(sub: PushSub): SubscribeBody {
  const j = sub.toJSON();
  const p256dh = j.keys?.p256dh;
  const auth = j.keys?.auth;
  if (!j.endpoint || !p256dh || !auth) {
    throw new Error("the browser's subscription holds no endpoint or keys");
  }

  return { endpoint: j.endpoint, keys: { p256dh, auth }, expirationTime: j.expirationTime ?? null };
}

// turnOn asks the person's leave to notify, registers the worker, subscribes this browser with the deployment's
// key (keeping a subscription it holds made with that key, replacing one made with another) and gives it to the
// control plane as the person signed in here, which takes the device from anyone it was given to before: one
// device is one person's at a time, the control plane's rule.
export async function turnOn(b: PushBrowser, api: PushApi): Promise<TurnedOn> {
  if (!b.supported) {
    return "unsupported";
  }
  if ((await b.requestPermission()) !== "granted") {
    return "refused";
  }

  const reg = await b.register();
  const key = keyBytes(await api.key());
  let sub = await reg.pushManager.getSubscription();
  if (sub && !sameKey(sub, key)) {
    await sub.unsubscribe();
    sub = null;
  }
  sub ??= await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
  await api.subscribe(bodyOf(sub));

  return "on";
}

// turnOffHere ends this browser's subscription and closes what it showed, each whatever became of the other, as a
// sign-out does before it leaves and turning off this browser's own device does: the control plane drops the
// session's devices when the session ends, and the browser keeps no subscription for the next person.
export async function turnOffHere(b: PushBrowser): Promise<void> {
  try {
    if (!b.supported) {
      return;
    }
    const reg = await b.registered();
    if (!reg) {
      return;
    }
    await Promise.allSettled([
      reg.getNotifications().then((shown) => shown.forEach((n) => n.close())),
      reg.pushManager.getSubscription().then((sub) => sub?.unsubscribe()),
    ]);
  } catch {
    // NOTHING HERE KEEPS A SIGN-OUT: its session's end drops the device whatever the browser did.
  }
}

// within is p, or undefined once ms have passed, whichever is first: a wait that never ends keeps nothing.
export function within<T>(p: Promise<T>, ms: number): Promise<T | undefined> {
  return Promise.race([p, new Promise<undefined>((resolve) => setTimeout(() => resolve(undefined), ms))]);
}

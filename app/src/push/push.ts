// Web push from the app (#519, ADR-063): this browser's subscription to hear when one of the signed-in
// person's workspaces' coding agent finishes or waits. The control plane decides what is sent; the worker
// (public/install/push-worker.js) shows a push only to the person signed in here. This file is the
// subscription's life in the page, over the few parts of the browser it uses, so a test hands it stand-ins.
//
// A BROWSER IS TURNED ON BY ITS PERSON ALONE, never by the app on its own: the app remembers who turned this
// browser on, and once it opens under anyone else it ends the browser's subscription and closes what it showed,
// rather than giving the subscription to the new person, who never asked for it. The first person's row then
// dies at its push service's 410.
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

// What this browser remembers of who turned it on, and as which device.
export interface Turned {
  owner: number;
  device: string;
}

// Where this browser keeps Turned.
export interface PushMemory {
  get(): Turned | null;
  set(t: Turned): void;
  clear(): void;
}

// The control plane as this file asks it.
export interface PushApi {
  key(): Promise<string>;
  subscribe(body: SubscribeBody): Promise<{ id: string }>;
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

// turnOn asks the person's leave to notify, registers the worker, subscribes this browser with the
// deployment's key (keeping a subscription it holds made with that key, replacing one made with another) and
// gives it to the control plane for owner, the person signed in here, remembering that they turned it on.
export async function turnOn(b: PushBrowser, api: PushApi, mem: PushMemory, owner: number): Promise<TurnedOn> {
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

  const device = await api.subscribe(bodyOf(sub));
  mem.set({ owner, device: device.id });

  return "on";
}

// closeShown closes every notification billet's worker shows here.
async function closeShown(reg: PushReg): Promise<void> {
  for (const n of await reg.getNotifications()) {
    n.close();
  }
}

// forgetOthers is the app opening under person: a subscription this browser holds that person did not turn on
// here is ended, and what it showed closed. It asks nothing and gives nothing to the control plane. A failure
// is said, never thrown: it runs as the app opens.
export async function forgetOthers(b: PushBrowser, mem: PushMemory, person: number): Promise<boolean> {
  try {
    if (!b.supported) {
      return false;
    }
    const turned = mem.get();
    if (turned && turned.owner === person) {
      return false;
    }
    const reg = await b.registered();
    const sub = reg ? await reg.pushManager.getSubscription() : null;
    if (reg) {
      await closeShown(reg);
    }
    await sub?.unsubscribe();
    mem.clear();

    return !!sub;
  } catch {
    return false;
  }
}

// turnOffHere ends this browser's subscription and closes what it showed, as a sign-out does before it leaves
// and turning off this browser's own device does: the control plane drops the session's devices when the
// session ends, and the browser keeps no subscription, and shows nothing, for the next person.
export async function turnOffHere(b: PushBrowser, mem: PushMemory): Promise<void> {
  try {
    mem.clear();
    if (!b.supported) {
      return;
    }
    const reg = await b.registered();
    if (!reg) {
      return;
    }
    await closeShown(reg);
    await (await reg.pushManager.getSubscription())?.unsubscribe();
  } catch {
    // NOTHING HERE KEEPS A SIGN-OUT: its session's end drops the device whatever the browser did.
  }
}

// isThisBrowser says a device of the person's list is this browser's own, as it remembers turning it on.
export function isThisBrowser(mem: PushMemory, device: string): boolean {
  return mem.get()?.device === device;
}

// within is p, or undefined once ms have passed, whichever is first: a wait that never ends keeps nothing.
export function within<T>(p: Promise<T>, ms: number): Promise<T | undefined> {
  return Promise.race([p, new Promise<undefined>((resolve) => setTimeout(() => resolve(undefined), ms))]);
}

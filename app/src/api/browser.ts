// The client as this browser's page holds it: on the page's own origin, the session's
// cookies its only credential, and a session the edge no longer takes sent to sign in again.
import { answer, newApi, signInAgain, type Memory } from "./client";
import { signOut as postSignOut, type SignOutDocument } from "./signout";

// A MEMORY OF THIS PAGE'S OWN where the tab's storage cannot be had, so the guard against
// sending the browser round a sign-in again and again holds whatever the browser allows.
const items = new Map<string, string>();
const pageMemory: Memory = { getItem: (k) => items.get(k) ?? null, setItem: (k, v) => void items.set(k, v) };

function memory(): Memory {
  try {
    const s = window.sessionStorage;
    s.getItem("billet.probe");

    return s;
  } catch {
    return pageMemory;
  }
}

const secure = window.location.protocol === "https:";

export const api = newApi(window.location.origin, undefined, () => document.cookie);

// ask is an API call's answer, or its refusal thrown.
export function ask<T>(call: Promise<{ data?: T; error?: unknown; response: Response }>): Promise<T> {
  return answer(call, () => {
    signInAgain(window.location, memory(), Date.now());
  });
}

// signOut posts the edge's own sign-out form from this page, answering false where the
// browser holds no sign-out token to post.
export function signOut(): boolean {
  return postSignOut(document as unknown as SignOutDocument, secure);
}

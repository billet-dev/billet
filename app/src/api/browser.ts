// The client as this browser's page holds it: on the page's own origin, the session's
// cookies its only credential, and a session the edge no longer takes sent to sign in again.
import { answer, newApi, signInAgain, type Memory } from "./client";
import { signOut as postSignOut, type SignOutDocument } from "./signout";

const forgetful: Memory = { getItem: () => null, setItem: () => {} };

function memory(): Memory {
  try {
    return window.sessionStorage;
  } catch {
    return forgetful;
  }
}

export const api = newApi(window.location.origin, undefined, () => document.cookie);

// ask is an API call's answer, or its refusal thrown.
export function ask<T>(call: Promise<{ data?: T; error?: unknown; response: Response }>): Promise<T> {
  return answer(call, () => {
    signInAgain(window.location, memory(), Date.now());
  });
}

// signOut posts the edge's own sign-out form from this page.
export function signOut(): void {
  postSignOut(document as unknown as SignOutDocument);
}

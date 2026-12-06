// The client as this browser's page holds it: on the page's own origin, the session's
// cookies its only credential, and a session the edge no longer takes sent to sign in again.
import { answer, csrfToken, newApi, signInAgain, type Memory } from "./client";

// The field the edge's sign-out reads a form's CSRF token from (internal/edge's
// signOutFormField), since a form cannot set the header.
export const signOutField = "form_token";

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

// signOut posts the edge's own sign-out form, so the browser lands on the edge's page saying
// it is signed out rather than being signed straight back in. The form carries the session's
// CSRF token from its cookie; with none, the edge refuses it in its own words.
export function signOut(doc: Document = document): void {
  const form = doc.createElement("form");
  form.method = "post";
  form.action = "/auth/sign-out";
  const field = doc.createElement("input");
  field.type = "hidden";
  field.name = signOutField;
  field.value = csrfToken(doc.cookie) ?? "";
  form.appendChild(field);
  doc.body.appendChild(form);
  form.submit();
}

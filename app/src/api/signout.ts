// Signing out from the app: the edge's own sign-out form, posted with the session's CSRF token.
import { csrfToken } from "./client";

// The field the edge's sign-out reads a form's CSRF token from (internal/edge's
// signOutFormField), since a form cannot set the header.
export const signOutField = "form_token";

// The few parts of a document a sign-out uses, so a test hands it a stand-in.
export interface SignOutDocument {
  cookie: string;
  body: { appendChild(node: unknown): unknown };
  createElement(tag: "form"): {
    method: string;
    action: string;
    appendChild(node: unknown): unknown;
    submit(): void;
  };
  createElement(tag: "input"): { type: string; name: string; value: string };
}

// signOut posts the edge's own sign-out form, so the browser lands on the edge's page saying
// it is signed out rather than being signed straight back in. The form carries the session's
// CSRF token from its cookie; with none, the edge refuses it in its own words.
export function signOut(doc: SignOutDocument): void {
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

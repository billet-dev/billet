/**
 * @jest-environment node
 */
import { signOut, signOutField, type SignOutDocument } from "../src/api/signout";

// aDocument is a stand-in for the page's document that records what a sign-out posts.
function aDocument(cookie: string) {
  const posted: { method: string; action: string; fields: { type: string; name: string; value: string }[] }[] = [];
  const appended: unknown[] = [];
  const doc = {
    cookie,
    body: { appendChild: (n: unknown) => appended.push(n) },
    createElement(tag: string) {
      if (tag === "input") {
        return { type: "", name: "", value: "" };
      }
      const form = {
        method: "",
        action: "",
        fields: [] as { type: string; name: string; value: string }[],
        appendChild(n: unknown) {
          form.fields.push(n as { type: string; name: string; value: string });
        },
        submit() {
          if (!appended.includes(form)) {
            throw new Error("a form submitted before it is in the document");
          }
          posted.push({ method: form.method, action: form.action, fields: form.fields });
        },
      };

      return form;
    },
  };

  return { doc: doc as unknown as SignOutDocument, posted };
}

describe("signOut", () => {
  it("posts the edge's sign-out form with the session's CSRF token", () => {
    const { doc, posted } = aDocument("a=1; billet-csrf=tok");

    signOut(doc);

    expect(posted).toEqual([
      { method: "post", action: "/auth/sign-out", fields: [{ type: "hidden", name: signOutField, value: "tok" }] },
    ]);
  });

  it("posts no token it cannot tell is the session's, and the edge refuses it", () => {
    const { doc, posted } = aDocument("billet-csrf=one; billet-csrf=planted");

    signOut(doc);

    expect(posted[0]!.fields[0]!.value).toBe("");
  });
});

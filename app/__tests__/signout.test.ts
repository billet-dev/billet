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
  it("posts the edge's sign-out form with the session's CSRF token, by the scheme's cookie", () => {
    const { doc, posted } = aDocument("a=1; billet-csrf=planted; __Host-billet-csrf=tok");

    expect(signOut(doc, true)).toBe(true);

    expect(posted).toEqual([
      { method: "post", action: "/auth/sign-out", fields: [{ type: "hidden", name: signOutField, value: "tok" }] },
    ]);
  });

  it("posts nothing where it cannot tell the session's token, which the edge would refuse as out of date", () => {
    for (const cookies of ["", "billet-csrf=planted", "__Host-billet-csrf=one; __Host-billet-csrf=two"]) {
      const { doc, posted } = aDocument(cookies);

      expect(signOut(doc, true)).toBe(false);
      expect(posted).toEqual([]);
    }
  });
});

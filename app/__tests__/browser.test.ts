/**
 * @jest-environment jsdom
 */
import { signOut, signOutField } from "../src/api/browser";

describe("signOut", () => {
  afterEach(() => {
    jest.restoreAllMocks();
    document.body.innerHTML = "";
    document.cookie = "billet-csrf=; max-age=0";
  });

  it("posts the edge's sign-out form with the session's CSRF token", () => {
    document.cookie = "billet-csrf=tok";
    let posted: HTMLFormElement | undefined;
    jest.spyOn(HTMLFormElement.prototype, "submit").mockImplementation(function (this: HTMLFormElement) {
      posted = this;
    });

    signOut();

    expect(posted).toBeDefined();
    expect(posted!.method).toBe("post");
    expect(new URL(posted!.action).pathname).toBe("/auth/sign-out");
    const field = posted!.querySelector(`input[name="${signOutField}"]`) as HTMLInputElement;
    expect(field.type).toBe("hidden");
    expect(field.value).toBe("tok");
  });
});

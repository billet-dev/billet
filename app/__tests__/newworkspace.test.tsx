import { fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import { createRequestOf, NewWorkspaceView } from "../src/screens/newworkspace";

const blank = { repository: "", name: "", ref: "", golden: "", prompt: "", mode: "auto" };

describe("a new workspace", () => {
  it("asks for what the form says, an empty optional field left to the API's default", async () => {
    expect(createRequestOf({ ...blank, repository: " acme/web ", name: "fix", golden: " " })).toEqual({
      repository: "acme/web",
      name: "fix",
    });
    expect(createRequestOf({ ...blank, repository: "acme/web", name: "fix", ref: "main", golden: "g-1" })).toEqual({
      repository: "acme/web",
      name: "fix",
      ref: "main",
      golden: "g-1",
    });
  });

  it("asks its task in the person's own words and its mode, and no mode without a task", async () => {
    expect(
      createRequestOf({ ...blank, repository: "acme/web", name: "fix", prompt: "  Fix it.\n", mode: "acceptEdits" }),
    ).toEqual({ repository: "acme/web", name: "fix", prompt: "  Fix it.\n", permission_mode: "acceptEdits" });
    expect(createRequestOf({ ...blank, repository: "acme/web", name: "fix", prompt: "   ", mode: "auto" })).toEqual({
      repository: "acme/web",
      name: "fix",
    });
  });

  it("is asked for only with a repository and a name, and says the API's refusal", async () => {
    const create = jest.fn();
    await render(
      <NewWorkspaceView
        onCreate={create}
        busy={false}
        refusal={new Refusal(403, "forbidden", "GitHub says you may not write acme/web")}
      />,
    );

    const go = screen.getByRole("button", { name: "Create" });
    await fireEvent.press(go);
    expect(create).not.toHaveBeenCalled();

    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/web");
    await fireEvent.changeText(screen.getByLabelText("Name"), "fix-login");
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).toHaveBeenCalledWith({ repository: "acme/web", name: "fix-login" });
    expect(screen.getByText("GitHub says you may not write acme/web")).toBeTruthy();
  });

  it("offers a task's mode once a task is written, auto unless another is chosen", async () => {
    const create = jest.fn();
    await render(<NewWorkspaceView onCreate={create} busy={false} refusal={null} />);

    expect(screen.queryByRole("button", { name: "bypassPermissions" })).toBeNull();
    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/web");
    await fireEvent.changeText(screen.getByLabelText("Name"), "fix-login");
    await fireEvent.changeText(screen.getByLabelText("Task (optional)"), "Fix the login.");
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).toHaveBeenLastCalledWith({
      repository: "acme/web",
      name: "fix-login",
      prompt: "Fix the login.",
      permission_mode: "auto",
    });

    await fireEvent.press(screen.getByRole("button", { name: "acceptEdits" }));
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).toHaveBeenLastCalledWith(expect.objectContaining({ permission_mode: "acceptEdits" }));
  });
});

import { fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import { createRequestOf, NewWorkspaceView } from "../src/screens/newworkspace";

describe("a new workspace", () => {
  it("asks for what the form says, an empty optional field left to the API's default", async () => {
    expect(createRequestOf({ repository: " acme/web ", name: "fix", ref: "", golden: " " })).toEqual({
      repository: "acme/web",
      name: "fix",
    });
    expect(createRequestOf({ repository: "acme/web", name: "fix", ref: "main", golden: "g-1" })).toEqual({
      repository: "acme/web",
      name: "fix",
      ref: "main",
      golden: "g-1",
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
});

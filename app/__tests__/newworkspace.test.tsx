import { fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import { createRequestOf, freeWords, NewWorkspaceView, type HostChoices } from "../src/screens/newworkspace";

const blank = { repository: "", name: "", ref: "", golden: "", prompt: "", mode: "auto", host: "" };

const someHosts: HostChoices = {
  golden: "ab".repeat(16),
  hosts: [
    { name: "ubuntu-01", state: "room" },
    { name: "ubuntu-02", state: "full" },
    { name: "macos-01", state: "no_golden" },
    { name: "ubuntu-03", state: "room" },
  ],
};

// typeIn fills the form's repository and name.
async function typeIn(repository = "acme/web", name = "fix-login") {
  await fireEvent.changeText(screen.getByLabelText("Repository"), repository);
  await fireEvent.changeText(screen.getByLabelText("Name"), name);
}

describe("a new workspace", () => {
  it("asks for what the form says, an empty optional field left to the API's default", async () => {
    expect(createRequestOf({ ...blank, repository: " acme/web ", name: "fix", golden: " " })).toEqual({
      repository: "acme/web",
      name: "fix",
    });
    expect(
      createRequestOf({ ...blank, repository: "acme/web", name: "fix", ref: "main", golden: "g-1", host: "ubuntu-01" }),
    ).toEqual({
      repository: "acme/web",
      name: "fix",
      ref: "main",
      golden: "g-1",
      host: "ubuntu-01",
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

  it("is asked for only once a host with room is chosen, and says the API's refusal", async () => {
    const create = jest.fn();
    const hostsFor = jest.fn(async () => someHosts);
    await render(
      <NewWorkspaceView
        onCreate={create}
        busy={false}
        refusal={new Refusal(403, "forbidden", "GitHub says you may not write acme/web")}
        hostsFor={hostsFor}
      />,
    );

    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).not.toHaveBeenCalled();

    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", false);
    await screen.findByRole("button", { name: "ubuntu-01" });

    // ONLY A HOST WITH ROOM IS A CHOICE; the others say why they are not.
    expect(screen.queryByRole("button", { name: "ubuntu-02" })).toBeNull();
    expect(screen.getByText("ubuntu-02: no room now")).toBeTruthy();
    expect(screen.getByText("macos-01: cannot restore this repository's golden")).toBeTruthy();

    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).not.toHaveBeenCalled();

    await fireEvent.press(screen.getByRole("button", { name: "ubuntu-03" }));
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).toHaveBeenCalledWith({ repository: "acme/web", name: "fix-login", host: "ubuntu-03" });
    expect(screen.getByText("GitHub says you may not write acme/web")).toBeTruthy();
  });

  it("asks the hosts again for another question, and lets go of the host chosen", async () => {
    const create = jest.fn();
    const hostsFor = jest.fn(async () => someHosts);
    await render(<NewWorkspaceView onCreate={create} busy={false} refusal={null} hostsFor={hostsFor} />);

    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    await fireEvent.press(await screen.findByRole("button", { name: "ubuntu-01" }));

    // A TASK IS ANOTHER QUESTION: it needs a newer host.
    await fireEvent.changeText(screen.getByLabelText("Task (optional)"), "Fix the login.");
    expect(screen.queryByRole("button", { name: "ubuntu-01" })).toBeNull();
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).not.toHaveBeenCalled();

    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", true);
    await fireEvent.press(await screen.findByRole("button", { name: "ubuntu-01" }));
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).toHaveBeenLastCalledWith({
      repository: "acme/web",
      name: "fix-login",
      prompt: "Fix the login.",
      permission_mode: "auto",
      host: "ubuntu-01",
    });

    await fireEvent.press(screen.getByRole("button", { name: "acceptEdits" }));
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).toHaveBeenLastCalledWith(expect.objectContaining({ permission_mode: "acceptEdits" }));
  });

  it("says the hosts' refusal, a deployment with none with room, and free figures only where answered", async () => {
    const refused = jest.fn(async () => {
      throw new Refusal(409, "conflict", "no published golden of this repository");
    });
    const { rerender } = await render(
      <NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={refused} />,
    );
    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    expect(await screen.findByText("no published golden of this repository")).toBeTruthy();

    const full: HostChoices = { golden: "ab".repeat(16), hosts: [{ name: "ubuntu-02", state: "full" }] };
    await rerender(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={async () => full} />);
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts again" }));
    expect(await screen.findByText("No host has room for this workspace now; find hosts again later.")).toBeTruthy();

    expect(freeWords({ name: "ubuntu-01", state: "room" })).toBe("");
    expect(freeWords({ name: "ubuntu-01", state: "room", free_vcpu: 0, free_memory_bytes: 0 })).toBe(
      "ubuntu-01: 0 vCPU and 0 B free",
    );
  });
});

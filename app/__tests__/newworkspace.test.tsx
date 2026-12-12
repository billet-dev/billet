import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import { createRequestOf, freeWords, NewWorkspaceView, type HostChoices } from "../src/screens/newworkspace";

const blank = { repository: "", name: "", ref: "", golden: "", prompt: "", mode: "auto", host: "", size: "" };

const someHosts: HostChoices = {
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
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", "", false);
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

  it("asks a size only beside no golden named", async () => {
    expect(createRequestOf({ ...blank, repository: "acme/web", name: "fix", size: "large" })).toEqual({
      repository: "acme/web",
      name: "fix",
      size: "large",
    });
    expect(createRequestOf({ ...blank, repository: "acme/web", name: "fix", golden: "g-1", size: "large" })).toEqual({
      repository: "acme/web",
      name: "fix",
      golden: "g-1",
    });
  });

  it("offers the repository's sizes, asks a size's hosts when it is chosen, and creates of the size judged", async () => {
    const create = jest.fn();
    // EACH SIZE HAS HOSTS OF ITS OWN, so what is shown says which answer it is.
    const sized = (size: string): HostChoices => ({
      hosts: [{ name: size === "large" ? "big-01" : "small-01", state: "room" }],
      size,
      sizes: [
        { name: "small", vcpu: 2, memory_bytes: 4 * 1024 ** 3 },
        { name: "large", vcpu: 8, memory_bytes: 16 * 1024 ** 3 },
      ],
    });
    const hostsFor = jest.fn(async (_r: string, _g: string, size: string) => sized(size === "" ? "small" : size));
    await render(<NewWorkspaceView onCreate={create} busy={false} refusal={null} hostsFor={hostsFor} />);

    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", "", false);
    await screen.findByRole("button", { name: "large" });
    expect(screen.getByText("large: 8 vCPU and 16.0 GiB")).toBeTruthy();

    // A HOST CHOSEN FOR ONE SIZE IS LET GO when another is asked for, and only that size's hosts shown.
    await fireEvent.press(screen.getByRole("button", { name: "small-01" }));
    await fireEvent.press(screen.getByRole("button", { name: "large" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", "large", false);
    await screen.findByRole("button", { name: "big-01" });
    expect(screen.queryByRole("button", { name: "small-01" })).toBeNull();
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).not.toHaveBeenCalled();

    await fireEvent.press(screen.getByRole("button", { name: "big-01" }));
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).toHaveBeenLastCalledWith({ repository: "acme/web", name: "fix-login", host: "big-01", size: "large" });

    // FINDING HOSTS AGAIN asks the size asked for.
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts again" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", "large", false);
  });

  it("asks the size a create would take again once a size is refused", async () => {
    const hostsFor = jest.fn(async (_r: string, _g: string, size: string): Promise<HostChoices> => {
      if (size === "large") {
        throw new Refusal(409, "conflict", "no published golden of this repository is one a create could start from");
      }

      return {
        hosts: [{ name: "small-01", state: "room" }],
        size: "small",
        sizes: [
          { name: "small", vcpu: 2, memory_bytes: 4 * 1024 ** 3 },
          { name: "large", vcpu: 8, memory_bytes: 16 * 1024 ** 3 },
        ],
      };
    });
    await render(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={hostsFor} />);

    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    await fireEvent.press(await screen.findByRole("button", { name: "large" }));
    await screen.findByText("no published golden of this repository is one a create could start from");

    await fireEvent.press(screen.getByRole("button", { name: "Find hosts again" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", "", false);
    await screen.findByRole("button", { name: "small-01" });
  });

  it("asks the same size again when its hosts could not be had", async () => {
    let unavailable = true;
    const hostsFor = jest.fn(async (_r: string, _g: string, size: string): Promise<HostChoices> => {
      if (size === "large" && unavailable) {
        unavailable = false;
        throw new Refusal(503, "unavailable", "the hosts could not be read; try again");
      }

      return {
        hosts: [{ name: size === "large" ? "big-01" : "small-01", state: "room" }],
        size: size === "" ? "small" : size,
        sizes: [
          { name: "small", vcpu: 2, memory_bytes: 4 * 1024 ** 3 },
          { name: "large", vcpu: 8, memory_bytes: 16 * 1024 ** 3 },
        ],
      };
    });
    await render(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={hostsFor} />);

    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    await fireEvent.press(await screen.findByRole("button", { name: "large" }));
    await screen.findByText("the hosts could not be read; try again");

    await fireEvent.press(screen.getByRole("button", { name: "Find hosts again" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", "large", false);
    await screen.findByRole("button", { name: "big-01" });
  });

  it("asks no size beside a golden named, and offers none", async () => {
    const hostsFor = jest.fn(
      async (): Promise<HostChoices> => ({
        hosts: [{ name: "small-01", state: "room" }],
        size: "small",
        sizes: [{ name: "small", vcpu: 2, memory_bytes: 4 * 1024 ** 3 }],
      }),
    );
    await render(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={hostsFor} />);

    await typeIn();
    await fireEvent.changeText(screen.getByLabelText("Golden (optional)"), "g-1");
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    await screen.findByRole("button", { name: "small-01" });
    expect(screen.queryByRole("button", { name: "small" })).toBeNull();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts again" }));
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "g-1", "", false);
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
    expect(hostsFor).toHaveBeenLastCalledWith("acme/web", "", "", true);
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

    const full: HostChoices = { hosts: [{ name: "ubuntu-02", state: "full" }] };
    await rerender(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={async () => full} />);
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts again" }));
    expect(await screen.findByText("No host has room for this workspace now; find hosts again later.")).toBeTruthy();

    expect(freeWords({ name: "ubuntu-01", state: "room" })).toBe("");
    expect(freeWords({ name: "ubuntu-01", state: "room", free_vcpu: 0, free_memory_bytes: 0 })).toBe(
      "ubuntu-01: 0 vCPU and 0 B free",
    );
  });

  it("forgets the host chosen once the question changes, even changed back", async () => {
    const create = jest.fn();
    await render(<NewWorkspaceView onCreate={create} busy={false} refusal={null} hostsFor={async () => someHosts} />);

    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    await fireEvent.press(await screen.findByRole("button", { name: "ubuntu-01" }));

    await fireEvent.changeText(screen.getByLabelText("Task (optional)"), "Fix the login.");
    await fireEvent.changeText(screen.getByLabelText("Task (optional)"), "");
    expect(screen.queryByRole("button", { name: "ubuntu-01" })).toBeNull();
    await fireEvent.press(screen.getByRole("button", { name: "Create" }));
    expect(create).not.toHaveBeenCalled();
  });

  it("takes only the answer to the newest asking, whichever comes back first", async () => {
    const answers: Array<(c: HostChoices) => void> = [];
    const hostsFor = jest.fn(() => new Promise<HostChoices>((resolve) => answers.push(resolve)));
    const answer = (i: number, c: HostChoices) => {
      const resolve = answers[i];
      if (resolve === undefined) {
        throw new Error(`asking ${i} was never made`);
      }
      resolve(c);
    };
    await render(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={hostsFor} />);

    await typeIn("acme/web");
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/api");
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));

    // THE NEWER ANSWER FIRST, THEN THE OLDER: the older is dropped.
    await act(async () => {
      answer(1, { hosts: [{ name: "newer", state: "room" }] });
    });
    await act(async () => {
      answer(0, { hosts: [{ name: "older", state: "room" }] });
    });
    expect(screen.getByRole("button", { name: "newer" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "older" })).toBeNull();
  });

  it("shows a host's free figures where the API answered them, and none where it did not", async () => {
    const withFigures: HostChoices = {
      hosts: [
        { name: "ubuntu-01", state: "room", free_vcpu: 12, free_memory_bytes: 24 * 2 ** 30 },
        { name: "ubuntu-02", state: "full" },
      ],
    };
    await render(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={async () => withFigures} />);
    await typeIn();
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    expect(await screen.findByText("ubuntu-01: 12 vCPU and 24.0 GiB free")).toBeTruthy();
    expect(screen.queryByText(/ubuntu-02: .* free/)).toBeNull();
  });

  it("drops the answer to a question asked before, even when the same question is asked again", async () => {
    const answers: Array<(c: HostChoices) => void> = [];
    const hostsFor = jest.fn(() => new Promise<HostChoices>((resolve) => answers.push(resolve)));
    await render(<NewWorkspaceView onCreate={jest.fn()} busy={false} refusal={null} hostsFor={hostsFor} />);

    // A, THEN B, THEN A AGAIN: the first A's answer, arriving before A is asked again, is dropped by
    // the edit alone.
    await typeIn("acme/web");
    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/api");
    await fireEvent.changeText(screen.getByLabelText("Repository"), "acme/web");

    const first = answers[0];
    if (first === undefined) {
      throw new Error("the hosts were not asked");
    }
    await act(async () => {
      first({ hosts: [{ name: "stale", state: "room" }] });
    });
    expect(screen.queryByRole("button", { name: "stale" })).toBeNull();

    await fireEvent.press(screen.getByRole("button", { name: "Find hosts" }));
    const second = answers[1];
    if (second === undefined) {
      throw new Error("the hosts were not asked again");
    }
    await act(async () => {
      second({ hosts: [{ name: "fresh", state: "room" }] });
    });
    expect(screen.getByRole("button", { name: "fresh" })).toBeTruthy();
  });

  it("forgets the host chosen for a changed golden or a task begun, and keeps it for whitespace and a task reworded", async () => {
    const create = jest.fn();
    await render(<NewWorkspaceView onCreate={create} busy={false} refusal={null} hostsFor={async () => someHosts} />);
    await typeIn();

    const choose = async () => {
      await fireEvent.press(screen.getByRole("button", { name: /^Find hosts/ }));
      await fireEvent.press(await screen.findByRole("button", { name: "ubuntu-01" }));
    };
    // KEPT IS ONE CREATE THAT STILL ASKS FOR THE HOST CHOSEN; forgotten, no create at all, never one
    // without a host.
    const createsOn = async (): Promise<string> => {
      create.mockClear();
      await fireEvent.press(screen.getByRole("button", { name: "Create" }));
      if (create.mock.calls.length === 0) {
        return "no create";
      }
      expect(create).toHaveBeenCalledTimes(1);

      return (create.mock.calls[0][0] as { host?: string }).host ?? "a create without a host";
    };

    await choose();
    await fireEvent.changeText(screen.getByLabelText("Repository"), " acme/web ");
    expect(await createsOn()).toBe("ubuntu-01");

    await fireEvent.changeText(screen.getByLabelText("Golden (optional)"), "g-1");
    expect(await createsOn()).toBe("no create");

    await choose();
    await fireEvent.changeText(screen.getByLabelText("Task (optional)"), "Fix it.");
    expect(await createsOn()).toBe("no create");

    await choose();
    await fireEvent.changeText(screen.getByLabelText("Task (optional)"), "Fix it properly.");
    expect(await createsOn()).toBe("ubuntu-01");
  });
});

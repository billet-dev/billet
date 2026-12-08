import { fireEvent, render, screen } from "@testing-library/react-native";
import { useState } from "react";
import { Pressable, Text } from "react-native";

import { answer, newApi } from "../src/api/client";
import { JobView } from "../src/screens/jobscreen";
import { JobTerminalView } from "../src/screens/jobterminal";
import { aJobRecord } from "./fixtures";

// THE BROWSER'S TERMINAL, AS A STUB that says where it was opened: xterm draws only in a browser.
jest.mock("../src/ui/terminal", () => ({
  terminalOffered: true,
  Terminal: ({ path }: { path: string }) => {
    const { Text: T } = jest.requireActual<typeof import("react-native")>("react-native");

    return <T>{`a terminal at ${path}`}</T>;
  },
}));

const lease = "0123456789abcdef0123456789abcdef";

// A control plane answering the terminal's preflight, counting its asks.
function aControlPlane(status: number, body: unknown) {
  const asked: string[] = [];
  const fetchImpl = (async (req: Request) => {
    asked.push(new URL(req.url).pathname);

    return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return { asked, api: newApi("https://billet.example.com", fetchImpl) };
}

describe("a job's terminal", () => {
  it("asks the API only when the person asks for one, then opens it where the API says", async () => {
    const cp = aControlPlane(200, { attach: "/api/v1/jobs/fedcba9876543210fedcba9876543210/attach" });
    await render(<JobTerminalView lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    expect(cp.asked).toEqual([]);

    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("a terminal at /api/v1/jobs/fedcba9876543210fedcba9876543210/attach")).toBeTruthy();
    expect(cp.asked).toEqual([`/api/v1/jobs/${lease}/terminal`]);
  });

  it("says the API's refusal in its words, with a way to ask again only where it could not tell", async () => {
    const cp = aControlPlane(403, {
      error: { code: "forbidden", message: "a terminal in this job's VM is only for the person who triggered its run" },
    });
    await render(<JobTerminalView lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("a terminal in this job's VM is only for the person who triggered its run")).toBeTruthy();
    expect(screen.getByText("Refused")).toBeTruthy();
    expect(screen.queryByText("Try again")).toBeNull();

    const unsure = aControlPlane(503, { error: { code: "unavailable", message: "could not be told just now; try again" } });
    await render(<JobTerminalView lease={lease} api={unsure.api} ask={(c) => answer(c)} />);
    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("Could not tell")).toBeTruthy();
    await fireEvent.press(screen.getByText("Try again"));
    expect(unsure.asked.length).toBe(2);
  });

  it("says a tier or a deployment that offers none plainly, as nothing refused", async () => {
    const cp = aControlPlane(501, { error: { code: "not_offered", message: "this job's tier offers no terminal in its VM" } });
    await render(<JobTerminalView lease={lease} api={cp.api} ask={(c) => answer(c)} />);
    await fireEvent.press(screen.getByText("Open a terminal"));
    expect(await screen.findByText("this job's tier offers no terminal in its VM")).toBeTruthy();
    expect(screen.queryByText("Refused")).toBeNull();
  });

  it("is offered on a job's page only while its job has started and its lease has not ended", async () => {
    const slot = <Text>the terminal's place</Text>;
    const running = aJobRecord({ conclusion: "", result: "" });
    await render(<JobView rec={running} terminal={slot} />);
    expect(screen.queryByText("the terminal's place")).toBeNull();
    await fireEvent.press(screen.getByTestId("tab-terminal"));
    expect(screen.getByText("the terminal's place")).toBeTruthy();

    for (const rec of [aJobRecord({ conclusion: "done" }), aJobRecord({ conclusion: "", started_at: "" })]) {
      await render(<JobView rec={rec} terminal={slot} />);
      expect(screen.queryByTestId("tab-terminal")).toBeNull();
    }
  });

  it("keeps the terminal's session while another tab is shown, and the log's too", async () => {
    // A SLOT THAT HOLDS STATE, as a terminal's session and a log's reads do: unmounted, it would
    // count from none again.
    function Counter({ name }: { name: string }) {
      const [n, setN] = useState(0);

      return (
        <Pressable role="button" aria-label={`${name} counter`} onPress={() => setN(n + 1)}>
          <Text>{`${name} ${n}`}</Text>
        </Pressable>
      );
    }
    await render(<JobView rec={aJobRecord({ conclusion: "", result: "" })} terminal={<Counter name="shell" />} log={<Counter name="log" />} />);

    await fireEvent.press(screen.getByTestId("tab-terminal"));
    await fireEvent.press(screen.getByRole("button", { name: "shell counter" }));
    await fireEvent.press(screen.getByTestId("tab-log"));
    await fireEvent.press(screen.getByRole("button", { name: "log counter" }));
    await fireEvent.press(screen.getByTestId("tab-terminal"));
    expect(screen.getByText("shell 1")).toBeTruthy();
    await fireEvent.press(screen.getByTestId("tab-log"));
    expect(screen.getByText("log 1")).toBeTruthy();
    // A HIDDEN PANEL IS HIDDEN, never shown beside the one chosen.
    expect(screen.queryByRole("button", { name: "shell counter" })).toBeNull();
  });

  it("shows the overview once the terminal's tab is no longer offered", async () => {
    const slot = <Text>the terminal's place</Text>;
    const { rerender } = await render(<JobView rec={aJobRecord({ conclusion: "", result: "" })} terminal={slot} initial="terminal" />);
    expect(screen.getByText("the terminal's place")).toBeTruthy();

    await rerender(<JobView rec={aJobRecord({ conclusion: "done" })} terminal={slot} initial="terminal" />);
    expect(screen.queryByText("the terminal's place")).toBeNull();
    expect(screen.getByText("Where it ran")).toBeTruthy();
  });
});

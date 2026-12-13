import { act, fireEvent, render, screen } from "@testing-library/react-native";
import { useState } from "react";
import { Text } from "react-native";

import { Frame } from "../src/ui/shell";
import { Palette, paletteChoices, usePaletteKey, type KeyTarget, type PaletteKey } from "../src/ui/palette";

const lease = "0123456789abcdef0123456789ABCDEF";

describe("the command palette's choices", () => {
  it("offers every page when nothing is typed, the fleet's only to who sees it", () => {
    const labels = (fleet: boolean) => paletteChoices("", fleet).map((c) => c.label);
    expect(labels(false)).toEqual(["Overview", "Jobs", "Statistics", "Energy", "Caches", "Sizing", "Alerts", "Logs", "Workspaces", "Schedules", "Account"]);
    expect(labels(false)).not.toContain("Capacity");
    expect(labels(true)).toContain("Capacity");
  });

  it("narrows the pages to those whose names hold what is typed, without case", () => {
    expect(paletteChoices("STAT", false)).toEqual([{ label: "Statistics", hint: "CI", href: "/jobs/stats" }]);
    expect(paletteChoices("nothing like it", false)).toEqual([]);
  });

  it("offers a job by its lease and a run by its repository and number, first", () => {
    expect(paletteChoices(` ${lease} `, false)[0]).toEqual({
      label: "Job 01234567…",
      hint: "by its lease",
      href: `/jobs/${lease.toLowerCase()}`,
    });
    expect(paletteChoices("acme/api#42", false)[0]).toEqual({
      label: "Run 42 of acme/api",
      hint: "by its repository and number",
      href: "/runs/42?repository=acme%2Fapi",
    });
    // NOT A LEASE, NOT A RUN: a lease a character short, a run numbered 0 or with no repository.
    expect(paletteChoices(lease.slice(1), false)).toEqual([]);
    expect(paletteChoices("acme/api#0", false)).toEqual([]);
    expect(paletteChoices("api#42", false)).toEqual([]);
  });
});

describe("the command palette", () => {
  it("goes to the choice pressed, or to the first on Enter, and closes", async () => {
    const onGo = jest.fn();
    const onClose = jest.fn();
    await render(<Palette fleet={false} onGo={onGo} onClose={onClose} />);
    await fireEvent.changeText(screen.getByLabelText("Go to"), "log");
    await fireEvent(screen.getByLabelText("Go to"), "submitEditing");
    expect(onGo).toHaveBeenCalledWith("/logs");
    expect(onClose).toHaveBeenCalledTimes(1);

  });

  it("goes to a choice pressed, not the first, and closes", async () => {
    const onGo = jest.fn();
    const onClose = jest.fn();
    await render(<Palette fleet={false} onGo={onGo} onClose={onClose} />);
    await fireEvent.press(screen.getByLabelText("Sizing, CI"));
    expect(onGo.mock.calls).toEqual([["/sizing"]]);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("moves between its choices with the arrows, and closes on Escape", async () => {
    const onGo = jest.fn();
    const onClose = jest.fn();
    await render(<Palette fleet={false} onGo={onGo} onClose={onClose} />);
    const input = screen.getByLabelText("Go to");
    await fireEvent.changeText(input, "s");
    // JOBS, STATISTICS, CACHES, SIZING, ...: down twice, up once and down again is Caches.
    const prevented = jest.fn();
    const arrow = (key: string, composing: { isComposing?: boolean; keyCode?: number } = {}) =>
      fireEvent(input, "keyPress", { nativeEvent: { key, ...composing }, preventDefault: prevented });
    await arrow("ArrowDown");
    await arrow("ArrowDown");
    await arrow("ArrowUp");
    await arrow("ArrowDown");
    // A KEY WHILE COMPOSING moves nothing and is left to the input method, however the browser says so.
    await arrow("ArrowDown", { isComposing: true });
    await arrow("ArrowDown", { keyCode: 229 });
    expect(screen.getByText("Enter goes to Caches")).toBeTruthy();
    // EACH ARROW THAT MOVED THE CHOICE KEPT THE CARET STILL, the composing ones never.
    expect(prevented).toHaveBeenCalledTimes(4);
    const selected = (label: string) => {
      const p = screen.getByLabelText(label).props;

      return p.accessibilityState?.selected ?? p["aria-selected"];
    };
    expect(selected("Caches, CI")).toBe(true);
    expect(selected("Jobs, CI")).toBe(false);
    await fireEvent(input, "submitEditing");
    expect(onGo).toHaveBeenCalledWith("/caches");

    onClose.mockClear();
    await fireEvent(input, "keyPress", { nativeEvent: { key: "Escape" } });
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("says when nothing goes by what was typed, and goes nowhere on Enter", async () => {
    const onGo = jest.fn();
    await render(<Palette fleet={false} onGo={onGo} onClose={() => {}} />);
    await fireEvent.changeText(screen.getByLabelText("Go to"), "nothing like it");
    expect(screen.getByText("Nothing by that name.")).toBeTruthy();
    await fireEvent(screen.getByLabelText("Go to"), "submitEditing");
    expect(onGo).not.toHaveBeenCalled();
    // KEPT FOCUSED, so a correction is typed at once.
    expect(screen.getByLabelText("Go to").props.blurOnSubmit).toBe(false);
    await fireEvent.changeText(screen.getByLabelText("Go to"), "logs");
    expect(screen.getByText("Enter goes to Logs")).toBeTruthy();
  });
});

// keys is a target of key presses a test presses keys into, holding who listens.
function keys() {
  const listening = new Set<(e: PaletteKey) => void>();
  const target: KeyTarget = {
    addEventListener: (_t, l) => listening.add(l),
    removeEventListener: (_t, l) => listening.delete(l),
  };
  let prevented = 0;
  const press = (k: Partial<PaletteKey> & { key: string }) =>
    act(() => {
      for (const l of listening) {
        l({ ctrlKey: false, metaKey: false, altKey: false, shiftKey: false, preventDefault: () => prevented++, ...k });
      }
    });

  return { target, press, listening, prevented: () => prevented };
}

function Opened({ target }: { target: KeyTarget }) {
  const [open, setOpen] = useState(0);
  usePaletteKey(() => setOpen((n) => n + 1), target);

  return <Text>{`opened ${open}`}</Text>;
}

describe("the palette's key", () => {
  it("opens on Ctrl+K or ⌘K and on nothing else, keeps the browser from its own, and stops listening once gone", async () => {
    const k = keys();
    const { unmount } = await render(<Opened target={k.target} />);
    await k.press({ key: "k", ctrlKey: true });
    await k.press({ key: "K", metaKey: true });
    await k.press({ key: "k" });
    await k.press({ key: "k", ctrlKey: true, shiftKey: true });
    await k.press({ key: "k", metaKey: true, altKey: true });
    await k.press({ key: "j", ctrlKey: true });
    // BOTH CTRL AND ⌘, a key already handled, and Ctrl+K typed into a field are not the palette's.
    await k.press({ key: "k", ctrlKey: true, metaKey: true });
    await k.press({ key: "k", ctrlKey: true, defaultPrevented: true });
    await k.press({ key: "k", ctrlKey: true, target: { tagName: "input" } });
    await k.press({ key: "k", ctrlKey: true, target: { isContentEditable: true } });
    expect(screen.getByText("opened 2")).toBeTruthy();
    expect(k.prevented()).toBe(2);

    await unmount();
    expect(k.listening.size).toBe(0);
  });
});

describe("the palette's button", () => {
  it("opens the palette from the sidebar, and from the narrow menu, closing the menu", async () => {
    const opened = jest.fn();
    const { rerender } = await render(
      <Frame path="/jobs" wide onPalette={opened}>
        <Text>screen</Text>
      </Frame>,
    );
    await fireEvent.press(screen.getByLabelText("Go to a page, a job or a run"));
    expect(opened).toHaveBeenCalledTimes(1);

    await rerender(
      <Frame path="/jobs" wide={false} onPalette={opened}>
        <Text>screen</Text>
      </Frame>,
    );
    await fireEvent.press(screen.getByText("Menu"));
    await fireEvent.press(screen.getByLabelText("Go to a page, a job or a run"));
    expect(opened).toHaveBeenCalledTimes(2);
    expect(screen.queryByText("Statistics")).toBeNull();
  });
});

describe("the palette's choice", () => {
  it("never strays below the first when the list was empty and fills again, and follows focus", async () => {
    const { rerender } = await render(<Palette fleet={false} onGo={() => {}} onClose={() => {}} />);
    const input = screen.getByLabelText("Go to");
    await fireEvent.changeText(input, "cap");
    await fireEvent(input, "keyPress", { nativeEvent: { key: "ArrowDown" }, preventDefault: () => {} });
    await rerender(<Palette fleet onGo={() => {}} onClose={() => {}} />);
    expect(screen.getByText("Enter goes to Capacity")).toBeTruthy();

    await fireEvent.changeText(input, "s");
    await fireEvent(screen.getByLabelText("Schedules, Workspaces"), "focus");
    expect(screen.getByText("Enter goes to Schedules")).toBeTruthy();
  });
});

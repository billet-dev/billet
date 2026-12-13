import { fireEvent, render, screen, within } from "@testing-library/react-native";
import { readFileSync } from "fs";
import { join } from "path";
import { useState } from "react";
import { Pressable, Text, View } from "react-native";

import { rangeTop, RangeBar, share } from "../src/ui/charts";
import { Hint } from "../src/ui/kit";
import { AppearanceSwitch, Frame, Nav, unresolvedWords } from "../src/ui/shell";
import { jobStatus, StatusMark, workspaceStatus, type StatusKind } from "../src/ui/status";
import { appearanceKey, appearanceOf, applyAppearance, chooseAppearance, colors, readAppearance } from "../src/ui/theme";

// marks are the SVG marks a render drew, as the renderer holds them: the testing library looks
// only at React Native's own components, and a mark is the browser's own SVG.
type Drawn = { type: string; props: Record<string, unknown>; children: Drawn[] | null };
const marks = (n: Drawn | Drawn[] | null): Drawn[] =>
  n === null ? [] : Array.isArray(n) ? n.flatMap(marks) : n.type === "svg" ? [n] : marks(n.children);
const drawn = () => marks(screen.toJSON() as unknown as Drawn);

describe("the status vocabulary", () => {
  it("gives each kind a shape of its own, so no two read alike without their colour", async () => {
    const kinds: StatusKind[] = ["waiting", "running", "busy", "ok", "failed", "cancelled", "ended", "paused", "attention", "off", "unknown"];
    await render(
      <View>
        {kinds.map((k) => (
          <StatusMark key={k} kind={k} label="same" />
        ))}
      </View>,
    );
    const all = drawn();
    expect(all).toHaveLength(kinds.length);
    // THE SHAPE ALONE: every colour taken out of what is drawn.
    const shapes = new Set(
      all.map((m) => JSON.stringify(m.children, (k, v) => (k === "style" && v && typeof v === "object" ? { ...v, fill: "", stroke: "" } : v))),
    );
    expect(shapes.size).toBe(kinds.length);
  });

  it("labels a mark that stands alone, and hides one beside its word so the state is heard once", async () => {
    await render(
      <View>
        <StatusMark kind="failed" label="finished · failed" />
        <StatusMark kind="failed" />
      </View>,
    );
    const [alone, beside] = drawn();
    expect(alone?.props["aria-label"]).toBe("finished · failed");
    expect(alone?.props.role).toBe("img");
    expect(beside?.props["aria-hidden"]).toBe(true);
    expect(beside?.props.role).toBeUndefined();
    expect(beside?.props["aria-label"]).toBeUndefined();
  });

  it("draws each settled kind in its own colour: a success never red, a failure never green", async () => {
    const fills = async (kind: StatusKind) => {
      await render(
        <View>
          <StatusMark kind={kind} />
        </View>,
      );
      return JSON.stringify(drawn()[0]);
    };
    expect(await fills("ok")).toContain(colors.ok);
    expect(await fills("ok")).not.toContain(colors.bad);
    expect(await fills("failed")).toContain(colors.bad);
    expect(await fills("failed")).not.toContain(colors.ok);
    expect(await fills("waiting")).toContain(colors.warn);
    expect(await fills("running")).toContain(colors.accent);
  });

  it("reads a finished job's result, and any result it does not know as could-not-tell, never a success", () => {
    expect(jobStatus("finished", "succeeded")).toBe("ok");
    expect(jobStatus("finished", "failed")).toBe("failed");
    expect(jobStatus("finished", "cancelled")).toBe("cancelled");
    expect(jobStatus("finished", "canceled")).toBe("cancelled");
    expect(jobStatus("finished", "skipped")).toBe("unknown");
    expect(jobStatus("finished", "")).toBe("unknown");
    expect(jobStatus("waiting", "")).toBe("waiting");
    expect(jobStatus("running", "")).toBe("running");
    expect(jobStatus("ended", "")).toBe("ended");
    expect(jobStatus("something new", "")).toBe("unknown");
  });

  it("reads a workspace's state", () => {
    expect(workspaceStatus("running")).toBe("running");
    expect(["creating", "resuming", "suspending", "destroying"].map((state) => workspaceStatus(state))).toEqual(["busy", "busy", "busy", "busy"]);
    expect(workspaceStatus("suspended")).toBe("paused");
    expect(workspaceStatus("destroyed")).toBe("off");
    expect(workspaceStatus("failed")).toBe("failed");
    expect(workspaceStatus("store_lost")).toBe("failed");
    expect(workspaceStatus("needs_recovery")).toBe("attention");
    expect(workspaceStatus("running", true)).toBe("busy");
    expect(workspaceStatus("suspended", true)).toBe("paused");
    expect(workspaceStatus("")).toBe("unknown");
  });
});

// A browser's storage and root, recording what was kept and set.
function aPlace(stored: string | null, throws = false) {
  const kept = new Map<string, string>();
  if (stored !== null) kept.set(appearanceKey, stored);
  const attrs = new Map<string, string>();

  return {
    kept,
    attrs,
    localStorage: {
      getItem: (k: string) => {
        if (throws) throw new Error("no storage");
        return kept.get(k) ?? null;
      },
      setItem: (k: string, v: string) => {
        if (throws) throw new Error("no storage");
        kept.set(k, v);
      },
      removeItem: (k: string) => {
        if (throws) throw new Error("no storage");
        kept.delete(k);
      },
    },
    document: { documentElement: { setAttribute: (n: string, v: string) => attrs.set(n, v), removeAttribute: (n: string) => attrs.delete(n) } },
  };
}

describe("an appearance", () => {
  it("is light or the system's as kept, and dark, the default, for anything else", () => {
    expect(appearanceOf("light")).toBe("light");
    expect(appearanceOf("system")).toBe("system");
    expect(appearanceOf("dark")).toBe("dark");
    expect(appearanceOf("Light")).toBe("dark");
    expect(appearanceOf(null)).toBe("dark");
    expect(readAppearance(aPlace("system"))).toBe("system");
    expect(readAppearance(aPlace(null, true))).toBe("dark");
  });

  it("is kept and applied to the root at once, dark by forgetting both", () => {
    const p = aPlace(null);
    chooseAppearance("system", p);
    expect(p.kept.get(appearanceKey)).toBe("system");
    expect(p.attrs.get("data-theme")).toBe("system");
    chooseAppearance("dark", p);
    expect(p.kept.has(appearanceKey)).toBe(false);
    expect(p.attrs.has("data-theme")).toBe(false);
  });

  it("is applied by the app without being kept, dark by taking the attribute away", () => {
    const p = aPlace(null);
    applyAppearance("light", p);
    expect(p.attrs.get("data-theme")).toBe("light");
    expect(p.kept.has(appearanceKey)).toBe(false);
    applyAppearance("dark", p);
    expect(p.attrs.has("data-theme")).toBe(false);
  });

  it("is applied to the page even where it cannot be kept", () => {
    const p = aPlace(null, true);
    chooseAppearance("light", p);
    expect(p.attrs.get("data-theme")).toBe("light");
  });

  it("is chosen in the sidebar from three, the current one pressed", async () => {
    const chosen: string[] = [];
    await render(<AppearanceSwitch value="dark" onChoose={(a) => chosen.push(a)} />);
    expect(screen.getByRole("button", { name: "Dark" }).props["aria-pressed"]).toBe(true);
    expect(screen.getByRole("button", { name: "System" }).props["aria-pressed"]).toBe(false);
    await fireEvent.press(screen.getByText("System"));
    expect(chosen).toEqual(["system"]);
  });
});

describe("the sidebar", () => {
  it("marks the page a path is on, and only it", async () => {
    const cases = [
      ["/jobs", "Jobs"],
      ["/", "Overview"],
      ["/jobs/0123456789abcdef0123456789abcdef", "Jobs"],
      ["/jobs/stats", "Statistics"],
      ["/energy", "Energy"],
      ["/alerts", "Alerts"],
      ["/logs", "Logs"],
      ["/workspaces/ws-1", "Workspaces"],
      ["/workspaces/new", "Workspaces"],
      ["/schedules/new", "Schedules"],
      ["/schedules/0123", "Schedules"],
    ] as const;
    // ONE RENDER OF EVERY CASE SIDE BY SIDE: the renderer drops a router's links from the third
    // separate mount in one test on.
    await render(
      <View>
        {cases.map(([path]) => (
          <View key={path} testID={path}>
            <Nav path={path} />
          </View>
        ))}
      </View>,
    );
    cases.forEach(([path, current]) => {
      const links = within(screen.getByTestId(path)).queryAllByRole("link");
      const on = links.filter((l) => l.props["aria-current"] === "page");
      expect([path, links.length, on.length]).toEqual([path, 10, 1]);
      expect(within(on[0]!).getByText(current)).toBeTruthy();
    });
  });

  it("takes a path as under a link only at a whole segment of it", async () => {
    await render(
      <View>
        <View testID="/jobsx">
          <Nav path="/jobsx" />
        </View>
        <View testID="/alerts-old">
          <Nav path="/alerts-old" />
        </View>
      </View>,
    );
    for (const path of ["/jobsx", "/alerts-old"]) {
      const on = within(screen.getByTestId(path))
        .queryAllByRole("link")
        .filter((l) => l.props["aria-current"] === "page");
      expect([path, on.length]).toEqual([path, 0]);
    }
  });
});

describe("a range chart", () => {
  it("draws every figure on one scale, a figure not recorded as nothing", async () => {
    expect(rangeTop([{ p50: 1, p90: 5, p99: 9 }, { p50: 2, p90: null, p99: 40 }])).toBe(40);
    expect(rangeTop([])).toBe(0);
    expect(share(20, 40)).toBe(50);
    expect(share(80, 40)).toBe(100);
    expect(share(null, 40)).toBe(0);
    expect(share(5, 0)).toBe(0);
    // IN A VIEW: a root whose one child is SVG is a tree the renderer reports as empty.
    await render(
      <View>
        <RangeBar range={{ p50: 1000, p90: 2000, p99: 4000 }} top={4000} label="Ran: p50 1s" />
      </View>,
    );
    const [bar] = drawn();
    expect(bar?.props["aria-label"]).toBe("Ran: p50 1s");
    // TO p50, p50 TO p90, p90 TO p99: a quarter, a quarter, a half of the scale.
    const widths = (bar?.children ?? []).slice(1).map((r: Drawn) => [r.props.x, r.props.width]);
    expect(widths).toEqual([
      [50, 50],
      [25, 25],
      [0, 25],
    ]);
  });

  it("never draws a range backwards, a p90 the data puts below its p50 drawn at the p50", async () => {
    await render(
      <View>
        <RangeBar range={{ p50: 3000, p90: 1000, p99: 4000 }} top={4000} label="odd" />
      </View>,
    );
    const [bar] = drawn();
    const widths = (bar?.children ?? []).slice(1).map((r: Drawn) => [r.props.x, r.props.width]);
    expect(widths).toEqual([
      [75, 25],
      [75, 0],
      [0, 75],
    ]);
  });
});

// A screen that holds something a person typed: its count, and a button that adds to it.
function Held() {
  const [n, setN] = useState(0);

  return (
    <Pressable role="button" onPress={() => setN(n + 1)}>
      <Text>{`held ${n}`}</Text>
    </Pressable>
  );
}

describe("the frame", () => {
  it("keeps the screen it holds when the window crosses into the narrow layout and back", async () => {
    const { rerender } = await render(
      <Frame path="/jobs" wide>
        <Held />
      </Frame>,
    );
    await fireEvent.press(screen.getByText("held 0"));
    expect(screen.getByText("held 1")).toBeTruthy();
    await rerender(
      <Frame path="/jobs" wide={false}>
        <Held />
      </Frame>,
    );
    expect(screen.getByText("held 1")).toBeTruthy();
    await rerender(
      <Frame path="/jobs" wide>
        <Held />
      </Frame>,
    );
    expect(screen.getByText("held 1")).toBeTruthy();
  });

  it("says which names GitHub has not resolved while there are any, and nothing when there are none", async () => {
    const { rerender } = await render(
      <Frame path="/jobs" wide unresolved={[]}>
        <Held />
      </Frame>,
    );
    // THE LIVE REGION IS THERE BEFORE ITS WORDS, a status, and the same one once they come, so a screen
    // reader hears them.
    const region = screen.getByTestId("unresolved");
    expect(region.props.role).toBe("status");
    expect(screen.queryByText(/GitHub has not resolved/)).toBeNull();
    await rerender(
      <Frame path="/jobs" wide unresolved={["globex", "initech/app"]}>
        <Held />
      </Frame>,
    );
    expect(screen.getByTestId("unresolved")).toBe(region);
    expect(
      screen.getByText("GitHub has not resolved globex and initech/app, so job lists and figures may be incomplete until it does."),
    ).toBeTruthy();
    expect(unresolvedWords(["acme"])).toBe("GitHub has not resolved acme, so job lists and figures may be incomplete until it does.");
    expect(unresolvedWords(["a", "b", "c"])).toContain("resolved a, b and c, so");
    expect(unresolvedWords(["a", "b", "c", "d", "e"])).toContain("resolved a, b, c and 2 more, so");
    // A LONG NAME IS CUT, so the sentence and its count stay in sight.
    const long = `acme/${"x".repeat(200)}`;
    expect(unresolvedWords([long, "b", "c", "d"])).toContain("…, b, c and 1 more");
    expect(unresolvedWords([long])).toContain(`resolved ${long.slice(0, 39)}…, so`);
  });

  it("closes the narrow menu on any move, not only its own links", async () => {
    const { rerender } = await render(
      <Frame path="/jobs" wide={false}>
        <Held />
      </Frame>,
    );
    expect(screen.queryByText("Statistics")).toBeNull();
    await fireEvent.press(screen.getByText("Menu"));
    expect(screen.getByText("Statistics")).toBeTruthy();
    await rerender(
      <Frame path="/alerts" wide={false}>
        <Held />
      </Frame>,
    );
    expect(screen.queryByText("Statistics")).toBeNull();
    expect(screen.getByText("Menu")).toBeTruthy();
  });
});

const publicFile = (name: string) => readFileSync(join(__dirname, "..", "public", "assets", "billet", name), "utf8");

describe("the stylesheet and the first paint", () => {
  it("defines every colour the app names in the dark set and both light ones, the two light sets alike", () => {
    const css = publicFile("theme.css");
    // THE BLOCKS THAT DEFINE COLOURS, not those that only use them (the page's, the focus ring's).
    const sets = [...css.matchAll(/\{([^{}]*)\}/g)].map((m) => m[1]!).filter((b) => /--b-[a-z0-9-]+\s*:/.test(b));
    const tokens = (block: string) =>
      Object.fromEntries([...block.matchAll(/(--b-[a-z0-9-]+):\s*([^;]+);/g)].map((m) => [m[1]!, m[2]!.trim()]));
    // The dark set, the default; the chosen light one; and the system's light one.
    expect(sets).toHaveLength(3);
    const [dark, chosenLight, systemLight] = sets.map(tokens);
    const named = Object.values(colors).map((v) => v.replace(/^var\((--b-[a-z0-9-]+)\)$/, "$1"));
    for (const name of named) {
      expect([name, dark![name] !== undefined, chosenLight![name] !== undefined, systemLight![name] !== undefined]).toEqual([name, true, true, true]);
    }
    expect(systemLight).toEqual(chosenLight);
    // THE DEFAULT IS DARK INDEED, never the light set under the dark set's name.
    expect(dark!["--b-bg"]).toBe("#0f1115");
    expect(chosenLight!["--b-bg"]).toBe("#ffffff");
    expect(Object.keys(dark!).sort()).toEqual(Object.keys(chosenLight!).sort());
    // DARK IS THE ROOT'S OWN, light only where the root says so.
    expect(css).toMatch(/^:root \{\n  color-scheme: dark;/m);
    expect(css).toContain(':root[data-theme="light"] {');
    expect(css).toMatch(/@media \(prefers-color-scheme: light\) \{\n  :root\[data-theme="system"\] \{/);
  });

  it("reads the choice the app keeps, under the same key, before the first paint", () => {
    const js = publicFile("appearance.js");
    expect(js).toContain(`"${appearanceKey}"`);
    expect(js).toContain('chosen === "light" || chosen === "system"');
    expect(js).toContain('setAttribute("data-theme", chosen)');
  });
});

describe("a hint", () => {
  it("is shown while its mark is hovered and pinned by pressing it, and its mark is named for what it explains", async () => {
    await render(<Hint about="the counts">Counted once a minute.</Hint>);
    const mark = () => screen.getByRole("button", { name: "About the counts" });
    expect(screen.getByRole("button", { name: "About the counts", expanded: false })).toBe(mark());
    expect(screen.queryByText("Counted once a minute.")).toBeNull();

    await fireEvent(mark(), "hoverIn");
    expect(screen.getByText("Counted once a minute.")).toBeTruthy();
    await fireEvent(mark(), "hoverOut");
    expect(screen.queryByText("Counted once a minute.")).toBeNull();

    // PRESSED SHUT, it stays shut, the keyboard's Enter or Space alike.
    await fireEvent.press(mark());
    expect(screen.getByRole("button", { name: "About the counts", expanded: true })).toBeTruthy();
    await fireEvent(mark(), "hoverOut");
    expect(screen.getByText("Counted once a minute.")).toBeTruthy();
    await fireEvent.press(mark());
    expect(screen.queryByText("Counted once a minute.")).toBeNull();
  });

  it("closes when pressed while hovered, so it never stays over the next control, and opens again on the next hover", async () => {
    await render(<Hint about="the counts">Counted once a minute.</Hint>);
    const mark = () => screen.getByRole("button", { name: "About the counts" });

    await fireEvent(mark(), "hoverIn");
    expect(screen.getByText("Counted once a minute.")).toBeTruthy();
    await fireEvent.press(mark());
    expect(screen.queryByText("Counted once a minute.")).toBeNull();
    expect(screen.getByRole("button", { name: "About the counts", expanded: false })).toBeTruthy();

    await fireEvent(mark(), "hoverOut");
    await fireEvent(mark(), "hoverIn");
    expect(screen.getByText("Counted once a minute.")).toBeTruthy();
  });
});

// billet's visual system (#519): the colours, sizes and spaces every component draws with. A
// colour is the name of a custom property the app's own stylesheet defines in a light and a dark
// set (public/assets/billet/theme.css), so an appearance changes by one attribute on the root and
// nothing re-renders; the policy governs no value set through the CSSOM, which is how
// react-native-web and React set them (measured 2026-12-08 in Chromium 159, Firefox 159 and
// WebKit 27.2: every appearance, nothing refused).

// colors are the tokens. The first seven keep the names screens already use.
export const colors = {
  text: "var(--b-ink)",
  muted: "var(--b-mute)",
  line: "var(--b-line)",
  accent: "var(--b-accent)",
  danger: "var(--b-bad)",
  page: "var(--b-bg)",
  panel: "var(--b-panel)",
  side: "var(--b-side)",
  raise: "var(--b-raise)",
  lineStrong: "var(--b-line-strong)",
  text2: "var(--b-ink-2)",
  accentInk: "var(--b-accent-ink)",
  accentSoft: "var(--b-accent-soft)",
  ok: "var(--b-ok)",
  okSoft: "var(--b-ok-soft)",
  bad: "var(--b-bad)",
  badSoft: "var(--b-bad-soft)",
  warn: "var(--b-warn)",
  warnSoft: "var(--b-warn-soft)",
  quiet: "var(--b-quiet)",
  quietSoft: "var(--b-quiet-soft)",
};

// type is the four sizes text comes in, and the face for ids, commits and commands.
export const type = {
  small: 12,
  body: 14,
  lead: 16,
  title: 22,
  mono: "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace",
};

// space is the one scale distances are taken from.
export const space = { xs: 4, s: 8, m: 12, l: 16, xl: 24, xxl: 32 };

export const radius = 6;

// AN APPEARANCE is the person's choice: the system's, or light or dark whatever the system says.
export type Appearance = "system" | "light" | "dark";

export const appearances: readonly Appearance[] = ["system", "light", "dark"];

// appearanceKey is where the choice is kept, the key public/assets/billet/appearance.js reads
// before the first paint.
export const appearanceKey = "billet.appearance";

// appearanceOf is a stored value as an appearance: anything but light or dark is the system's.
export function appearanceOf(stored: string | null | undefined): Appearance {
  return stored === "light" || stored === "dark" ? stored : "system";
}

interface Place {
  localStorage?: { getItem(k: string): string | null; setItem(k: string, v: string): void; removeItem(k: string): void };
  document?: { documentElement: { setAttribute(n: string, v: string): void; removeAttribute(n: string): void } };
}

function place(): Place {
  return globalThis as unknown as Place;
}

// readAppearance is the choice kept in this browser, the system's where none is or none can be read.
export function readAppearance(where: Place = place()): Appearance {
  try {
    return appearanceOf(where.localStorage?.getItem(appearanceKey));
  } catch {
    return "system";
  }
}

// chooseAppearance keeps a choice and applies it at once: the root's data-theme for light or
// dark, none for the system's.
export function chooseAppearance(a: Appearance, where: Place = place()) {
  try {
    if (a === "system") {
      where.localStorage?.removeItem(appearanceKey);
    } else {
      where.localStorage?.setItem(appearanceKey, a);
    }
  } catch {
    // Not kept, but applied to this page all the same.
  }
  const root = where.document?.documentElement;
  if (a === "system") {
    root?.removeAttribute("data-theme");
  } else {
    root?.setAttribute("data-theme", a);
  }
}

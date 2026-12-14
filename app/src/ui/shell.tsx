// The app's frame (#519): a sidebar of what a person does, grouped as CI and workspaces, with
// their account and the appearance they chose at its foot; a top bar with a menu on a narrow
// screen. Where each link goes and which one is current is decided by the path alone.
import { Link } from "expo-router";
import { useEffect, useState, type ReactNode } from "react";
import { Pressable, StyleSheet, Text, useWindowDimensions, View } from "react-native";

import { appearances, applyAppearance, chooseAppearance, colors, readAppearance, radius, space, type, type Appearance } from "./theme";

// wideFrom is the narrowest window the sidebar is shown in beside the screen.
export const wideFrom = 900;

type Item = { href: string; label: string; current: (path: string) => boolean };

const under = (prefix: string) => (path: string) => path === prefix || path.startsWith(prefix + "/");

// groups are the sidebar's links. Statistics is under /jobs, so Jobs is current on any other job page.
export const groups: { title: string; items: Item[] }[] = [
  {
    title: "CI",
    items: [
      { href: "/", label: "Overview", current: (p) => p === "/" },
      { href: "/jobs", label: "Jobs", current: (p) => under("/jobs")(p) && !under("/jobs/stats")(p) },
      { href: "/jobs/stats", label: "Statistics", current: under("/jobs/stats") },
      { href: "/energy", label: "Energy", current: under("/energy") },
      { href: "/caches", label: "Caches", current: under("/caches") },
      { href: "/sizing", label: "Sizing", current: under("/sizing") },
      { href: "/alerts", label: "Alerts", current: under("/alerts") },
      { href: "/logs", label: "Logs", current: under("/logs") },
    ],
  },
  {
    title: "Workspaces",
    items: [
      { href: "/workspaces", label: "Workspaces", current: under("/workspaces") },
      { href: "/schedules", label: "Schedules", current: under("/schedules") },
    ],
  },
];

// fleetGroup is the deployment's fleet, shown only to a person its session says sees it
// (server.edge.fleet.viewers): the API refuses it to anyone else whatever the sidebar shows.
export const fleetGroup: { title: string; items: Item[] } = {
  title: "Fleet",
  items: [{ href: "/fleet", label: "Capacity", current: under("/fleet") }],
};

export const account: Item = { href: "/account", label: "Account", current: under("/account") };

// Wordmark is billet's name beside its mark: a bar of metal seen end on and along.
export function Wordmark() {
  return (
    <View style={styles.wordmark}>
      <svg width={22} height={16} viewBox="0 0 22 16" role="img" aria-label="billet">
        <rect x={1} y={4} width={20} height={9} rx={2} style={{ fill: colors.text }} />
        <rect x={1} y={4} width={20} height={3} rx={1.5} style={{ fill: colors.accent }} />
      </svg>
      <Text style={styles.wordmarkText}>billet</Text>
    </View>
  );
}

function NavLink({ item, path, onNavigate }: { item: Item; path: string; onNavigate?: () => void }) {
  const on = item.current(path);
  const [hovered, setHovered] = useState(false);

  // ONE FLATTENED STYLE, NEVER A LIST OR A FUNCTION OF THE PRESS'S STATE: the link hands its
  // child's props on through expo-router's Slot, which drops a style it is not given flat
  // (measured in the export, 2026-12-08: the links lost their padding and their highlight).
  return (
    <Link href={item.href as never} asChild>
      <Pressable
        role="link"
        aria-current={on ? "page" : undefined}
        onPress={onNavigate}
        onHoverIn={() => setHovered(true)}
        onHoverOut={() => setHovered(false)}
        style={StyleSheet.flatten([styles.link, hovered && !on ? styles.linkHover : null, on ? styles.linkOn : null])}
      >
        <Text style={[styles.linkText, on ? styles.linkTextOn : null]}>{item.label}</Text>
      </Pressable>
    </Link>
  );
}

// Nav is the sidebar's links for path, each group under its title, the fleet's only where fleet.
export function Nav({ path, onNavigate, fleet = false }: { path: string; onNavigate?: () => void; fleet?: boolean }) {
  return (
    <View role="navigation" aria-label="billet" style={styles.nav}>
      {(fleet ? [...groups, fleetGroup] : groups).map((g) => (
        <View key={g.title} style={styles.group}>
          <Text style={styles.groupTitle}>{g.title}</Text>
          {g.items.map((i) => (
            <NavLink key={i.href} item={i} path={path} onNavigate={onNavigate} />
          ))}
        </View>
      ))}
    </View>
  );
}

const appearanceWords: Record<Appearance, string> = { system: "System", light: "Light", dark: "Dark" };

// AppearanceSwitch is the person's choice of appearance, kept in this browser.
export function AppearanceSwitch({ value, onChoose }: { value: Appearance; onChoose: (a: Appearance) => void }) {
  return (
    <View role="group" aria-label="Appearance" style={styles.switch}>
      {appearances.map((a) => (
        <Pressable
          key={a}
          role="button"
          aria-pressed={a === value}
          onPress={() => onChoose(a)}
          style={[styles.switchOption, a === value ? styles.switchOn : null]}
        >
          <Text style={[styles.switchText, a === value ? styles.switchTextOn : null]}>{appearanceWords[a]}</Text>
        </Pressable>
      ))}
    </View>
  );
}

function useAppearance(): [Appearance, (a: Appearance) => void] {
  const [value, setValue] = useState<Appearance>(() => readAppearance());
  // APPLIED BY THE APP TOO, should the first-paint script not have run: the choice kept, never a
  // light person's page left dark.
  useEffect(() => applyAppearance(value), []);

  return [
    value,
    (a) => {
      chooseAppearance(a);
      setValue(a);
    },
  ];
}

function Foot({ path, onNavigate }: { path: string; onNavigate?: () => void }) {
  const [appearance, choose] = useAppearance();

  return (
    <View style={styles.foot}>
      <NavLink item={account} path={path} onNavigate={onNavigate} />
      <AppearanceSwitch value={appearance} onChoose={choose} />
    </View>
  );
}

// Shell is the frame around every screen, on the window's width.
export function Shell({
  path,
  fleet = false,
  unresolved = [],
  onPalette,
  children,
}: {
  path: string;
  fleet?: boolean;
  unresolved?: string[];
  onPalette?: () => void;
  children: ReactNode;
}) {
  const { width } = useWindowDimensions();

  return (
    <Frame path={path} wide={width >= wideFrom} fleet={fleet} unresolved={unresolved} onPalette={onPalette}>
      {children}
    </Frame>
  );
}

// unresolvedShown is how many names the banner lists before counting the rest, and unresolvedLength how
// long each may be before it is cut, so a grant of many names, or of long ones, never pushes the screen
// out of reach.
const unresolvedShown = 3;
const unresolvedLength = 40;

function cut(name: string): string {
  return name.length > unresolvedLength ? `${name.slice(0, unresolvedLength - 1)}…` : name;
}

// unresolvedWords says which of the names a person may see GitHub has not resolved to its ids, and
// that lists and figures may leave out jobs of them until it does (#1996).
export function unresolvedWords(names: string[]): string {
  const shown = names.slice(0, unresolvedShown).map(cut);
  const more = names.length - shown.length;
  const parts = more > 0 ? [...shown, `${more} more`] : shown;
  const listed = parts.length === 1 ? parts[0] : `${parts.slice(0, -1).join(", ")} and ${parts[parts.length - 1]}`;

  return `GitHub has not resolved ${listed}, so job lists and figures may be incomplete until it does.`;
}

// PaletteButton opens the command palette, which Ctrl+K or ⌘K also opens.
function PaletteButton({ onPress }: { onPress: () => void }) {
  return (
    <Pressable role="button" aria-label="Go to a page, a job or a run" aria-keyshortcuts="Control+K Meta+K" onPress={onPress} style={styles.palette}>
      <Text style={styles.paletteText}>Go to…</Text>
      <Text style={styles.paletteKey}>⌘K</Text>
    </Pressable>
  );
}

// Frame is the sidebar beside the screen when wide, a top bar with a menu above it when not.
// THE SCREEN KEEPS ONE PLACE IN BOTH, by its key, so a window crossing wideFrom (a resize, a
// zoom, a tablet turned) never mounts it again and loses what it held: a form half typed, an open
// terminal.
export function Frame({
  path,
  wide,
  fleet = false,
  unresolved = [],
  onPalette,
  children,
}: {
  path: string;
  wide: boolean;
  fleet?: boolean;
  unresolved?: string[];
  onPalette?: () => void;
  children: ReactNode;
}) {
  const [open, setOpen] = useState(false);

  // THE MENU CLOSES ON ANY MOVE, its own links', a link in a screen's or the browser's back.
  useEffect(() => setOpen(false), [path]);

  return (
    <View style={wide ? styles.frame : styles.narrow}>
      {wide ? (
        <View key="side" style={styles.side}>
          <Wordmark />
          {onPalette ? <PaletteButton onPress={onPalette} /> : null}
          <Nav path={path} fleet={fleet} />
          <Foot path={path} />
        </View>
      ) : (
        <View key="top" style={styles.top}>
          <Wordmark />
          <Pressable
            role="button"
            aria-expanded={open}
            aria-controls="billet-menu"
            onPress={() => setOpen(!open)}
            style={styles.menu}
          >
            <Text style={styles.linkText}>{open ? "Close" : "Menu"}</Text>
          </Pressable>
        </View>
      )}
      {!wide && open ? (
        <View key="drawer" nativeID="billet-menu" style={styles.drawer}>
          {onPalette ? (
            <PaletteButton
              onPress={() => {
                setOpen(false);
                onPalette();
              }}
            />
          ) : null}
          <Nav path={path} fleet={fleet} onNavigate={() => setOpen(false)} />
          <Foot path={path} onNavigate={() => setOpen(false)} />
        </View>
      ) : null}
      <View key="main" style={styles.main}>
        {/* A LIVE REGION MOUNTED FROM THE FIRST RENDER, so a screen reader hears the words it is given. */}
        <View testID="unresolved" role="status" style={unresolved.length > 0 ? styles.unresolved : undefined}>
          {unresolved.length > 0 ? (
            <Text numberOfLines={3} style={styles.unresolvedText}>
              {unresolvedWords(unresolved)}
            </Text>
          ) : null}
        </View>
        {children}
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  unresolved: {
    backgroundColor: colors.warnSoft,
    borderBottomWidth: 1,
    borderBottomColor: colors.warn,
    paddingVertical: space.s,
    paddingHorizontal: space.l,
  },
  unresolvedText: { color: colors.text, fontSize: type.body },
  palette: {
    flexDirection: "row",
    justifyContent: "space-between",
    alignItems: "center",
    paddingVertical: 6,
    paddingHorizontal: space.s,
    borderWidth: 1,
    borderColor: colors.line,
    borderRadius: radius,
  },
  paletteText: { fontSize: type.small, color: colors.muted },
  paletteKey: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  frame: { flex: 1, flexDirection: "row", backgroundColor: colors.page },
  narrow: { flex: 1, backgroundColor: colors.page },
  side: {
    width: 232,
    backgroundColor: colors.side,
    borderRightWidth: 1,
    borderRightColor: colors.line,
    paddingVertical: space.l,
    paddingHorizontal: space.m,
    gap: space.xl,
  },
  main: { flex: 1, minWidth: 0, backgroundColor: colors.page },
  wordmark: { flexDirection: "row", alignItems: "center", gap: space.s, paddingHorizontal: space.s },
  wordmarkText: { fontSize: 18, fontWeight: "700", color: colors.text, letterSpacing: -0.3 },
  nav: { gap: space.l, flex: 1 },
  group: { gap: 2 },
  groupTitle: { fontSize: type.small, fontWeight: "600", color: colors.muted, paddingHorizontal: space.s, paddingBottom: space.xs },
  link: { paddingVertical: 7, paddingHorizontal: space.s, borderRadius: radius },
  linkHover: { backgroundColor: colors.quietSoft },
  linkOn: { backgroundColor: colors.accentSoft },
  linkText: { fontSize: type.body, color: colors.text2 },
  linkTextOn: { color: colors.text, fontWeight: "600" },
  foot: { gap: space.m },
  switch: { flexDirection: "row", borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden" },
  switchOption: { flex: 1, paddingVertical: 5, alignItems: "center" },
  switchOn: { backgroundColor: colors.raise },
  switchText: { fontSize: type.small, color: colors.muted },
  switchTextOn: { color: colors.text, fontWeight: "600" },
  top: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    paddingVertical: space.s,
    paddingHorizontal: space.l,
    borderBottomWidth: 1,
    borderBottomColor: colors.line,
    backgroundColor: colors.side,
  },
  menu: { paddingVertical: 6, paddingHorizontal: space.m, borderRadius: radius, borderWidth: 1, borderColor: colors.line },
  drawer: { padding: space.l, gap: space.l, borderBottomWidth: 1, borderBottomColor: colors.line, backgroundColor: colors.side },
});

// The command palette (#519): a box, opened by Ctrl+K or ⌘K or its button in the sidebar, that goes
// to a page by its name, a job by its lease, or a run by its repository and number, typed as
// owner/name#123. It decides nothing: each choice is a link to a page that asks the API itself, so
// a lease or a run the person may not see answers there as one that does not exist.
import { useEffect, useRef, useState, type ComponentRef } from "react";
import { Pressable, ScrollView, StyleSheet, Text, TextInput, View } from "react-native";

import { account, fleetGroup, groups } from "./shell";
import { colors, radius, space, type } from "./theme";

export interface Choice {
  label: string;
  hint: string;
  href: string;
}

// The most choices shown at once; a longer list is narrowed by typing.
const shownMost = 12;

const leasePattern = /^[0-9a-f]{32}$/i;
const runPattern = /^([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+)#([1-9][0-9]{0,18})$/;

// paletteChoices is what the palette offers for what was typed: a job or a run it names first, then
// the pages whose names hold it, the fleet's only where the person sees the fleet.
export function paletteChoices(typed: string, fleet: boolean): Choice[] {
  const q = typed.trim();
  const out: Choice[] = [];
  if (leasePattern.test(q)) {
    out.push({ label: `Job ${q.toLowerCase().slice(0, 8)}…`, hint: "by its lease", href: `/jobs/${q.toLowerCase()}` });
  }
  const run = runPattern.exec(q);
  if (run) {
    out.push({
      label: `Run ${run[2]} of ${run[1]}`,
      hint: "by its repository and number",
      href: `/runs/${run[2]}?repository=${encodeURIComponent(run[1]!)}`,
    });
  }
  const pages = [...groups, ...(fleet ? [fleetGroup] : [])].flatMap((g) => g.items.map((i) => ({ ...i, group: g.title })));
  pages.push({ ...account, group: "" });
  const lower = q.toLowerCase();
  for (const p of pages) {
    if (lower === "" || p.label.toLowerCase().includes(lower)) {
      out.push({ label: p.label, hint: p.group, href: p.href });
    }
  }

  return out.slice(0, shownMost);
}

// A KeyTarget is where key presses are heard: the browser's window, or a test's own.
export interface KeyTarget {
  addEventListener(type: "keydown", listener: (e: PaletteKey) => void): void;
  removeEventListener(type: "keydown", listener: (e: PaletteKey) => void): void;
}

// A PaletteKey is what a key press says, as much of it as the palette reads.
export interface PaletteKey {
  key: string;
  ctrlKey: boolean;
  metaKey: boolean;
  altKey: boolean;
  shiftKey: boolean;
  defaultPrevented?: boolean;
  target?: unknown;
  preventDefault(): void;
}

// editable says a key was pressed in something the person types into, whose own Ctrl+K is theirs.
function editable(target: unknown): boolean {
  const el = target as { tagName?: string; isContentEditable?: boolean } | null | undefined;
  const tag = el?.tagName?.toUpperCase();

  return el?.isContentEditable === true || tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT";
}

const browserKeys = (): KeyTarget | undefined =>
  typeof window !== "undefined" && typeof window.addEventListener === "function" ? (window as unknown as KeyTarget) : undefined;

// usePaletteKey opens the palette on Ctrl+K or ⌘K, wherever the page's focus is, and nothing else.
export function usePaletteKey(open: () => void, target: KeyTarget | undefined = browserKeys()) {
  useEffect(() => {
    if (!target) {
      return;
    }
    const onKey = (e: PaletteKey) => {
      // EXACTLY ONE OF CTRL AND ⌘, and never a key already handled or typed into a field.
      if (e.metaKey !== e.ctrlKey && !e.altKey && !e.shiftKey && e.key.toLowerCase() === "k" && !e.defaultPrevented && !editable(e.target)) {
        e.preventDefault();
        open();
      }
    };
    target.addEventListener("keydown", onKey);

    return () => target.removeEventListener("keydown", onKey);
  }, [open, target]);
}

// Palette is the box itself, over the page while open: Escape or its backdrop closes it, the arrows
// move between its choices and Enter goes to the one chosen.
export function Palette({ fleet, onGo, onClose }: { fleet: boolean; onGo: (href: string) => void; onClose: () => void }) {
  const [typed, setTyped] = useState("");
  const [at, setAt] = useState(0);
  const choices = paletteChoices(typed, fleet);
  // NEVER BELOW THE FIRST NOR PAST THE LAST, whatever the list became since the arrows moved.
  const chosen = Math.max(0, Math.min(at, choices.length - 1));
  // THE CHOSEN ROW KEPT IN SIGHT as the arrows move it, by where each row was laid out.
  const list = useRef<ComponentRef<typeof ScrollView>>(null);
  const rows = useRef<number[]>([]);
  useEffect(() => {
    const y = rows.current[chosen];
    if (y !== undefined) {
      list.current?.scrollTo({ y: Math.max(0, y - 8), animated: false });
    }
  }, [chosen]);
  const go = (c: Choice | undefined) => {
    if (c) {
      onClose();
      onGo(c.href);
    }
  };

  return (
    <View style={styles.backdrop}>
      <Pressable aria-label="Close" onPress={onClose} style={styles.dismiss} />
      <View role="dialog" aria-modal aria-label="Command palette" style={styles.box}>
        <TextInput
          autoFocus
          aria-label="Go to"
          placeholder="A page, a job's lease, or owner/name#run"
          placeholderTextColor={colors.muted}
          value={typed}
          onChangeText={(t) => {
            setTyped(t);
            setAt(0);
          }}
          onKeyPress={(e) => {
            const { key, isComposing, keyCode } = e.nativeEvent as { key: string; isComposing?: boolean; keyCode?: number };
            // A KEY WHILE AN INPUT METHOD COMPOSES is its own: Escape cancels a candidate, the arrows choose one.
            // Browsers say so by isComposing or by keyCode 229.
            if (isComposing || keyCode === 229) {
              return;
            }
            if (key === "Escape") {
              onClose();
            } else if (key === "ArrowDown" || key === "ArrowUp") {
              // THE CHOICE MOVES, never the caret as well.
              e.preventDefault();
              setAt(key === "ArrowDown" ? Math.min(chosen + 1, choices.length - 1) : Math.max(chosen - 1, 0));
            }
          }}
          // KEPT FOCUSED on Enter, so a person goes on typing where nothing matched.
          blurOnSubmit={false}
          onSubmitEditing={() => go(choices[chosen])}
          style={styles.input}
        />
        {/* WHERE ENTER GOES, said to everyone and told to a screen reader as it changes. */}
        <Text aria-live="polite" style={styles.none}>
          {choices.length === 0 ? "Nothing by that name." : `Enter goes to ${choices[chosen]!.label}`}
        </Text>
        <ScrollView ref={list} role="list" aria-label="Choices" style={styles.list} keyboardShouldPersistTaps="handled">
          {choices.map((c, i) => (
            <Pressable
              key={c.href}
              role="button"
              aria-selected={i === chosen}
              aria-label={`${c.label}${c.hint ? `, ${c.hint}` : ""}`}
              onPress={() => go(c)}
              // A CHOICE FOCUSED IS THE CHOICE, so the line says where Enter goes from there.
              onFocus={() => setAt(i)}
              onLayout={(e) => {
                rows.current[i] = e.nativeEvent.layout.y;
              }}
              style={[styles.choice, i === chosen ? styles.chosen : null]}
            >
              <Text style={styles.label}>{c.label}</Text>
              {c.hint ? <Text style={styles.hint}>{c.hint}</Text> : null}
            </Pressable>
          ))}
        </ScrollView>
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  backdrop: { position: "absolute", top: 0, left: 0, right: 0, bottom: 0, zIndex: 50, alignItems: "center", paddingTop: 96 },
  dismiss: { position: "absolute", top: 0, left: 0, right: 0, bottom: 0, backgroundColor: colors.page, opacity: 0.7 },
  box: {
    width: "90%",
    maxWidth: 560,
    // NEVER TALLER THAN THE WINDOW LEAVES IT, its choices scrolling within it.
    maxHeight: "80%",
    gap: space.xs,
    padding: space.s,
    borderWidth: 1,
    borderColor: colors.lineStrong,
    borderRadius: radius,
    backgroundColor: colors.panel,
  },
  input: {
    fontSize: type.lead,
    color: colors.text,
    paddingVertical: space.s,
    paddingHorizontal: space.m,
    borderBottomWidth: 1,
    borderBottomColor: colors.line,
  },
  none: { fontSize: type.small, color: colors.muted, paddingHorizontal: space.m, paddingVertical: space.xs },
  list: { flexShrink: 1 },
  choice: { flexDirection: "row", justifyContent: "space-between", alignItems: "center", paddingVertical: space.s, paddingHorizontal: space.m, borderRadius: radius },
  chosen: { backgroundColor: colors.accentSoft },
  label: { fontSize: type.body, color: colors.text },
  hint: { fontSize: type.small, color: colors.muted },
});

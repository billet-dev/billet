// Tabs are a page's parts, one shown at a time: a tablist whose current tab says it is selected,
// each with a count beside its name where the page gives one.
import { Pressable, StyleSheet, Text, View } from "react-native";

import { colors, radius, space, type } from "./theme";

export interface Tab<K extends string> {
  key: K;
  title: string;
  // count is said beside the title, in tone when it marks something to look at, and named in the
  // tab's own name, so it is never told by its colour alone; none is left out.
  count?: { n: number; shown: string; tone?: string; label: string };
}

// tabIds are the ids of a tab and its panel, scoped by the page's own prefix so two pages kept
// mounted never share one.
export function tabIds(prefix: string, key: string): { tab: string; panel: string } {
  return { tab: `${prefix}-tab-${key}`, panel: `${prefix}-panel-${key}` };
}

export function Tabs<K extends string>({
  label,
  tabs,
  current,
  onChoose,
  prefix,
  panels,
}: {
  label: string;
  tabs: Tab<K>[];
  current: K;
  onChoose: (k: K) => void;
  prefix: string;
  // panels are the tabs whose panels are mounted, the only ones a tab may say it controls.
  panels: ReadonlySet<K>;
}) {
  return (
    <View role="tablist" aria-label={label} style={styles.list}>
      {tabs.map((t) => {
        const on = t.key === current;
        const ids = tabIds(prefix, t.key);

        return (
          <Pressable
            key={t.key}
            role="tab"
            id={ids.tab}
            aria-selected={on}
            aria-label={t.count ? `${t.title}, ${t.count.label}` : t.title}
            {...(panels.has(t.key) ? { "aria-controls": ids.panel } : {})}
            testID={`tab-${t.key}`}
            onPress={() => onChoose(t.key)}
            style={StyleSheet.flatten([styles.tab, on ? styles.tabOn : null])}
          >
            <Text style={[styles.title, on ? styles.titleOn : null]}>{t.title}</Text>
            {t.count ? (
              <Text style={[styles.count, t.count.tone ? { color: t.count.tone, borderColor: t.count.tone } : null]}>{t.count.shown}</Text>
            ) : null}
          </Pressable>
        );
      })}
    </View>
  );
}

const styles = StyleSheet.create({
  list: { flexDirection: "row", flexWrap: "wrap", gap: space.xs, borderBottomWidth: 1, borderBottomColor: colors.line },
  tab: {
    flexDirection: "row",
    alignItems: "center",
    gap: 6,
    paddingVertical: space.s,
    paddingHorizontal: space.m,
    borderBottomWidth: 2,
    borderBottomColor: "transparent",
    marginBottom: -1,
  },
  tabOn: { borderBottomColor: colors.accent },
  title: { fontSize: type.body, fontWeight: "500", color: colors.muted },
  titleOn: { color: colors.text },
  count: {
    fontSize: type.small,
    color: colors.muted,
    borderWidth: 1,
    borderColor: colors.line,
    borderRadius: radius,
    paddingHorizontal: 5,
  },
});

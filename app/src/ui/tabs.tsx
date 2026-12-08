// Tabs are a page's parts, one shown at a time: a tablist whose current tab says it is selected,
// each with a count beside its name where the page gives one.
import { Pressable, StyleSheet, Text, View } from "react-native";

import { colors, radius, space, type } from "./theme";

export interface Tab<K extends string> {
  key: K;
  title: string;
  // count is said beside the title, in tone when it marks something to look at, and heard as its
  // label, so it is never told by its colour alone; none is left out.
  count?: { n: number; tone?: string; label: string };
}

export function Tabs<K extends string>({ label, tabs, current, onChoose }: { label: string; tabs: Tab<K>[]; current: K; onChoose: (k: K) => void }) {
  return (
    <View role="tablist" aria-label={label} style={styles.list}>
      {tabs.map((t) => {
        const on = t.key === current;

        return (
          <Pressable
            key={t.key}
            role="tab"
            aria-selected={on}
            aria-controls={`panel-${t.key}`}
            nativeID={`tab-${t.key}`}
            testID={`tab-${t.key}`}
            onPress={() => onChoose(t.key)}
            style={StyleSheet.flatten([styles.tab, on ? styles.tabOn : null])}
          >
            <Text style={[styles.title, on ? styles.titleOn : null]}>{t.title}</Text>
            {t.count ? (
              <Text aria-label={t.count.label} style={[styles.count, t.count.tone ? { color: t.count.tone, borderColor: t.count.tone } : null]}>
                {String(t.count.n)}
              </Text>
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

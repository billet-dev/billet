// The facts a page's header carries, side by side, and a job's steps laid across the same axis as
// the charts or rows under them (#519).
import { StyleSheet, Text, View } from "react-native";

import type { Strip } from "../jobs/strip";
import { colors, radius, space, type } from "./theme";

// Facts are a header's labelled values, side by side, wrapping on a narrow screen.
export function Facts({ items }: { items: readonly { label: string; value: string }[] }) {
  return (
    <View style={styles.facts} role="list" aria-label="Facts">
      {items.map((f) => (
        <View key={f.label} style={styles.fact} role="listitem">
          <Text style={styles.factLabel}>{f.label}</Text>
          <Text style={styles.factValue} numberOfLines={1}>
            {f.value}
          </Text>
        </View>
      ))}
    </View>
  );
}

// StepStrip draws a strip's segments across the full width, each named where it has room and
// titled with its name always; what it could not place is said under it.
export function StepStrip({ strip, label }: { strip: Strip; label: string }) {
  if (strip.segments.length === 0 && strip.unplaced === 0 && strip.cut.dropped === 0 && !strip.cut.partial) {
    return null;
  }

  return (
    <View style={styles.stripBox}>
      <Text style={styles.stripLabel}>{label}</Text>
      <View style={styles.strip} role="list" aria-label={label}>
        {strip.segments.map((s, i) => (
          <View
            key={`${i}-${s.name}`}
            role="listitem"
            aria-label={s.name}
            data-part="step"
            style={[styles.segment, { left: `${s.from * 100}%`, width: `${Math.max(0.2, (s.to - s.from) * 100)}%` }, i % 2 === 1 ? styles.segmentAlt : null]}
          >
            <Text style={styles.segmentText} numberOfLines={1}>
              {s.name}
            </Text>
          </View>
        ))}
      </View>
      {strip.cut.dropped > 0 ? (
        <Text style={styles.stripNote}>{`Its VM's report left out ${strip.cut.dropped} later ${strip.cut.dropped === 1 ? "step" : "steps"}, so the last step it kept is not drawn: nothing says when it ended.`}</Text>
      ) : null}
      {strip.cut.dropped === 0 && strip.cut.partial ? (
        <Text style={styles.stripNote}>Its VM's report may have ended early, so the last step it holds is not drawn: nothing says when it ended.</Text>
      ) : null}
      {strip.unplaced > 0 ? (
        <Text style={styles.stripNote}>{`${strip.unplaced} ${strip.unplaced === 1 ? "step" : "steps"} not drawn: outside this time, or marked before the step ahead of it.`}</Text>
      ) : null}
    </View>
  );
}

const styles = StyleSheet.create({
  facts: { flexDirection: "row", flexWrap: "wrap", columnGap: space.xl, rowGap: space.s },
  fact: { gap: 2, maxWidth: 280 },
  factLabel: { fontSize: type.small, color: colors.muted },
  factValue: { fontSize: type.body, color: colors.text },
  stripBox: { gap: space.xs },
  stripLabel: { fontSize: type.small, color: colors.muted },
  strip: { position: "relative", height: 24, borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  segment: { position: "absolute", top: 0, bottom: 0, justifyContent: "center", paddingHorizontal: space.xs, backgroundColor: colors.accentSoft, borderRightWidth: 1, borderRightColor: colors.page },
  segmentAlt: { backgroundColor: colors.quietSoft },
  segmentText: { fontSize: type.small, color: colors.text },
  stripNote: { fontSize: type.small, color: colors.muted },
});

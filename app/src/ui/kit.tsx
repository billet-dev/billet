// The few pieces every screen is made of, in one place so they read alike, drawn with billet's
// visual system (theme.ts).
import { Link } from "expo-router";
import { useEffect, useState, type ReactNode } from "react";
import { ActivityIndicator, Pressable, ScrollView, StyleSheet, Text, TextInput, View } from "react-native";

import type { Refusal } from "../api/client";
import { colors, radius, space, type } from "./theme";

export { colors } from "./theme";

// armedFor is how long a ConfirmButton waits for its second press.
export const armedFor = 5000;

export function Screen({ children }: { children: ReactNode }) {
  return (
    <ScrollView style={styles.page} contentContainerStyle={styles.content}>
      <View style={styles.column}>{children}</View>
    </ScrollView>
  );
}

export function Title({ children }: { children: ReactNode }) {
  return (
    <Text role="heading" aria-level={1} style={styles.title}>
      {children}
    </Text>
  );
}

export function Heading({ children }: { children: ReactNode }) {
  return (
    <Text role="heading" aria-level={2} style={styles.heading}>
      {children}
    </Text>
  );
}

export function Body({ children, muted }: { children: ReactNode; muted?: boolean }) {
  return <Text style={[styles.body, muted ? styles.muted : null]}>{children}</Text>;
}

// Field is one labelled value of a record.
export function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <View style={styles.field}>
      <Text style={styles.label}>{label}</Text>
      <Text style={styles.value}>{children}</Text>
    </View>
  );
}

export function Button({
  title,
  onPress,
  kind = "plain",
  disabled,
  pressed,
}: {
  title: string;
  onPress: () => void;
  kind?: "plain" | "primary" | "danger";
  disabled?: boolean;
  pressed?: boolean;
}) {
  return (
    <Pressable
      role="button"
      aria-pressed={pressed}
      onPress={onPress}
      disabled={disabled}
      style={[styles.button, kind === "primary" && styles.primary, kind === "danger" && styles.danger, disabled && styles.disabled]}
    >
      <Text style={[styles.buttonText, kind === "primary" && styles.buttonTextOn, kind === "danger" && styles.dangerText]}>{title}</Text>
    </Pressable>
  );
}

// ConfirmButton asks what cannot be undone only on a second press within a few seconds: the
// first arms it and says so, and it disarms itself after armedFor.
export function ConfirmButton({
  title,
  confirm,
  onPress,
  disabled,
}: {
  title: string;
  confirm: string;
  onPress: () => void;
  disabled?: boolean;
}) {
  const [armed, setArmed] = useState(false);

  useEffect(() => {
    if (!armed) {
      return;
    }
    const timer = setTimeout(() => setArmed(false), armedFor);

    return () => clearTimeout(timer);
  }, [armed]);

  return (
    <Button
      title={armed ? confirm : title}
      kind="danger"
      disabled={disabled}
      onPress={() => {
        if (armed) {
          setArmed(false);
          onPress();
        } else {
          setArmed(true);
        }
      }}
    />
  );
}

// BackLink is the way from a detail screen back to its list, which the frame's sidebar also offers
// but a person reading the detail looks for above its title.
export function BackLink({ href, children }: { href: "/jobs" | "/workspaces" | "/schedules"; children: string }) {
  return (
    <Link href={href} style={styles.back}>
      {`‹ ${children}`}
    </Link>
  );
}

// PageLink is a link to a page of the edge's own, outside the app, which the browser loads
// whole.
export function PageLink({ href, children }: { href: string; children: ReactNode }) {
  return (
    <Text role="link" style={styles.link} {...({ href } as object)}>
      {children}
    </Text>
  );
}

// OutLink is a link to another site (GitHub, a workspace's preview), opened beside the app
// and handed no handle on it.
export function OutLink({ href, children }: { href: string; children: ReactNode }) {
  return (
    <Text
      role="link"
      style={styles.link}
      {...({ href, hrefAttrs: { target: "_blank", rel: "noopener noreferrer" } } as object)}
    >
      {children}
    </Text>
  );
}

// Hint is an explanation kept behind a small mark beside what it explains: shown while the mark is
// hovered, and pinned open or closed by pressing it (Enter or Space from the keyboard), so it reads
// on a touch screen and from the keyboard too. Pressing an open hint closes it even while the
// pointer is still over its mark, so it never stays over the next control; the pointer leaving
// lets hovering open it again. The mark is a button named for what it explains.
export function Hint({ about, children, align = "start" }: { about: string; children: string; align?: "start" | "end" }) {
  const [hovered, setHovered] = useState(false);
  const [pinned, setPinned] = useState(false);
  // dismissed is a press that closed the hint while hovered, kept until the pointer leaves.
  const [dismissed, setDismissed] = useState(false);
  const open = pinned || (hovered && !dismissed);

  return (
    <View style={styles.hintBox}>
      <Pressable
        role="button"
        aria-label={`About ${about}`}
        aria-expanded={open}
        onPress={() => {
          if (open) {
            setPinned(false);
            setDismissed(true);
          } else {
            setPinned(true);
          }
        }}
        onHoverIn={() => setHovered(true)}
        onHoverOut={() => {
          setHovered(false);
          setDismissed(false);
        }}
        style={StyleSheet.flatten([styles.hintMark, open ? styles.hintMarkOn : null])}
      >
        <Text style={styles.hintMarkText}>?</Text>
      </Pressable>
      {open ? (
        <View role="note" style={StyleSheet.flatten([styles.hintPanel, align === "end" ? styles.hintPanelEnd : null])}>
          <Text style={styles.hintText}>{children}</Text>
        </View>
      ) : null}
    </View>
  );
}

// ToolbarField is a compact text field of a toolbar: its name heard, never shown, its placeholder saying
// what it takes; what was typed is applied when it is submitted or left.
export function ToolbarField({
  label,
  value,
  onChange,
  onApply,
  placeholder,
  width = 180,
}: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  onApply: () => void;
  placeholder: string;
  width?: number;
}) {
  return (
    <TextInput
      accessibilityLabel={label}
      value={value}
      onChangeText={onChange}
      onSubmitEditing={onApply}
      onBlur={onApply}
      placeholder={placeholder}
      placeholderTextColor={colors.muted}
      autoCapitalize="none"
      autoCorrect={false}
      style={[styles.compactField, { width }]}
    />
  );
}

// Chips are a toolbar's choice of one, applied as it is pressed.
export function Chips({
  label,
  options,
  chosen,
  onChoose,
}: {
  label: string;
  options: readonly { value: string; title: string }[];
  chosen: string;
  onChoose: (value: string) => void;
}) {
  return (
    <View role="group" aria-label={label} style={styles.chips}>
      {options.map((o) => (
        <Pressable
          key={o.value}
          role="button"
          aria-pressed={o.value === chosen}
          onPress={() => onChoose(o.value)}
          style={StyleSheet.flatten([styles.chip, o.value === chosen ? styles.chipOn : null])}
        >
          <Text style={[styles.chipText, o.value === chosen ? styles.chipTextOn : null]}>{o.title}</Text>
        </Pressable>
      ))}
    </View>
  );
}

// Input is one labelled text field of a form.
export function Input({
  label,
  value,
  onChange,
  placeholder,
  multiline,
}: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  placeholder?: string;
  multiline?: boolean;
}) {
  return (
    <View style={styles.input}>
      <Text style={styles.label}>{label}</Text>
      <TextInput
        accessibilityLabel={label}
        value={value}
        onChangeText={onChange}
        placeholder={placeholder}
        placeholderTextColor={colors.muted}
        autoCapitalize="none"
        autoCorrect={false}
        multiline={multiline}
        style={[styles.textField, multiline ? styles.multiline : null]}
      />
    </View>
  );
}

// Choice is one labelled choice among a closed set, or several where many is set; each
// option is a button pressed to choose it, its word the API's own.
export function Choice({
  label,
  options,
  chosen,
  onChoose,
}: {
  label: string;
  options: readonly string[];
  chosen: readonly string[];
  onChoose: (option: string) => void;
}) {
  return (
    <View style={styles.input}>
      <Text style={styles.label}>{label}</Text>
      <View style={styles.row} role="group" aria-label={label}>
        {options.map((o) => (
          <Pressable
            key={o}
            role="button"
            aria-pressed={chosen.includes(o)}
            onPress={() => onChoose(o)}
            style={[styles.option, chosen.includes(o) && styles.optionOn]}
          >
            <Text style={[styles.buttonText, chosen.includes(o) && styles.buttonTextOn]}>{o}</Text>
          </Pressable>
        ))}
      </View>
    </View>
  );
}

// Row lays its children out side by side, wrapping on a narrow screen.
export function Row({ children }: { children: ReactNode }) {
  return <View style={styles.row}>{children}</View>;
}

export function Loading() {
  return (
    <View style={styles.loading}>
      <ActivityIndicator accessibilityLabel="Loading" color={colors.accent} />
    </View>
  );
}

// Refused says a refusal in billet's own words: could-not-tell as could-not-tell, with a way
// to ask again, never as an empty list.
export function Refused({ refusal, retry }: { refusal: Refusal; retry?: () => void }) {
  return (
    <View role="alert" style={styles.refused}>
      <Text style={styles.refusedTitle}>{refusal.couldNotTell ? "Could not tell" : "Refused"}</Text>
      <Text style={styles.body}>{refusal.message}</Text>
      {refusal.couldNotTell && retry ? <Button title="Try again" onPress={retry} /> : null}
    </View>
  );
}

const styles = StyleSheet.create({
  hintBox: { position: "relative", alignSelf: "center" },
  hintMark: {
    width: 16,
    height: 16,
    borderRadius: 8,
    borderWidth: 1,
    borderColor: colors.lineStrong,
    alignItems: "center",
    justifyContent: "center",
  },
  hintMarkOn: { borderColor: colors.accent },
  hintMarkText: { fontSize: 10, fontWeight: "700", color: colors.muted, lineHeight: 12 },
  hintPanel: {
    position: "absolute",
    top: 20,
    left: -8,
    zIndex: 20,
    width: 280,
    padding: space.s,
    borderWidth: 1,
    borderColor: colors.lineStrong,
    borderRadius: radius,
    backgroundColor: colors.raise,
  },
  hintPanelEnd: { left: undefined, right: -8 },
  hintText: { fontSize: type.small, lineHeight: 17, color: colors.text2 },
  compactField: {
    height: 30,
    paddingHorizontal: space.s,
    borderWidth: 1,
    borderColor: colors.line,
    borderRadius: radius,
    fontSize: 13,
    color: colors.text,
    backgroundColor: colors.raise,
  },
  chips: { flexDirection: "row", borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden" },
  chip: { height: 28, paddingHorizontal: 10, justifyContent: "center", backgroundColor: colors.raise },
  chipOn: { backgroundColor: colors.accentSoft },
  chipText: { fontSize: 13, fontWeight: "500", color: colors.muted },
  chipTextOn: { color: colors.accent },
  page: { flex: 1, backgroundColor: colors.page },
  content: { paddingVertical: space.xl, paddingHorizontal: space.xl, alignItems: "center" },
  column: { width: "100%", maxWidth: 1120, gap: space.m },
  title: { fontSize: type.title, lineHeight: 28, fontWeight: "600", color: colors.text, letterSpacing: -0.2 },
  heading: { fontSize: type.lead, fontWeight: "600", color: colors.text, marginTop: space.m },
  body: { fontSize: type.body, lineHeight: 21, color: colors.text },
  muted: { color: colors.muted },
  field: { flexDirection: "row", flexWrap: "wrap", gap: space.s, paddingVertical: 5, borderBottomWidth: 1, borderBottomColor: colors.line },
  label: { width: 168, fontSize: 13, color: colors.muted },
  value: { flex: 1, minWidth: 200, fontSize: type.body, color: colors.text },
  button: {
    alignSelf: "flex-start",
    paddingVertical: 7,
    paddingHorizontal: 14,
    borderRadius: radius,
    borderWidth: 1,
    borderColor: colors.lineStrong,
    backgroundColor: colors.raise,
  },
  primary: { backgroundColor: colors.accent, borderColor: colors.accent },
  danger: { backgroundColor: colors.badSoft, borderColor: colors.bad },
  disabled: { opacity: 0.5 },
  buttonText: { fontSize: type.body, fontWeight: "500", color: colors.text },
  buttonTextOn: { color: colors.accentInk },
  dangerText: { color: colors.bad },
  link: { fontSize: type.body, color: colors.accent, textDecorationLine: "underline" },
  back: { fontSize: type.body, color: colors.muted },
  loading: { padding: space.xl, alignItems: "center" },
  refused: { padding: space.m, borderRadius: radius, borderWidth: 1, borderColor: colors.bad, backgroundColor: colors.badSoft, gap: space.s },
  refusedTitle: { fontSize: type.body, fontWeight: "600", color: colors.bad },
  input: { gap: space.xs },
  textField: {
    borderWidth: 1,
    borderColor: colors.lineStrong,
    borderRadius: radius,
    padding: space.s,
    fontSize: type.body,
    color: colors.text,
    backgroundColor: colors.raise,
  },
  multiline: { minHeight: 120, textAlignVertical: "top" },
  row: { flexDirection: "row", flexWrap: "wrap", gap: space.s, alignItems: "center" },
  option: { paddingVertical: 5, paddingHorizontal: 10, borderRadius: radius, borderWidth: 1, borderColor: colors.lineStrong, backgroundColor: colors.raise },
  optionOn: { backgroundColor: colors.accent, borderColor: colors.accent },
});

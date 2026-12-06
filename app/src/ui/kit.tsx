// The few pieces every screen is made of, in one place so they read alike.
import { useEffect, useState, type ReactNode } from "react";
import { ActivityIndicator, Pressable, ScrollView, StyleSheet, Text, TextInput, View } from "react-native";

import type { Refusal } from "../api/client";

// armedFor is how long a ConfirmButton waits for its second press.
export const armedFor = 5000;

export const colors = {
  text: "#1f2328",
  muted: "#59636e",
  line: "#d1d9e0",
  accent: "#0969da",
  danger: "#d1242f",
  page: "#ffffff",
  panel: "#f6f8fa",
};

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
      <Text style={[styles.buttonText, kind !== "plain" && styles.buttonTextOn]}>{title}</Text>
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
      <ActivityIndicator accessibilityLabel="Loading" />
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
  page: { flex: 1, backgroundColor: colors.page },
  content: { padding: 16, alignItems: "center" },
  column: { width: "100%", maxWidth: 880, gap: 12 },
  title: { fontSize: 24, fontWeight: "600", color: colors.text },
  heading: { fontSize: 18, fontWeight: "600", color: colors.text, marginTop: 8 },
  body: { fontSize: 15, lineHeight: 22, color: colors.text },
  muted: { color: colors.muted },
  field: { flexDirection: "row", flexWrap: "wrap", gap: 8, paddingVertical: 4 },
  label: { width: 160, fontSize: 14, color: colors.muted },
  value: { flex: 1, minWidth: 200, fontSize: 14, color: colors.text },
  button: {
    alignSelf: "flex-start",
    paddingVertical: 8,
    paddingHorizontal: 14,
    borderRadius: 6,
    borderWidth: 1,
    borderColor: colors.line,
    backgroundColor: colors.panel,
  },
  primary: { backgroundColor: colors.accent, borderColor: colors.accent },
  danger: { backgroundColor: colors.danger, borderColor: colors.danger },
  disabled: { opacity: 0.5 },
  buttonText: { fontSize: 14, fontWeight: "500", color: colors.text },
  buttonTextOn: { color: "#ffffff" },
  link: { fontSize: 15, color: colors.accent, textDecorationLine: "underline" },
  loading: { padding: 24, alignItems: "center" },
  refused: { padding: 12, borderRadius: 6, borderWidth: 1, borderColor: colors.danger, gap: 8 },
  refusedTitle: { fontSize: 15, fontWeight: "600", color: colors.danger },
  input: { gap: 4 },
  textField: { borderWidth: 1, borderColor: colors.line, borderRadius: 6, padding: 8, fontSize: 15, color: colors.text },
  multiline: { minHeight: 120, textAlignVertical: "top" },
  row: { flexDirection: "row", flexWrap: "wrap", gap: 8, alignItems: "center" },
  option: { paddingVertical: 6, paddingHorizontal: 10, borderRadius: 6, borderWidth: 1, borderColor: colors.line },
  optionOn: { backgroundColor: colors.accent, borderColor: colors.accent },
});

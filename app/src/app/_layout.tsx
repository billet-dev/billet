import { Link, Stack } from "expo-router";
import { StyleSheet, Text, View } from "react-native";

import { colors } from "../ui/kit";

function Nav() {
  return (
    <View style={styles.nav}>
      <Link href="/workspaces" style={styles.link}>
        Workspaces
      </Link>
      <Link href="/schedules" style={styles.link}>
        Schedules
      </Link>
      <Link href="/jobs" style={styles.link}>
        Jobs
      </Link>
      <Link href="/alerts" style={styles.link}>
        Alerts
      </Link>
      <Link href="/account" style={styles.link}>
        Account
      </Link>
    </View>
  );
}

export default function Layout() {
  return (
    <Stack
      screenOptions={{
        headerTitle: () => <Text style={styles.title}>billet</Text>,
        headerRight: () => <Nav />,
      }}
    />
  );
}

const styles = StyleSheet.create({
  title: { fontSize: 18, fontWeight: "700", color: colors.text },
  nav: { flexDirection: "row", gap: 16, paddingHorizontal: 12 },
  link: { fontSize: 15, color: colors.accent },
});

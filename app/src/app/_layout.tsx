import { Stack, usePathname, useRouter, type Href } from "expo-router";
import { useCallback, useEffect, useRef, useState } from "react";
import { StyleSheet, View } from "react-native";

import { api, ask } from "../api/browser";
import { browserPush, pushMemory } from "../push/browserpush";
import { forgetOthers } from "../push/push";
import { useLoad } from "../ui/load";
import { Palette, usePaletteKey } from "../ui/palette";
import { Shell } from "../ui/shell";
import { colors } from "../ui/theme";

// The app's frame around every screen. The navigator keeps each screen it shows, so going back
// to a list finds it as it was left; its own header is the shell's, and its background the page's.
// The session is read for whether the sidebar shows the fleet and which names GitHub has not resolved
// (#1996), and read again at every move, so a
// person the deployment starts or stops naming sees the link come or go without reloading; one
// that cannot be read keeps the last answer, or shows none, which hides a link and refuses nothing
// the API would not.
export default function Layout() {
  const path = usePathname();
  const [session, , refresh] = useLoad(() => ask(api.GET("/api/v1/session")));
  const first = useRef(true);

  useEffect(() => {
    if (first.current) {
      first.current = false;

      return;
    }
    void refresh();
  }, [path, refresh]);

  // READ AGAIN WHEN THE TAB IS SHOWN AGAIN, so an account changed while it was hidden is seen before anything
  // of the person it left is (#519, ADR-063).
  useEffect(() => {
    if (typeof document === "undefined") {
      return;
    }
    const shown = () => {
      if (document.visibilityState === "visible") {
        void refresh();
      }
    };
    document.addEventListener("visibilitychange", shown);
    window.addEventListener("pageshow", shown);

    return () => {
      document.removeEventListener("visibilitychange", shown);
      window.removeEventListener("pageshow", shown);
    };
  }, [refresh]);

  // THIS BROWSER HEARS ONLY THE PERSON WHO TURNED IT ON (#519, ADR-063): whenever the app finds another person
  // signed in here, a subscription this browser holds is ended and what it showed closed, never given to the
  // new person, who did not ask for it.
  // A SESSION READ THAT SAYS NO GITHUB PERSON (an issuer's, unlinked) is another person too, never a read
  // still pending: only that waits.
  const person = session.state === "ok" ? (session.value.github_id ?? 0) : -1;
  useEffect(() => {
    if (person >= 0) {
      void forgetOthers(browserPush, pushMemory, person);
    }
  }, [person]);

  // THE COMMAND PALETTE, over every screen, opened by its button or Ctrl+K / ⌘K.
  const router = useRouter();
  const [palette, setPalette] = useState(false);
  const openPalette = useCallback(() => setPalette(true), []);
  usePaletteKey(openPalette);
  const fleet = session.state === "ok" && session.value.fleet;

  return (
    <View style={styles.page}>
      <Shell
        path={path}
        fleet={fleet}
        unresolved={session.state === "ok" ? session.value.scope.unresolved : []}
        onPalette={openPalette}
      >
        <Stack screenOptions={{ headerShown: false, contentStyle: { backgroundColor: colors.page } }} />
      </Shell>
      {palette ? <Palette fleet={fleet} onGo={(href) => router.push(href as Href)} onClose={() => setPalette(false)} /> : null}
    </View>
  );
}

const styles = StyleSheet.create({
  page: { flex: 1 },
});

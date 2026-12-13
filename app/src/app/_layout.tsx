import { Stack, usePathname } from "expo-router";
import { useEffect, useRef } from "react";

import { api, ask } from "../api/browser";
import { useLoad } from "../ui/load";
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

  return (
    <Shell
      path={path}
      fleet={session.state === "ok" && session.value.fleet}
      unresolved={session.state === "ok" ? (session.value.scope.unresolved ?? []) : []}
    >
      <Stack screenOptions={{ headerShown: false, contentStyle: { backgroundColor: colors.page } }} />
    </Shell>
  );
}

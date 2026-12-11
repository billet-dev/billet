import { Stack, usePathname } from "expo-router";

import { api, ask } from "../api/browser";
import { useLoad } from "../ui/load";
import { Shell } from "../ui/shell";
import { colors } from "../ui/theme";

// The app's frame around every screen. The navigator keeps each screen it shows, so going back
// to a list finds it as it was left; its own header is the shell's, and its background the page's.
// The session is read once, for whether the sidebar shows the fleet; a session that cannot be
// read shows it not, which hides a link and refuses nothing the API would not.
export default function Layout() {
  const path = usePathname();
  const [session] = useLoad(() => ask(api.GET("/api/v1/session")));

  return (
    <Shell path={path} fleet={session.state === "ok" && session.value.fleet}>
      <Stack screenOptions={{ headerShown: false, contentStyle: { backgroundColor: colors.page } }} />
    </Shell>
  );
}

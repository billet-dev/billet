import { api, ask, signOut } from "../api/browser";
import { AccountView } from "../screens/account";
import { Loading, Refused, Screen } from "../ui/kit";
import { useLoad } from "../ui/load";

export default function Account() {
  const [session, reload] = useLoad(() => ask(api.GET("/api/v1/session")));

  switch (session.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <Refused refusal={session.refusal} retry={reload} />
        </Screen>
      );
    case "ok":
      return <AccountView session={session.value} onSignOut={() => signOut()} />;
  }
}

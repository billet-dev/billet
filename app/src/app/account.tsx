import { useState } from "react";

import { api, ask, signOut } from "../api/browser";
import { noSignOutToken } from "../api/signout";
import { browserPush, pushApi } from "../push/browserpush";
import { turnOffHere, turnOn } from "../push/push";
import { AccountView } from "../screens/account";
import { NotificationsView, turnedOnWords, type Devices } from "../screens/notifications";
import { Loading, Refused, Screen } from "../ui/kit";
import { useLoad } from "../ui/load";

export default function Account() {
  const [session, reload] = useLoad(() => ask(api.GET("/api/v1/session")));
  const [devices, reloadDevices] = useLoad(() => ask(api.GET("/api/v1/push/subscriptions")));
  const [notice, setNotice] = useState("");
  const [pushNotice, setPushNotice] = useState("");
  const [busy, setBusy] = useState(false);

  // WHAT THE CONTROL PLANE SAID OF THE DEVICES, push turned off being its 501.
  let shown: Devices;
  switch (devices.state) {
    case "loading":
      shown = { state: "loading" };
      break;
    case "refused":
      shown = devices.refusal.status === 501 ? { state: "off" } : { state: "refused", refusal: devices.refusal };
      break;
    case "ok":
      shown = { state: "ok", devices: devices.value.devices ?? [] };
      break;
  }

  // act runs one change to the devices and reads them and the session again, saying what failed, so what is
  // shown is the person's signed in now.
  const act = (change: () => Promise<string>) => {
    setBusy(true);
    setPushNotice("");
    change()
      .then(setPushNotice, (err: unknown) => setPushNotice(err instanceof Error ? err.message : String(err)))
      .finally(() => {
        setBusy(false);
        void reload();
        void reloadDevices();
      });
  };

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
      return (
        <AccountView
          session={session.value}
          notice={notice}
          notifications={
            <NotificationsView
              devices={shown}
              supported={browserPush.supported}
              busy={busy}
              notice={pushNotice}
              retry={() => void reloadDevices()}
              onTurnOn={() =>
                act(async () => {
                  const r = await turnOn(browserPush, pushApi);

                  return r === "on" ? "" : turnedOnWords[r];
                })
              }
              onRemove={(id) =>
                act(async () => {
                  // THE CONTROL PLANE'S ROW ALONE: a browser holding a subscription with no row is sent nothing, and
                  // its next Turn on keeps it.
                  await ask(api.DELETE("/api/v1/push/subscriptions/{id}", { params: { path: { id } } }));

                  return "";
                })
              }
            />
          }
          onSignOut={() => {
            // THE SIGN-OUT FIRST, never waiting on the browser: the session's end drops its devices, and what this
            // browser showed names nothing of the person's. Ending the subscription and closing what it showed is
            // begun beside it, as far as the page lives to do.
            void turnOffHere(browserPush);
            if (!signOut()) {
              setNotice(noSignOutToken);
            }
          }}
        />
      );
  }
}

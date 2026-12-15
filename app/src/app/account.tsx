import { useState } from "react";

import { api, ask, signOut } from "../api/browser";
import { noSignOutToken } from "../api/signout";
import { browserPush, pushApi, pushMemory } from "../push/browserpush";
import { isThisBrowser, turnOffHere, turnOn, within } from "../push/push";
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

  // act runs one change to the devices and reads them again, saying what failed.
  const act = (change: () => Promise<string>) => {
    setBusy(true);
    setPushNotice("");
    change()
      .then(setPushNotice, (err: unknown) => setPushNotice(err instanceof Error ? err.message : String(err)))
      .finally(() => {
        setBusy(false);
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
                  const r = await turnOn(browserPush, pushApi, pushMemory, session.value.github_id ?? 0);

                  return r === "on" ? "" : turnedOnWords[r];
                })
              }
              onRemove={(id) =>
                act(async () => {
                  // THIS BROWSER'S OWN DEVICE turned off here is ended here too, so it is not sent to again, whatever
                  // became of the control plane's answer: a removal whose answer was lost was still asked.
                  const here = isThisBrowser(pushMemory, id);
                  try {
                    await ask(api.DELETE("/api/v1/push/subscriptions/{id}", { params: { path: { id } } }));
                  } finally {
                    if (here) {
                      await turnOffHere(browserPush, pushMemory);
                    }
                  }

                  return "";
                })
              }
            />
          }
          onSignOut={() => {
            // THIS BROWSER'S SUBSCRIPTION ENDS BEFORE ITS SESSION DOES, and what it showed is closed, so the next
            // person here inherits none; waited for a little at most, since the session's end drops its devices
            // whatever the browser did.
            void within(turnOffHere(browserPush, pushMemory), 2000).finally(() => {
              if (!signOut()) {
                setNotice(noSignOutToken);
              }
            });
          }}
        />
      );
  }
}

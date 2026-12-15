import { useState } from "react";

import { api, ask, signOut } from "../api/browser";
import { Refusal } from "../api/client";
import { noSignOutToken } from "../api/signout";
import { browserPush, pushApi } from "../push/browserpush";
import { turnOffHere, turnOn } from "../push/push";
import { AccountView } from "../screens/account";
import { NotificationsView, turnedOnWords, type Devices } from "../screens/notifications";
import { Loading, Refused, Screen } from "../ui/kit";
import { useLoad } from "../ui/load";

// devicesOf is what the control plane said of the person's devices, push turned off being its 501, a refusal
// said rather than thrown, so the session beside it still shows.
async function devicesOf(): Promise<Devices> {
  try {
    const list = await ask(api.GET("/api/v1/push/subscriptions"));

    return { state: "ok", devices: list.devices ?? [] };
  } catch (err) {
    if (err instanceof Refusal) {
      return err.status === 501 ? { state: "off" } : { state: "refused", refusal: err };
    }
    throw err;
  }
}

export default function Account() {
  // THE SESSION AND ITS DEVICES ARE READ AND SHOWN AS ONE PAIR, read again together, so one person's devices are
  // never shown under another person's name however a retry or another tab falls.
  const [account, reload] = useLoad(async () => {
    const [session, devices] = await Promise.all([ask(api.GET("/api/v1/session")), devicesOf()]);

    return { session, devices };
  });
  const [notice, setNotice] = useState("");
  const [pushNotice, setPushNotice] = useState("");
  const [busy, setBusy] = useState(false);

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
      });
  };

  switch (account.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <Refused refusal={account.refusal} retry={reload} />
        </Screen>
      );
    case "ok":
      return (
        <AccountView
          session={account.value.session}
          notice={notice}
          notifications={
            <NotificationsView
              devices={account.value.devices}
              supported={browserPush.supported}
              busy={busy}
              notice={pushNotice}
              retry={() => void reload()}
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
            // begun once the sign-out is posted, as far as the page lives to do; a sign-out not posted ends nothing.
            if (!signOut()) {
              setNotice(noSignOutToken);

              return;
            }
            void turnOffHere(browserPush);
          }}
        />
      );
  }
}

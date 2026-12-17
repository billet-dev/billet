// The signed-in person's notifications (#519, ADR-063): their devices subscribed to hear when one of their
// workspaces' coding agent finishes or waits for them, this browser's own turned on, and each removed. Who is
// told what is the control plane's to decide; this says what it holds.
import type { components } from "../api/schema";
import { Refusal } from "../api/client";
import { Body, Button, ConfirmButton, Field, Heading, Refused, Row } from "../ui/kit";
import type { TurnedOn } from "../push/push";

export type Device = components["schemas"]["api.PushDeviceResponse"];

// What the control plane said of the person's devices.
export type Devices =
  | { state: "loading" }
  | { state: "off" }
  | { state: "refused"; refusal: Refusal }
  | { state: "ok"; devices: Device[] };

// What the account read of the devices: their person by GitHub's id (0 where the control plane said none) and what
// it said of them.
export interface Listed {
  owner: number;
  devices: Devices;
}

// How many times two reads that disagree on whose they are are made again before the person is asked.
export const mismatchRetries = 2;

// devicesShown is what the account shows of the devices, and whether it is to read both again: nothing while
// either read is pending or stale; a list only where its person is the session's; two that disagree read again a
// few times, then said. A refusal of the list is shown whoever it was for, since it names nobody.
export function devicesShown(
  session: { state: "loading" | "ok" | "refused"; person: number },
  listed: { state: "loading" } | { state: "refused"; refusal: Refusal } | { state: "ok"; value: Listed },
  stale: boolean,
  retried: number,
): { shown: Devices; readAgain: boolean } {
  if (stale || session.state !== "ok") {
    return { shown: { state: "loading" }, readAgain: false };
  }
  if (listed.state === "loading") {
    return { shown: { state: "loading" }, readAgain: false };
  }
  if (listed.state === "refused") {
    return { shown: { state: "refused", refusal: listed.refusal }, readAgain: false };
  }
  const d = listed.value.devices;
  // AN ID A NUMBER HOLDS EXACTLY, positive, or none: two GitHub ids past JavaScript's safe range could read as one.
  const owner = listed.value.owner;
  if (d.state !== "ok" || (Number.isSafeInteger(owner) && owner > 0 && owner === session.person)) {
    return { shown: d, readAgain: false };
  }
  if (retried < mismatchRetries) {
    return { shown: { state: "loading" }, readAgain: true };
  }

  return { shown: { state: "refused", refusal: changedWhileRead }, readAgain: false };
}

// changedWhileRead is the refusal said of two reads that kept disagreeing on whose they are.
export const changedWhileRead = new Refusal(0, "changed", "Who is signed in here changed while this was read; try again.");

// The words for what turning notifications on came to, where it did not.
export const turnedOnWords: Record<Exclude<TurnedOn, "on">, string> = {
  unsupported: "This browser cannot be sent notifications. On an iPhone, add the app to the home screen first.",
  refused: "This browser was not allowed to show notifications; allow them in its settings for this site.",
};

const serviceWords: Record<string, string> = {
  google: "Chrome, Chromium or Android",
  mozilla: "Firefox",
  apple: "Safari or an iPhone",
  microsoft: "Windows",
};

function when(rfc3339: string): string {
  const t = new Date(rfc3339);

  return Number.isNaN(t.getTime()) ? rfc3339 : t.toLocaleString();
}

export function NotificationsView({
  devices,
  supported,
  busy,
  notice,
  onTurnOn,
  onRemove,
  retry,
}: {
  devices: Devices;
  supported: boolean;
  busy: boolean;
  notice: string;
  onTurnOn: () => void;
  onRemove: (id: string) => void;
  retry: () => void;
}) {
  return (
    <>
      <Heading>Notifications</Heading>
      {devices.state === "off" ? (
        <Body muted>This control plane sends no notifications.</Body>
      ) : (
        <>
          <Body muted>
            A device you turn on here is told when one of your workspaces&apos; agents finishes or waits for you, while
            you stay signed in on it.
          </Body>
          {devices.state === "loading" ? <Body muted>Reading your devices…</Body> : null}
          {devices.state === "refused" ? <Refused refusal={devices.refusal} retry={retry} /> : null}
          {devices.state === "ok" && devices.devices.length === 0 ? <Body muted>No device is turned on.</Body> : null}
          {devices.state === "ok"
            ? devices.devices.map((d) => (
                <Row key={d.id}>
                  <Field label={serviceWords[d.service] ?? "A browser"}>
                    {`since ${when(d.created_at)}${d.this_session ? ", from this session" : ""}`}
                  </Field>
                  <ConfirmButton
                    title="Turn off"
                    confirm="Press again to turn it off"
                    disabled={busy}
                    onPress={() => onRemove(d.id)}
                  />
                </Row>
              ))
            : null}
          {/* ASKED ONLY ONCE THE CONTROL PLANE SAID IT TAKES DEVICES, so no browser is asked its leave for
              nothing. */}
          {devices.state !== "ok" ? null : supported ? (
            <Button title="Turn on for this browser" kind="primary" disabled={busy} onPress={onTurnOn} />
          ) : (
            <Body muted>{turnedOnWords.unsupported}</Body>
          )}
          {notice ? <Body>{notice}</Body> : null}
        </>
      )}
    </>
  );
}

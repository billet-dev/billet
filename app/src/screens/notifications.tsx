// The signed-in person's notifications (#519, ADR-063): their devices subscribed to hear when one of their
// workspaces' coding agent finishes or waits for them, this browser's own turned on, and each removed. Who is
// told what is the control plane's to decide; this says what it holds.
import type { components } from "../api/schema";
import type { Refusal } from "../api/client";
import { Body, Button, ConfirmButton, Field, Heading, Refused, Row } from "../ui/kit";
import type { TurnedOn } from "../push/push";

export type Device = components["schemas"]["api.PushDeviceResponse"];

// What the control plane said of the person's devices.
export type Devices =
  | { state: "loading" }
  | { state: "off" }
  | { state: "refused"; refusal: Refusal }
  | { state: "ok"; devices: Device[] };

// The words for what turning notifications on came to, where it did not.
export const turnedOnWords: Record<Exclude<TurnedOn, "on">, string> = {
  unsupported: "This browser cannot be sent notifications. On an iPhone, add the app to the home screen first.",
  refused: "This browser was not allowed to show notifications; allow them in its settings for this site.",
};

const serviceWords: Record<string, string> = {
  google: "Chrome or Android",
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
  onRemove: (id: string, thisSession: boolean) => void;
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
                    onPress={() => onRemove(d.id, d.this_session)}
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

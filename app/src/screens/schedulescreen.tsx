// One schedule's screen with its asks: what the route mounts, its API client and its navigation
// handed to it, so a test drives it against a fake fetch. Mounted keyed by the schedule's id, so
// nothing of one schedule's form or asks carries over to another's.
import { useEffect, useRef, useState } from "react";

import type { Api } from "../api/client";
import { Refusal } from "../api/client";
import { editOf, formOf, type ScheduleForm } from "../schedules/form";
import { Button, Loading, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { ScheduleFormView } from "./scheduleform";
import { ScheduleView } from "./schedules";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "The request could not be made.");
}

export function ScheduleScreen({
  id,
  api,
  ask,
  leave,
}: {
  id: string;
  api: Api;
  ask: Ask;
  leave: () => void;
}) {
  const path = { params: { path: { id } } };
  const [schedule, reload] = useLoad(() => ask(api.GET("/api/v1/schedules/{id}", path)), [id]);
  const [runs, reloadRuns] = useLoad(() => ask(api.GET("/api/v1/schedules/{id}/runs", path)), [id]);
  const [busy, setBusy] = useState("");
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [editing, setEditing] = useState<ScheduleForm | null>(null);
  const mounted = useRef(true);

  useEffect(
    () => () => {
      mounted.current = false;
    },
    [],
  );

  // A RUN UNDER WAY IS FOLLOWED until it ends.
  usePoll(runs.state === "ok" && runs.value.runs.some((r) => r.state !== "ended"), reloadRuns);

  if (schedule.state === "loading") {
    return <Loading />;
  }
  if (schedule.state === "refused") {
    return (
      <Screen>
        <Refused refusal={schedule.refusal} retry={reload} />
      </Screen>
    );
  }

  const s = schedule.value;

  // act asks call once; its answer, or its refusal in the API's words, is shown. AN ASK THAT
  // COULD NOT TELL may have been carried out (a run now that fired, a delete that went through),
  // so the schedule and its runs are read again, and the screen shows what became of it rather
  // than inviting the same ask twice.
  function act<T>(label: string, call: () => Promise<T>, after: (v: T) => void) {
    setBusy(label);
    setRefusal(null);
    call().then(
      (v) => {
        if (mounted.current) {
          setBusy("");
          after(v);
        }
      },
      (err: unknown) => {
        if (!mounted.current) {
          return;
        }
        const r = asRefusal(err);
        setBusy("");
        setRefusal(r);
        if (r.couldNotTell) {
          void reload();
          void reloadRuns();
        }
      },
    );
  }

  if (editing !== null) {
    const save = () => {
      const edit = editOf(s, editing);
      // NOTHING CHANGED IS NOTHING ASKED.
      if (Object.keys(edit).length === 0) {
        setEditing(null);

        return;
      }
      act("Saving…", () => ask(api.PATCH("/api/v1/schedules/{id}", { ...path, body: edit })), () => {
        setEditing(null);
        void reload();
      });
    };

    return (
      <Screen>
        <Title>{`Edit ${s.name}`}</Title>
        <ScheduleFormView
          form={editing}
          onChange={setEditing}
          isNew={false}
          permissionNote={s.permission_note}
          timezone={s.timezone}
          busy={busy !== ""}
          refusal={refusal}
          submit="Save"
          onSubmit={save}
        />
        <Button
          title="Cancel"
          onPress={() => {
            setRefusal(null);
            setEditing(null);
          }}
        />
      </Screen>
    );
  }

  return (
    <ScheduleView
      schedule={s}
      runs={runs.state === "ok" ? runs.value.runs : runs.state === "refused" ? runs.refusal : null}
      retryRuns={reloadRuns}
      busy={busy}
      refusal={refusal}
      actions={{
        onEdit: () => {
          setRefusal(null);
          setEditing(formOf(s));
        },
        onPause: (paused) =>
          act(
            paused ? "Pausing…" : "Resuming…",
            () => ask(api.PATCH("/api/v1/schedules/{id}", { ...path, body: { paused } })),
            () => void reload(),
          ),
        onRunNow: () =>
          act("Asking for a run…", () => ask(api.POST("/api/v1/schedules/{id}/run", path)), () => {
            void reload();
            void reloadRuns();
          }),
        onDelete: () => act("Deleting…", () => ask(api.DELETE("/api/v1/schedules/{id}", path)), leave),
      }}
    />
  );
}

import { useLocalSearchParams, useRouter } from "expo-router";
import { useState } from "react";

import { api, ask } from "../../api/browser";
import { Refusal } from "../../api/client";
import { editOf, formOf, type ScheduleForm } from "../../schedules/form";
import { ScheduleFormView } from "../../screens/scheduleform";
import { ScheduleView } from "../../screens/schedules";
import { Button, Loading, Refused, Screen, Title } from "../../ui/kit";
import { useLoad } from "../../ui/load";
import { usePoll } from "../../ui/poll";

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "The request could not be made.");
}

export default function ScheduleScreen() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const router = useRouter();
  const path = { params: { path: { id: id ?? "" } } };
  const [schedule, reload] = useLoad(() => ask(api.GET("/api/v1/schedules/{id}", path)), [id]);
  const [runs, reloadRuns] = useLoad(() => ask(api.GET("/api/v1/schedules/{id}/runs", path)), [id]);
  const [busy, setBusy] = useState("");
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [editing, setEditing] = useState<ScheduleForm | null>(null);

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

  function run<T>(label: string, call: Promise<T>, after: (v: T) => void) {
    setBusy(label);
    setRefusal(null);
    call.then(
      (v) => {
        setBusy("");
        after(v);
      },
      (err: unknown) => {
        setBusy("");
        setRefusal(asRefusal(err));
      },
    );
  }

  if (editing !== null) {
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
          onSubmit={() =>
            run("Saving…", ask(api.PATCH("/api/v1/schedules/{id}", { ...path, body: editOf(s, editing) })), () => {
              setEditing(null);
              reload();
            })
          }
        />
        <Button title="Cancel" onPress={() => setEditing(null)} />
      </Screen>
    );
  }

  return (
    <ScheduleView
      schedule={s}
      runs={runs.state === "ok" ? runs.value.runs : runs.state === "refused" ? runs.refusal : []}
      busy={busy}
      refusal={refusal}
      actions={{
        onEdit: () => {
          setRefusal(null);
          setEditing(formOf(s));
        },
        onPause: (paused) =>
          run(
            paused ? "Pausing…" : "Resuming…",
            ask(api.PATCH("/api/v1/schedules/{id}", { ...path, body: { paused } })),
            reload,
          ),
        onRunNow: () =>
          run("Asking for a run…", ask(api.POST("/api/v1/schedules/{id}/run", path)), () => {
            reload();
            reloadRuns();
          }),
        onDelete: () => run("Deleting…", ask(api.DELETE("/api/v1/schedules/{id}", path)), () => router.replace("/schedules")),
      }}
    />
  );
}

import { useRouter } from "expo-router";
import { useState } from "react";

import { api, ask } from "../../api/browser";
import { Refusal } from "../../api/client";
import { emptyForm, requestOf } from "../../schedules/form";
import { ScheduleFormView } from "../../screens/scheduleform";
import { Body, Screen, Title } from "../../ui/kit";

export default function NewSchedule() {
  const router = useRouter();
  const [form, setForm] = useState(emptyForm());
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);

  const create = () => {
    setBusy(true);
    setRefusal(null);
    ask(api.POST("/api/v1/schedules", { body: requestOf(form) })).then(
      (s) => router.replace({ pathname: "/schedules/[id]", params: { id: s.id } }),
      (err: unknown) => {
        setBusy(false);
        setRefusal(err instanceof Refusal ? err : new Refusal(0, "failed", "The schedule could not be asked for."));
      },
    );
  };

  return (
    <Screen>
      <Title>New schedule</Title>
      <Body muted>
        At each slot of its rule, a workspace of the repository is opened and its coding agent started on the prompt;
        its workspace then ends as you say.
      </Body>
      <ScheduleFormView
        form={form}
        onChange={setForm}
        isNew
        busy={busy}
        refusal={refusal}
        submit="Create"
        onSubmit={create}
      />
    </Screen>
  );
}

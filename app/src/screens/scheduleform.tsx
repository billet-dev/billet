// A schedule's fields, for a new schedule or an edit of one: what it opens, what its agent is
// asked and how, how its workspace ends, and its rule. A new schedule names its repository and
// its name; an edit changes neither, as the API's edit does not.
import type { Refusal } from "../api/client";
import { modesSaid } from "../agent/modes";
import { Body, Button, Choice, Input, Refused } from "../ui/kit";
import {
  ends,
  halfHours,
  monthDays,
  permissionModes,
  positions,
  type ScheduleForm,
  units,
  weekdays,
  withUnit,
} from "../schedules/form";

export function ScheduleFormView({
  form,
  onChange,
  isNew,
  permissionNote,
  timezone,
  busy,
  refusal,
  submit,
  onSubmit,
}: {
  form: ScheduleForm;
  onChange: (f: ScheduleForm) => void;
  isNew: boolean;
  permissionNote?: string;
  timezone?: string;
  busy: boolean;
  refusal: Refusal | null;
  submit: string;
  onSubmit: () => void;
}) {
  const set = (patch: Partial<ScheduleForm>) => onChange({ ...form, ...patch });
  const daysApply = form.unit === "week" || (form.unit === "day" && Number(form.interval) === 1);

  return (
    <>
      {isNew ? (
        <>
          <Input label="Name" value={form.name} onChange={(name) => set({ name })} placeholder="nightly" />
          <Input
            label="Repository"
            value={form.repository}
            onChange={(repository) => set({ repository })}
            placeholder="owner/name"
          />
        </>
      ) : null}
      <Input label="Ref (optional)" value={form.ref} onChange={(ref) => set({ ref })} placeholder="the default branch" />
      <Input label="Prompt" value={form.prompt} onChange={(prompt) => set({ prompt })} multiline />
      <Choice
        label="Permission mode"
        options={permissionModes}
        chosen={[form.permissionMode]}
        onChoose={(permissionMode) => set({ permissionMode })}
      />
      <Body muted>{modesSaid}</Body>
      {form.permissionMode === "default" && permissionNote ? <Body muted>{permissionNote}</Body> : null}
      <Input label="Time limit" value={form.timeLimit} onChange={(timeLimit) => set({ timeLimit })} placeholder="1h" />
      <Choice label="After a run" options={ends} chosen={[form.end]} onChoose={(end) => set({ end })} />
      {form.end === "keep_hours" ? (
        <Input label="Keep for hours" value={form.keepHours} onChange={(keepHours) => set({ keepHours })} />
      ) : null}
      <Input label="Every" value={form.interval} onChange={(interval) => set({ interval })} placeholder="1 to 12" />
      <Choice label="Unit" options={units} chosen={[form.unit]} onChoose={(unit) => onChange(withUnit(form, unit))} />
      {daysApply ? (
        <Choice
          label="On"
          options={weekdays}
          chosen={form.days}
          onChoose={(d) => set({ days: form.days.includes(d) ? form.days.filter((x) => x !== d) : [...form.days, d] })}
        />
      ) : null}
      {form.unit === "month" ? (
        <>
          <Choice label="On the" options={positions} chosen={[form.position]} onChoose={(position) => set({ position })} />
          <Choice label="Day" options={monthDays} chosen={[form.day]} onChoose={(day) => set({ day })} />
        </>
      ) : null}
      <Choice label={`At (${timezone ?? "the deployment's timezone"})`} options={halfHours} chosen={[form.at]} onChoose={(at) => set({ at })} />
      {refusal ? <Refused refusal={refusal} /> : null}
      <Button title={busy ? "Saving…" : submit} kind="primary" disabled={busy} onPress={onSubmit} />
    </>
  );
}

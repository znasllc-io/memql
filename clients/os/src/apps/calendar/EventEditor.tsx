import { useId, useState } from "react";
import { CalendarDays } from "lucide-react";
import { refusalSentence, type QueryClient } from "@znasllc-io/memql-sdk-core/client";
import { Button, DateTimeInput, Field, Head, Input, Notice, Switch, TextArea } from "../../kit";
import { CalendarMonth, compareDays, dayOf, type CalendarDay } from "../../kit/CalendarMonth";
import { Wizard } from "../../kit/Wizard";
import { browserZone } from "../email/when";
import { dayLabel, eventDraft, eventValues, FIRST_DAY, LAST_DAY, type CalendarEvent } from "./events";

export function EventEditor({ day, accountId, event, query, onBack, onSaved }: {
  day: CalendarDay; accountId?: string; event?: CalendarEvent; query: QueryClient; onBack: () => void; onSaved: (day: CalendarDay) => void;
}) {
  const id = useId();
  const [draft, setDraft] = useState(() => eventDraft(day, event));
  const [eventId] = useState(() => event?.id || crypto.randomUUID());
  const [step, setStep] = useState("event");
  const [picking, setPicking] = useState<"firstDay" | "lastDay" | null>(null);
  const [saving, setSaving] = useState(false);
  const [failure, setFailure] = useState("");
  const checked = eventValues(draft, event);
  const valid = !!draft.title.trim() && !!checked.value;
  const fixedStart = /\bDTSTART\s*[:;=]/i.test(event?.recurrence ?? "");

  async function save() {
    if (!valid || !checked.value || saving) return false;
    setSaving(true);
    setFailure("");
    const value = checked.value;
    try {
      if (event) {
        // Change only the fields edited on this page. Leave recurrence,
        // provenance, and concurrently changed unrelated fields with the row.
        const patch: Record<string, unknown> = {};
        for (const key of ["title", "location", "notes", "allDay", "startsAt", "endsAt"] as const) {
          if ((value[key] ?? "") !== event[key]) patch[key] = value[key] ?? null;
        }
        if (Object.keys(patch).length) {
          if (accountId) await query.updateAccountCalendarEvent({ accountId, eventId, payload: patch });
          else await query.updateCalendarEvent({ eventId, payload: patch });
        }
      } else if (accountId) {
        await query.createAccountCalendarEvent({ accountId, eventId, ...value });
      } else {
        await query.createCalendarEvent({ eventId, ...value });
      }
      onSaved(dayOf(new Date(value.startsAt)));
      return true;
    } catch (error) {
      setFailure(refusalSentence(error));
      setSaving(false);
      return false;
    }
  }
  const details = <>
    <Field label="Title"><Input id={id + "-title"} label="Title" value={draft.title} onChange={title => setDraft({ ...draft, title })} /></Field>
    <Field label="Location"><Input id={id + "-location"} label="Location" value={draft.location} onChange={location => setDraft({ ...draft, location })} /></Field>
    <Field label="Notes"><TextArea id={id + "-notes"} label="Notes" value={draft.notes} onChange={notes => setDraft({ ...draft, notes })} /></Field>
  </>;
  const when = <>
    <Switch checked={draft.allDay} disabled={fixedStart} onChange={allDay => setDraft({ ...draft, allDay })}>All day</Switch>
    {draft.allDay ? (["firstDay", "lastDay"] as const).map(key => {
      const label = key === "firstDay" ? "First day" : "Last day";
      return <div key={key}><Field label={label}>
        <Button ariaLabel={label + ", " + dayLabel(draft[key])} disabled={fixedStart && key === "firstDay"} onClick={() => setPicking(picking === key ? null : key)}>{dayLabel(draft[key])}</Button>
      </Field>{picking === key && <CalendarMonth label={label} today={dayOf(new Date())} value={draft[key]}
        min={key === "lastDay" ? draft.firstDay : FIRST_DAY} max={LAST_DAY} autoFocus onPick={chosen => {
          setDraft({ ...draft, [key]: chosen, ...(key === "firstDay" && compareDays(chosen, draft.lastDay) > 0 ? { lastDay: chosen } : {}) });
          setPicking(null);
        }} />}</div>;
    }) : <>
      <fieldset className="os-calendar-fields" disabled={fixedStart}>
        <Field label="Starts"><DateTimeInput id={id + "-start"} label="Starts" value={draft.start} onChange={start => setDraft({ ...draft, start })} /></Field>
      </fieldset>
      <Field label="Ends (optional)"><DateTimeInput id={id + "-end"} label="Ends (optional)" value={draft.end} min={draft.start} onChange={end => setDraft({ ...draft, end })} /></Field>
    </>}
    <p className="os-caption">{browserZone()}</p>
    {fixedStart && <p className="os-caption">The repeat rule fixes the start date and time.</p>}
    {checked.error && <Notice tone="warn" sentence={checked.error} />}
  </>;
  const notices = failure ? <Notice tone="error" sentence="Could not save this event." detail={failure} /> : null;
  const back = { label: event?.title || "Agenda", onSelect: onBack };
  if (event) {
    return <div className="os-app-stack">
      <Head title={event.recurrence ? "Edit series" : "Edit event"} back={saving ? undefined : back} />
      {event.recurrence && <p className="os-caption">Dates and times below are for the first event. Changes apply to the entire series.</p>}
      <fieldset className="os-calendar-fields" disabled={saving}>{details}{when}</fieldset>
      {notices}
      <div className="os-calendar-acts"><Button disabled={saving} onClick={onBack}>Cancel</Button>
        <Button tone="primary" disabled={!valid} busy={saving} busyLabel="Saving…" onClick={save}>Save changes</Button></div>
    </div>;
  }
  return <Wizard title="Add event" icon={<CalendarDays size={20} />} label="Add event" open={step}
    back={saving ? undefined : back} onOpen={next => { if (!saving) setStep(next); }} steps={[
      { id: "event", name: "Event", sentence: "Name and details.", state: step === "event" ? "open" : "done", answer: draft.title, body: details },
      { id: "when", name: "When", sentence: "Date and time.", state: step === "when" ? "open" : "ahead", body: <fieldset className="os-calendar-fields" disabled={saving}>{when}</fieldset> },
    ]} notices={notices} status={{ word: saving ? "Saving event" : !draft.title.trim() ? "Name the event" : step === "event" ? "Set the time" : valid ? "Ready to add" : "Check the time", tone: saving ? "busy" : undefined }}
    acts={saving ? [] : [{ label: "Cancel", onAct: onBack, text: true },
      ...(step === "event" && draft.title.trim() ? [{ label: "Continue", tone: "primary" as const, onAct: () => setStep("when") }] : []),
      ...(step === "when" && valid ? [{ label: "Add event", tone: "primary" as const, onAct: save }] : [])]} />;
}

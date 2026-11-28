import { rowBool, rowString, type Row } from "@znasllc-io/memql-sdk-core/client";
import { addDays, compareDays, dayOf, type CalendarDay } from "../../kit/CalendarMonth";
import { flatten } from "../../kit/rows";
import { instantToLocal, localToInstant } from "../email/when";

export const EVENT_CONCEPT = "v1:calendar:calendarEvent";
export const FIRST_DAY = { year: 1000, month: 0, day: 1 };
export const LAST_DAY = { year: 9999, month: 11, day: 31 };

export interface CalendarEvent {
  id: string;
  title: string;
  startsAt: string;
  endsAt: string;
  location: string;
  notes: string;
  allDay: boolean;
  recurrence: string;
  source: string;
  externalRef: string;
}

export function eventFrom(raw: Row): CalendarEvent {
  const row = flatten(raw);
  return {
    id: rowString(row, "id"), title: rowString(row, "title"),
    startsAt: rowString(row, "startsAt"), endsAt: rowString(row, "endsAt"),
    allDay: rowBool(row, "allDay"), location: rowString(row, "location"), notes: rowString(row, "notes"),
    source: rowString(row, "source"), externalRef: rowString(row, "externalRef"), recurrence: rowString(row, "recurrence"),
  };
}

export function localMidnight(day: CalendarDay): Date {
  return new Date(day.year, day.month, day.day);
}

export function dayWindow(day: CalendarDay) {
  return { windowStart: localMidnight(day).toISOString(), windowEnd: localMidnight(addDays(day, 1)).toISOString() };
}

export function dayLabel(day: CalendarDay) {
  return localMidnight(day).toLocaleDateString(undefined, { weekday: "long", month: "long", day: "numeric", year: "numeric" });
}

export function eventTime(event: CalendarEvent) {
  const start = new Date(event.startsAt);
  const end = event.endsAt ? new Date(event.endsAt) : null;
  if (event.allDay) {
    const first = start.toLocaleDateString();
    const last = end && new Date(end.getTime() - 1).toLocaleDateString();
    return last && last !== first ? `All day · ${first} – ${last}` : "All day";
  }
  const time = (date: Date) => date.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" });
  if (!end) return time(start);
  if (start.toDateString() === end.toDateString()) return `${time(start)} – ${time(end)}`;
  return `${start.toLocaleDateString()} ${time(start)} – ${end.toLocaleDateString()} ${time(end)}`;
}

function lastDayOf(event: CalendarEvent): CalendarDay {
  // The end boundary is exclusive. Older all-day rows can omit it entirely.
  return dayOf(new Date(event.endsAt ? Math.max(Date.parse(event.startsAt), Date.parse(event.endsAt) - 1) : event.startsAt));
}

export function eventDraft(day: CalendarDay, event?: CalendarEvent) {
  const at = (hour: number) => instantToLocal(new Date(day.year, day.month, day.day, hour));
  return {
    title: event?.title ?? "", location: event?.location ?? "", notes: event?.notes ?? "",
    allDay: event?.allDay ?? false,
    start: event ? instantToLocal(new Date(event.startsAt)) : at(9),
    end: event ? (event.endsAt ? instantToLocal(new Date(event.endsAt)) : "") : at(10),
    firstDay: event ? dayOf(new Date(event.startsAt)) : day,
    lastDay: event ? lastDayOf(event) : day,
  };
}

export type EventDraft = ReturnType<typeof eventDraft>;

function enteredInstant(value: string, original?: string) {
  // Keep an unchanged event instant through an edit, including the second
  // occurrence of a repeated hour and seconds the minute picker doesn't show.
  if (original && instantToLocal(new Date(original)) === value) return original;
  const instant = localToInstant(value);
  // A skipped wall time at the spring transition is normalized by Date.
  return instant && instantToLocal(new Date(instant)) === value ? instant : null;
}

export function eventValues(draft: EventDraft, original?: CalendarEvent) {
  let startsAt = enteredInstant(draft.start, original?.startsAt);
  let endsAt = draft.end ? enteredInstant(draft.end, original?.endsAt) : null;
  if (draft.allDay) {
    if (compareDays(draft.firstDay, draft.lastDay) > 0) return { error: "Choose a last day on or after the first day." } as const;
    startsAt = original?.allDay && compareDays(dayOf(new Date(original.startsAt)), draft.firstDay) === 0
      ? original.startsAt : localMidnight(draft.firstDay).toISOString();
    endsAt = original?.allDay && compareDays(lastDayOf(original), draft.lastDay) === 0
      ? original.endsAt || null : localMidnight(addDays(draft.lastDay, 1)).toISOString();
  }
  if (!startsAt || (!draft.allDay && draft.end && !endsAt)) return { error: "Choose a start and end that exist in your time zone." } as const;
  if (endsAt && Date.parse(endsAt) <= Date.parse(startsAt)) return { error: "The event must end after it starts." } as const;
  return { value: { title: draft.title.trim(), startsAt, endsAt: endsAt ?? undefined, allDay: draft.allDay,
    location: draft.location.trim(), notes: draft.notes.trim() } } as const;
}

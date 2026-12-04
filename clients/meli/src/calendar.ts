import { temporaryFailure, problem, type MeliMessage } from "./problems";
import { useEffect, useState } from "react";
import type { Request } from "./data";
import { record } from "./scene";

export interface CalendarWork {
  id: string;
  kind: "event";
  eventId: string;
  name: string;
  date: string;
  endsAt: string;
  allDay: boolean;
  state: string;
  status: number;
  context: string;
  accountId?: string;
  location?: string;
  notes?: string;
  workId?: string;
  workDate?: string;
}

export function dayKey(date: Date) {
  return [
    String(date.getFullYear()).padStart(4, "0"),
    String(date.getMonth() + 1).padStart(2, "0"),
    String(date.getDate()).padStart(2, "0"),
  ].join("-");
}
export function localDay(day: string) {
  const [year, month, date] = day.split("-").map(Number);
  return new Date(year!, month! - 1, date || 1);
}
export function shiftMonth(month: string, offset: number) {
  const date = localDay(month);
  date.setMonth(date.getMonth() + offset);
  return dayKey(date).slice(0, 7);
}
export function eventTouchesDay(row: CalendarWork, day: string) {
  const start = localDay(day),
    end = localDay(day);
  end.setDate(end.getDate() + 1);
  return touches(row, +start, +end);
}

function touches(row: CalendarWork, start: number, end: number) {
  const from = Date.parse(row.date);
  const until = row.endsAt ? Date.parse(row.endsAt) : from;
  return from < end && (until > from ? until > start : from >= start);
}

// A meeting that spans the selected period is also reachable from its shortcut.
export function calendarShortcut(
  rows: readonly CalendarWork[],
  path: string[],
  week: string | undefined,
  now: number,
) {
  let start = -Infinity,
    end = Infinity;
  const [year, month = 1, day = 1, hour = 0] = path.map(Number);
  if (year !== undefined) {
    const first = new Date(year, month - 1, week ? Number(week) : day, hour);
    const next = new Date(first);
    if (week) {
      next.setDate(
        Math.min(
          new Date(year, month, 0).getDate() + 1,
          first.getDate() + 1 + ((7 - first.getDay()) % 7),
        ),
      );
    } else if (path.length === 1) next.setFullYear(year + 1);
    else if (path.length === 2) next.setMonth(month);
    else if (path.length === 3) next.setDate(day + 1);
    else next.setHours(hour + 1);
    start = +first;
    end = +next;
  }
  // The schedule is newest first. Favor the earliest unfinished appointment.
  let upcoming: CalendarWork | undefined, past: CalendarWork | undefined;
  for (const row of rows) {
    if (row.status !== 3 || !touches(row, start, end)) continue;
    if (row.state === "scheduled" && Date.parse(row.endsAt || row.date) >= now)
      upcoming = row;
    else if (row.state === "past" || row.state === "scheduled") past ??= row;
  }
  if (upcoming) return { label: "Open next event", row: upcoming };
  if (past) return { label: "View scheduled work", row: past };
}
export function eventTime(row: CalendarWork) {
  if (row.allDay) return "All day";
  const time = (value: string) =>
    new Date(value).toLocaleTimeString(undefined, {
      hour: "numeric",
      minute: "2-digit",
    });
  if (!row.endsAt) return time(row.date);
  const start = new Date(row.date),
    end = new Date(row.endsAt);
  return dayKey(start) === dayKey(end)
    ? time(row.date) + " – " + time(row.endsAt)
    : time(row.date) + " – " + end.toLocaleString();
}

export async function readCalendar(
  request: Request,
  month: string,
  signal: AbortSignal,
) {
  const seen = new Set<string>(),
    rows = new Map<string, CalendarWork>();
  const query = new URLSearchParams({
    tz: Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC",
  });
  if (month) query.set("month", month);
  for (;;) {
    const data = await request(
      "/meli/calendar?" + query,
      "GET",
      undefined,
      signal,
    );
    if (
      !record(data) ||
      data.unit !== "occurrence" ||
      !Array.isArray(data.rows) ||
      typeof data.cursor !== "string"
    )
      throw Error("The calendar returned an invalid page.");
    for (const v of data.rows) {
      if (
        !record(v) ||
        typeof v.id !== "string" ||
        !v.id ||
        v.kind !== "event" ||
        typeof v.eventId !== "string" ||
        typeof v.name !== "string" ||
        typeof v.date !== "string" ||
        !Number.isFinite(Date.parse(v.date)) ||
        (v.endsAt != null &&
          v.endsAt !== "" &&
          (typeof v.endsAt !== "string" ||
            !Number.isFinite(Date.parse(v.endsAt)))) ||
        typeof v.allDay !== "boolean" ||
        typeof v.state !== "string" ||
        typeof v.status !== "number"
      )
        throw Error("The calendar returned an invalid event.");
      rows.set(v.id, {
        kind: "event",
        id: v.id,
        eventId: v.eventId,
        name: v.name,
        date: v.date,
        endsAt: typeof v.endsAt === "string" ? v.endsAt : "",
        allDay: v.allDay,
        state: v.state,
        status: v.status,
        context: "Calendar",
        notes: typeof v.notes === "string" ? v.notes : undefined,
        location: typeof v.location === "string" ? v.location : undefined,
        workDate: typeof v.workDate === "string" ? v.workDate : undefined,
        workId: typeof v.workId === "string" ? v.workId : undefined,
        accountId: typeof v.accountId === "string" ? v.accountId : undefined,
      });
    }
    if (!data.cursor) break;
    if (seen.has(data.cursor))
      throw Error("The calendar returned an invalid continuation.");
    seen.add(data.cursor);
    query.set("cursor", data.cursor);
  }
  return [...rows.values()];
}

const blank: CalendarWork[] = [];
export function useCalendar(request: Request, enabled: boolean, month: string) {
  const [data, set] = useState<{
    source: Request;
    month: string;
    rows: CalendarWork[];
    error: MeliMessage;
  } | null>(null);
  const [revision, refresh] = useState(0);
  useEffect(() => {
    if (!enabled) {
      set(null);
      return;
    }
    const c = new AbortController();
    let running = false;
    async function load() {
      if (running || document.hidden) return;
      running = true;
      try {
        const rows = await readCalendar(request, month, c.signal);
        if (!c.signal.aborted) set({ source: request, month, rows, error: "" });
      } catch (e) {
        if (!c.signal.aborted)
          set((previous) => ({
            source: request,
            month,
            rows:
              previous?.source === request &&
              previous.month === month &&
              temporaryFailure(e)
                ? previous.rows
                : blank,
            error: problem(e, "Meli couldn’t load your calendar."),
          }));
      } finally {
        running = false;
      }
    }
    void load();
    const timer = window.setInterval(load, 60000);
    window.addEventListener("focus", load);
    document.addEventListener("visibilitychange", load);
    return () => {
      c.abort();
      window.clearInterval(timer);
      window.removeEventListener("focus", load);
      document.removeEventListener("visibilitychange", load);
    };
  }, [request, month, enabled, revision]);
  const current =
    enabled && data?.source === request && data.month === month ? data : null;
  return {
    rows: current?.rows ?? blank,
    error: current?.error ?? "",
    loading: enabled && !current,
    retry: () => refresh((r) => r + 1),
  };
}

export interface MonthGrid {
  month: string;
  counts: Map<string, number>;
  open: (day: string) => void;
}
export function monthGridDays(month: string) {
  const start = localDay(month);
  const length = new Date(
    start.getFullYear(),
    start.getMonth() + 1,
    0,
  ).getDate();
  const days = Array.from(
    { length },
    (_, i) => month + "-" + String(i + 1).padStart(2, "0"),
  );
  return { days, offset: (start.getDay() + 6) % 7 };
}

export const weekLabels = Array.from({ length: 7 }, (_, i) =>
  new Date(2024, 0, 1 + i).toLocaleDateString(undefined, { weekday: "short" }),
);

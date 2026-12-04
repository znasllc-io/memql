import { problem, type MeliMessage, InputHint } from "./problems";
import { useEffect, useMemo, useReducer, useRef, useState } from "react";
import { Canvas, type CanvasView, type Entry } from "./Canvas";
import {
  dayKey,
  localDay,
  shiftMonth,
  useCalendar,
  eventTime,
  eventTouchesDay,
  type CalendarWork,
} from "./calendar";
import type { Request } from "./data";
import type { Place } from "./navigation";
import { readHistory, type HiveGoal } from "./runtime/history";
import type { MeliClient } from "./runtime/client";
import { title } from "./scene";
import { suggestionRequestId } from "./Suggestions";

const temporalLabel = (date: string, day = false) =>
  localDay(date).toLocaleDateString(
    undefined,
    day
      ? { weekday: "long", month: "long", day: "numeric", year: "numeric" }
      : { month: "long", year: "numeric" },
  );

export function WorkCalendar({
  place,
  view,
  request,
  push,
  open,
  canSchedule,
  hasWork,
}: {
  place: Extract<Place, { type: "calendar" }>;
  view: CanvasView;
  request: Request;
  push: (p: Place) => void;
  open: (row: HiveGoal) => void;
  canSchedule: boolean;
  hasWork: boolean;
}) {
  const month = place.month,
    day = place.day;
  const events = useCalendar(request, true, month);
  const [state, set] = useState<{
    work: HiveGoal[];
    counts: Map<string, number>;
    error: MeliMessage;
    cursor: string;
  }>({ work: [], counts: new Map(), error: "", cursor: "" });
  const [busy, lock] = useState(false);
  const pending = useRef<AbortController | null>(null);
  const [shown, show] = useState(6);
  const load = async (cursor = "") => {
    if (!hasWork || pending.current) return;
    const c = new AbortController();
    pending.current = c;
    lock(true);
    try {
      const q = new URLSearchParams({
        tz: Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC",
        path: (day || month).replaceAll("-", "/"),
      });
      if (cursor) q.set("cursor", cursor);
      const page = readHistory(
        await request("/meli/history?" + q, "GET", undefined, c.signal),
      );
      if (c.signal.aborted) return;
      if (cursor && page.cursor === cursor)
        throw Error("Work history returned a repeated continuation.");
      set((prev) => ({
        work: cursor
          ? [
              ...new Map(
                [...prev.work, ...page.rows].map((r) => [r.id, r]),
              ).values(),
            ]
          : page.rows,
        counts: new Map(
          page.buckets.map((b) => [month + "-" + b.key, b.count]),
        ),
        error: "",
        cursor: page.cursor,
      }));
    } catch (e) {
      if (!c.signal.aborted)
        set({
          work: [],
          counts: new Map(),
          error: problem(e, "Meli couldn’t load your work calendar."),
          cursor: "",
        });
    } finally {
      if (pending.current === c) {
        pending.current = null;
        lock(false);
      }
    }
  };
  useEffect(() => {
    void load();
    return () => {
      pending.current?.abort();
      pending.current = null;
    };
  }, [request, day, month, hasWork]);
  const counts = useMemo(() => {
    const counts = new Map(state.counts);
    const start = localDay(month),
      end = localDay(shiftMonth(month, 1));
    const linked = new Set<string>();
    for (const event of events.rows) {
      const from = Date.parse(event.date),
        till = event.endsAt
          ? Math.max(from, Date.parse(event.endsAt) - 1)
          : from;
      const day = localDay(dayKey(new Date(Math.max(+start, from))));
      for (; +day <= till && day < end; day.setDate(day.getDate() + 1)) {
        const key = dayKey(day);
        if (event.workId) {
          const link = key + "|" + event.workId;
          if (
            linked.has(link) ||
            (event.workDate && dayKey(new Date(event.workDate)) === key)
          )
            continue;
          linked.add(link);
        }
        counts.set(key, (counts.get(key) || 0) + 1);
      }
    }
    return counts;
  }, [events.rows, state.counts, month]);
  const dayEvents = day
    ? events.rows.filter((e) => eventTouchesDay(e, day))
    : [];
  const today = dayKey(new Date());
  const chooseDay = (day: string) =>
    push({ type: "calendar", month: day.slice(0, 7), day });
  const shift = (offset: number) => {
    if (day) {
      const d = localDay(day);
      d.setDate(d.getDate() + offset);
      chooseDay(dayKey(d));
    } else push({ type: "calendar", month: shiftMonth(month, offset) });
  };
  const agenda = [
    ...dayEvents.map((row) => ({
      date: row.date,
      id: row.id,
      title: row.name,
      detail: eventTime(row) + " · Calendar",
      status: row.status,
      action: () => push({ type: "event", row }),
    })),
    ...state.work
      .filter((row) => !dayEvents.some((event) => event.workId === row.id))
      .map((row) => ({
        date: row.date,
        id: row.id,
        title: row.name,
        detail:
          new Date(row.date).toLocaleTimeString(undefined, {
            hour: "numeric",
            minute: "2-digit",
          }) +
          " · " +
          title(row.state),
        status: row.status,
        action: () => open(row),
      })),
  ].sort(
    (a, b) =>
      Date.parse(a.date) - Date.parse(b.date) || a.id.localeCompare(b.id),
  );
  const entries: Entry[] = day
    ? agenda.slice(0, shown)
    : [
        {
          title: temporalLabel(month),
          calendar: { month, counts, open: chooseDay },
        },
      ];
  return (
    <Canvas
      view={{
        ...view,
        heading: temporalLabel(day || month, !!day),
        trail: "Work calendar",
        subtitle: day
          ? (events.loading || busy) && !agenda.length
            ? "Reading work…"
            : agenda.length
              ? agenda.length +
                (state.cursor ? "+" : "") +
                (agenda.length === 1 && !state.cursor
                  ? " work item"
                  : " work items")
              : events.error || state.error
                ? undefined
                : "No work scheduled or started on this day."
          : undefined,
        entries,
        actions: [
          {
            label: day ? "Previous day" : "Previous month",
            glyph: "previous",
            invoke: () => shift(-1),
          },
          { label: day ? "Next day" : "Next month", glyph: "next", invoke: () => shift(1) },
          ...(day
            ? [
                {
                  label: "Month",
                  invoke: () => push({ type: "calendar", month }),
                },
              ]
            : []),
          ...((day || month) !== (day ? today : today.slice(0, 7))
            ? [{ label: "Today", invoke: () => chooseDay(today) }]
            : []),
          ...(canSchedule
            ? [
                {
                  label: "Schedule work",
                  invoke: () =>
                    push({
                      type: "schedule",
                      day:
                        day ||
                        (today.startsWith(month) ? today : month + "-01"),
                    }),
                },
              ]
            : []),
          ...(day && shown < agenda.length
            ? [{ label: "Show more work", invoke: () => show(shown + 6) }]
            : []),
          ...(day && state.cursor
            ? [
                {
                  label: "Earlier work",
                  disabled: busy,
                  invoke: () => void load(state.cursor),
                },
              ]
            : []),
          ...(events.error || state.error
            ? [
                {
                  label: "Retry",
                  invoke: () => {
                    events.retry();
                    void load();
                  },
                },
              ]
            : []),
        ],
        message: events.error || state.error || view.message,
      }}
    />
  );
}

export function CalendarItem({
  row,
  view,
  push,
  startWork,
  request,
  open,
}: {
  row: CalendarWork;
  request?: Request;
  open?: (row: HiveGoal) => void;
  startWork?: (words: string) => void;
  view: CanvasView;
  push: (p: Place) => void;
}) {
  const day = dayKey(new Date(row.date));
  const current = useRef<AbortController | null>(null),
    [error, fail] = useState<MeliMessage>("");
  useEffect(() => () => current.current?.abort(), [row.workId]);
  async function openLinked() {
    if (!row.workId || !request || !open || current.current) return;
    const c = new AbortController();
    current.current = c;
    fail("");
    try {
      const q = new URLSearchParams({
        goal: row.workId,
        tz: Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC",
      });
      const result = readHistory(
        await request("/meli/history?" + q, "GET", undefined, c.signal),
      );
      if (c.signal.aborted) return;
      const linked = result.rows.find((r) => r.id === row.workId);
      if (!linked)
        throw new InputHint("The linked work is no longer available.");
      open(linked);
    } catch (e) {
      if (!c.signal.aborted)
        fail(problem(e, "Meli couldn’t open the linked work."));
    } finally {
      if (current.current === c) current.current = null;
    }
  }
  return (
    <Canvas
      view={{
        ...view,
        message: error || view.message,
        heading: row.name,
        trail: "Calendar   ›   Work cell",
        subtitle: row.state === "scheduled" ? "Planned work" : "Calendar work",
        entries: [
          { title: temporalLabel(day, true), detail: eventTime(row) },
          ...(row.notes ? [{ title: "Notes", detail: row.notes }] : []),
          ...(row.location
            ? [{ title: "Location", detail: row.location }]
            : []),
        ],
        actions: [
          ...(row.workId && open && request
            ? [{ label: "Open linked work", invoke: () => void openLinked() }]
            : []),
          ...(startWork
            ? [
                {
                  label: "Start related work",
                  invoke: () =>
                    startWork(
                      "Prepare for " +
                        row.name +
                        " on " +
                        temporalLabel(day, true) +
                        "." +
                        (row.notes ? " " + row.notes : ""),
                    ),
                },
              ]
            : []),
          {
            label: "Open day",
            invoke: () =>
              push({ type: "calendar", month: day.slice(0, 7), day }),
          },
        ],
      }}
    />
  );
}

function localInput(date: Date) {
  return (
    dayKey(date) +
    "T" +
    String(date.getHours()).padStart(2, "0") +
    ":" +
    String(date.getMinutes()).padStart(2, "0")
  );
}
export function scheduledInstant(value: string) {
  const date = new Date(value);
  if (
    !/^\d{4}-\d\d-\d\dT\d\d:\d\d$/.test(value) ||
    !Number.isFinite(+date) ||
    localInput(date) !== value
  )
    throw new InputHint("Choose a valid local date and time.");
  return date.toISOString();
}
type Field = "name" | "start" | "end" | "location" | "notes";
export interface ScheduleEditor {
  id: string;
  draft: Record<Field, string>;
  sending: boolean;
  error: MeliMessage;
  notify?: () => void;
}
const labels: Record<Field, string> = {
  name: "Work title",
  start: "Starts",
  end: "Ends",
  location: "Location",
  notes: "Notes",
};
export function ScheduleWork({
  place,
  view,
  client,
  saved,
  onScheduled,
}: {
  place: Extract<Place, { type: "schedule" }>;
  view: CanvasView;
  client: MeliClient;
  saved: (day: string) => void;
  onScheduled?: (id: string) => void;
}) {
  const [editor] = useState<ScheduleEditor>(() => {
    if (view.position?.schedule) return view.position.schedule;
    const suggested = place.startsAt ? new Date(place.startsAt) : null;
    const date = place.day ? localDay(place.day) : new Date();
    if (!place.day || dayKey(date) === dayKey(new Date())) {
      const now = new Date();
      date.setHours(now.getHours() + 1, 0, 0, 0);
    } else date.setHours(9);
    const draft = {
      name: place.name ?? "",
      start: localInput(
        suggested && Number.isFinite(+suggested) ? suggested : date,
      ),
      end:
        place.endsAt && Number.isFinite(Date.parse(place.endsAt))
          ? localInput(new Date(place.endsAt))
          : "",
      location: "",
      notes: place.notes || "",
    };
    const editor = {
      id: crypto.randomUUID(),
      draft,
      sending: false,
      error: "",
    };
    if (view.position) view.position.schedule = editor;
    return editor;
  });
  const [edit, field] = useState<Field | null>(null);
  const [, redraw] = useReducer((v: number) => v + 1, 0);
  useEffect(() => {
    editor.notify = redraw;
    return () => {
      delete editor.notify;
    };
  }, [editor]);
  const { draft, sending, error } = editor;
  function set(value: Record<Field, string>) {
    editor.draft = value;
    redraw();
  }
  async function save() {
    if (editor.sending) return;
    editor.error = "";
    try {
      const name = draft.name.trim();
      if (!name) throw new InputHint("Enter a work title.");
      const startsAt = scheduledInstant(draft.start),
        endsAt = draft.end ? scheduledInstant(draft.end) : undefined;
      if (endsAt && Date.parse(endsAt) <= Date.parse(startsAt))
        throw new InputHint("The end must follow the start.");
      editor.sending = true;
      editor.notify?.();
      const result = await client.read("schedule", {
        eventId: place.suggestionId
          ? "meli-followup-" + (await suggestionRequestId(place.suggestionId))
          : editor.id,
        title: name,
        startsAt,
        endsAt,
        location: draft.location.trim() || undefined,
        notes: draft.notes.trim() || undefined,
      });
      if (!result.rows.length)
        throw Error("The calendar did not confirm this work.");
      if (place.suggestionId) onScheduled?.(place.suggestionId);
      saved(draft.start.slice(0, 10));
    } catch (e) {
      editor.error = problem(
        e,
        "Meli couldn’t confirm that your work was scheduled. Check the calendar before trying again.",
      );
    } finally {
      editor.sending = false;
      editor.notify?.();
    }
  }
  return (
    <>
      <Canvas
        view={{
          ...view,
          heading: "Schedule work",
          trail: "Calendar",
          subtitle: "Add a commitment to your calendar.",
          entries: (Object.keys(labels) as Field[]).map((k) => ({
            title: labels[k],
            detail: draft[k]
              ? k === "start" || k === "end"
                ? new Date(draft[k]).toLocaleString()
                : draft[k]
              : k === "name"
                ? "Enter a title"
                : "Optional",
            action: sending ? undefined : () => field(k),
          })),
          actions: [
            {
              label: "Save to calendar",
              disabled: sending,
              invoke: () => void save(),
            },
          ],
          message: error || view.message,
          ask: undefined,
          voice: undefined,
        }}
      />
      {edit && (
        <dialog open className="native-dialog" aria-label={labels[edit]}>
          <form
            onSubmit={(e) => {
              e.preventDefault();
              field(null);
            }}
          >
            <label>
              {labels[edit]}
              {edit === "notes" ? (
                <textarea
                  autoFocus
                  value={draft.notes}
                  onChange={(e) => set({ ...draft, notes: e.target.value })}
                />
              ) : (
                <input
                  autoFocus
                  required={edit === "name" || edit === "start"}
                  type={
                    edit === "start" || edit === "end"
                      ? "datetime-local"
                      : "text"
                  }
                  value={draft[edit]}
                  onChange={(e) => set({ ...draft, [edit]: e.target.value })}
                />
              )}
            </label>
            <button>Done</button>
          </form>
        </dialog>
      )}
    </>
  );
}

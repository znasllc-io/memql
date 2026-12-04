import {
  act,
  cleanup,
  render,
  waitFor,
} from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { webcrypto } from "node:crypto";
import { History } from "../src/runtime/history";
import { CalendarItem, WorkCalendar, ScheduleWork } from "../src/WorkCalendar";
import type { MeliClient } from "../src/runtime/client";
import type { CanvasView } from "../src/Canvas";
import { Journey, type Place } from "../src/navigation";
import {
  dayKey,
  eventTouchesDay,
  localDay,
  monthGridDays,
  calendarShortcut,
  readCalendar,
  shiftMonth,
} from "../src/calendar";
let surface: CanvasView;
vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    surface = view;
    return null;
  },
}));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
const base = { key: "test", heading: "" };
const date = "2027-02-08T09:45:00",
  end = "2027-02-08T10:45:00";
const event = {
  id: "event-a/occurrence",
  eventId: "event-a",
  kind: "event" as const,
  name: "Release review",
  date: new Date(date).toISOString(),
  endsAt: new Date(end).toISOString(),
  state: "scheduled",
  status: 3,
  allDay: false,
  context: "Calendar",
  location: "Design room",
  notes: "Check the artifacts",
};
const calendar = { unit: "occurrence", rows: [event], cursor: "" };
const history = { unit: "goal", rows: [], cursor: "", buckets: [] };
const action = (label: string) =>
  surface.actions!.find((a) => a.label === label)!;
describe("Meli work calendar", () => {
  it("opens ongoing work across month and week boundaries before later appointments", () => {
    const rows = [
      {
        ...event,
        id: "later",
        date: new Date(2027, 1, 4, 16).toISOString(),
        endsAt: "",
      },
      {
        ...event,
        id: "next",
        date: new Date(2027, 1, 1, 18).toISOString(),
        endsAt: "",
      },
      {
        ...event,
        id: "ongoing",
        date: new Date(2027, 0, 31, 18).toISOString(),
        endsAt: new Date(2027, 1, 1, 10).toISOString(),
      },
    ];
    const now = +new Date(2027, 1, 1, 9);
    expect(calendarShortcut(rows, ["2027", "02"], "01", now)?.row.id).toBe(
      "ongoing",
    );
    expect(
      calendarShortcut(rows, ["2027", "02", "01", "10"], undefined, now),
    ).toBeUndefined();
    expect(
      calendarShortcut(rows, ["2027", "02", "02"], undefined, now),
    ).toBeUndefined();
  });
  it("keeps scheduled work through a temporary refresh failure and clears it when access is revoked", async () => {
    let status = 200;
    const request = vi.fn(async (path: string) => {
      if (!path.startsWith("/meli/calendar")) return history;
      if (status !== 200)
        throw Object.assign(new Error("Failed to read calendar"), { status });
      return calendar;
    });
    render(
      <WorkCalendar
        place={{ type: "calendar", month: "2027-02", day: "2027-02-08" }}
        request={request}
        view={base}
        hasWork
        push={vi.fn()}
        open={vi.fn()}
      />,
    );
    const hasEvent = () =>
      surface.entries?.some((row) => row.title === event.name);
    await waitFor(() => expect(hasEvent()).toBe(true));
    status = 503;
    act(() => {
      window.dispatchEvent(new Event("focus"));
    });
    await waitFor(() => expect(action("Retry")).toBeDefined());
    expect(hasEvent()).toBe(true);
    status = 403;
    act(() => action("Retry").invoke());
    await waitFor(() => expect(hasEvent()).toBe(false));
    status = 200;
    act(() => action("Retry").invoke());
    await waitFor(() => expect(hasEvent()).toBe(true));
    expect(action("Retry")).toBeUndefined();
  });

  it("navigates month and day on the canvas and opens a real scheduled cell with its time and notes", async () => {
    const push = vi.fn(),
      start = vi.fn();
    const request = vi.fn(async (path: string) =>
      path.startsWith("/meli/calendar") ? calendar : history,
    );
    const { unmount } = render(
      <WorkCalendar
        place={{ type: "calendar", month: "2027-02" }}
        request={request}
        view={base}
        hasWork
        canSchedule
        push={push}
        open={vi.fn()}
      />,
    );
    await waitFor(() =>
      expect(surface.entries![0]!.calendar!.counts.get("2027-02-08")).toBe(1),
    );
    surface.entries![0]!.calendar!.open("2027-02-08");
    expect(push).toHaveBeenCalledWith({
      type: "calendar",
      month: "2027-02",
      day: "2027-02-08",
    });
    action("Next month").invoke();
    expect(push).toHaveBeenCalledWith({ type: "calendar", month: "2027-03" });
    unmount();
    const detail = render(
      <WorkCalendar
        place={{ type: "calendar", month: "2027-02", day: "2027-02-08" }}
        request={request}
        view={base}
        hasWork
        canSchedule
        push={push}
        open={vi.fn()}
      />,
    );
    await waitFor(() =>
      expect(surface.entries?.[0]?.title).toBe("Release review"),
    );
    surface.entries![0]!.action!();
    expect(push).toHaveBeenCalledWith({
      type: "event",
      row: expect.objectContaining({ id: event.id }),
    });
    detail.unmount();
    render(
      <CalendarItem row={event} view={base} push={push} startWork={start} />,
    );
    expect(surface.entries).toContainEqual({
      title: "Notes",
      detail: event.notes,
    });
    action("Start related work").invoke();
    expect(start).toHaveBeenCalledWith(expect.stringContaining(event.notes));
  });
  it("makes every scheduled item addressable without expanding the work list", async () => {
    const rows = Array.from({ length: 36 }, (_, i) => ({
      ...event,
      id: "scheduled-" + i,
      eventId: "event-" + i,
      name: "Meeting " + i,
    }));
    const request = vi.fn(async () => ({ ...calendar, rows }));
    const push = vi.fn();
    render(
      <History
        place={{ type: "time", path: ["2027", "02", "08"] }}
        hasWorkAccess={false}
        calendarAllowed
        request={request}
        view={base}
        cache={{ pages: new Map(), maps: new Map() }}
        push={push}
        open={vi.fn()}
      />,
    );
    await waitFor(() => expect(surface.hiveList?.count).toBe(rows.length));
    expect(surface.entries).toHaveLength(6);
    expect(
      surface.actions?.some((action) => action.label === "More calendar work"),
    ).toBe(false);
    const far = surface.hiveList!.entry(35)!;
    expect(far.status).toBe(3);
    const before = request.mock.calls.length;
    await act(async () =>
      surface.hiveList!.reveal(32, 36, new AbortController().signal),
    );
    expect(request.mock.calls.length).toBe(before);
    far.action!();
    expect(push).toHaveBeenCalledWith({
      type: "event",
      row: expect.objectContaining({ name: far.title }),
    });
  });

  it("adds upcoming appointments to the Hive without mixing in past events or duplicating work-linked appointments", async () => {
    const request = vi.fn(async (path: string) =>
      path.startsWith("/meli/calendar")
        ? {
            ...calendar,
            rows: [
              event,
              { ...event, id: "old", state: "past" },
              { ...event, id: "linked", workId: "v1:work:goal:g" },
            ],
          }
        : history,
    );
    const push = vi.fn();
    const props = {
      hasWorkAccess: true,
      request,
      view: base,
      cache: { pages: new Map(), maps: new Map() },
      open: vi.fn(),
      push,
      calendarAllowed: true,
      canSchedule: true,
    };
    const { rerender } = render(
      <History {...props} key="root" place={{ type: "time", path: [] }} />,
    );
    await waitFor(() => expect(surface.entries?.[0]?.key).toBe("2027"));
    expect(surface.hiveMap?.items).toEqual([
      {
        hiveKind: "cell",
        key: event.id,
        group: "2027",
        region: "2027",
        order: 0,
        status: 3,
      },
    ]);
    await act(async () => surface.hiveMap!.open(event.id));
    expect(push).toHaveBeenLastCalledWith({
      type: "time",
      path: ["2027", "02", "08", "09"],
    });
    expect(surface.emptyHive).toBeUndefined();
    rerender(
      <History
        {...props}
        key="cells"
        place={{ type: "time", path: [], allCells: true }}
      />,
    );
    await waitFor(() =>
      expect(surface.hiveMap?.items).toEqual([
        {
          hiveKind: "cell",
          key: event.id,
          region: "2027",
          order: 0,
          status: 3,
        },
      ]),
    );
    await waitFor(() => expect(surface.subtitle).toBe("1 work cell"));
    await act(async () => surface.hiveMap!.open(event.id));
    expect(push).toHaveBeenCalledWith({
      type: "event",
      row: expect.objectContaining({ id: event.id }),
    });
    expect(action("Schedule work")).toBeUndefined();
    rerender(
      <History
        {...props}
        place={{ type: "time", path: [], presentation: "calendar" }}
      />,
    );
    await waitFor(() => expect(surface.hiveToolbar?.mode).toBe("calendar"));
    expect(action("Schedule work")).toBeUndefined();
    surface.menu!.find((a) => a.label === "Schedule work")!.invoke();
    expect(push).toHaveBeenCalledWith({ type: "schedule", day: undefined });
  });
  it("keeps other scheduled cells as outlines while zooming to a calendar week", async () => {
    const other = {
      ...event,
      id: "next-year",
      date: new Date(2028, 0, 3, 10).toISOString(),
    };
    const request = vi.fn(async (url: string) => {
      const params = new URL(url, "https://meli.test").searchParams;
      if (url.startsWith("/meli/calendar"))
        return {
          ...calendar,
          rows: params.has("month") ? [event] : [event, other],
        };
      throw new Error("Calendar-only account");
    });
    const push = vi.fn();
    render(
      <History
        hasWorkAccess={false}
        calendarAllowed
        cache={{ pages: new Map(), maps: new Map() }}
        request={request}
        view={base}
        place={{ type: "time", path: ["2027", "02"], week: "08" }}
        push={push}
        open={vi.fn()}
      />,
    );
    await waitFor(() => expect(surface.hiveMap?.items).toHaveLength(2));
    expect(surface.hiveMap!.items).toContainEqual(
      expect.objectContaining({ key: other.id, region: "2028", outline: true }),
    );
    expect(surface.hiveMap!.items).toContainEqual(
      expect.objectContaining({
        key: event.id,
        region: "2027",
        group: "2027/02/08",
      }),
    );
    expect(surface.subtitle).toBe("2027 · 1 work cell · Daily combs");
    surface.hiveMap!.open(other.id);
    expect(push).not.toHaveBeenCalled();
    await act(async () => surface.hiveMap!.open(event.id));
    expect(push).toHaveBeenCalledWith({
      type: "time",
      path: ["2027", "02", "08", "09"],
    });
  });
  it("keeps suggested notes editable, saves the confirmed appointment once, and acknowledges it only after success", async () => {
    vi.stubGlobal("crypto", webcrypto);
    const read = vi
      .fn()
      .mockRejectedValueOnce(Error("offline"))
      .mockResolvedValueOnce({ rows: [{ id: "event" }] });
    const saved = vi.fn(),
      used = vi.fn();
    render(
      <ScheduleWork
        place={{
          type: "schedule",
          name: "Review pipeline",
          notes: "Original notes",
          suggestionId: "s2",
          startsAt: new Date(date).toISOString(),
        }}
        view={base}
        client={{ read } as unknown as MeliClient}
        saved={saved}
        onScheduled={used}
      />,
    );
    expect(read).not.toHaveBeenCalled();
    act(() => surface.entries!.find((e) => e.title === "Notes")!.action!());
    expect(surface.command).toMatchObject({ purpose: "field", context: "Notes", initialValue: "Original notes", inputType: "multiline" });
    expect(action("Save to calendar").disabled).toBe(true);
    act(() => surface.command!.cancel());
    expect(surface.entries!.find(e => e.title === "Notes")?.detail).toBe("Original notes");
    act(() => surface.entries!.find(e => e.title === "Starts")!.action!());
    expect(surface.command).toMatchObject({ context: "Starts", inputType: "datetime-local", required: true });
    act(() => surface.command!.cancel());
    act(() => surface.entries!.find(e => e.title === "Notes")!.action!());
    act(() => surface.command!.submit("Review only the failed test"));
    expect(read).not.toHaveBeenCalled();
    await act(async () => action("Save to calendar").invoke());
    await waitFor(() =>
      expect(surface.message).toMatchObject({
        message: expect.stringContaining("Check the calendar"),
      }),
    );
    expect(used).not.toHaveBeenCalled();
    expect(saved).not.toHaveBeenCalled();
    await act(async () => action("Save to calendar").invoke());
    await waitFor(() => expect(used).toHaveBeenCalledWith("s2"));
    expect(saved).toHaveBeenCalledWith("2027-02-08");
    expect(read.mock.calls[0]).toEqual(read.mock.calls[1]);
    expect(read.mock.calls[1]![1]).toMatchObject({
      title: "Review pipeline",
      notes: "Review only the failed test",
      startsAt: new Date(date).toISOString(),
    });
  });
  it("restores an ordinary draft on Back and retries an ambiguous save under its original event ID", async () => {
    const launch: Place = { type: "time", path: [] };
    const editor: Extract<Place, { type: "schedule" }> = {
      type: "schedule",
      startsAt: date,
    };
    const trail = new Journey(launch);
    trail.push(editor);
    const next: Place = {
      type: "calendar",
      month: "2027-02",
      day: "2027-02-08",
    };
    const save = vi.fn(() => trail.replace(editor, next));
    let fail!: (e: Error) => void;
    let succeed!: (value: unknown) => void;
    const read = vi
      .fn()
      .mockImplementationOnce(
        () =>
          new Promise((_, no) => {
            fail = no;
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise((yes) => {
            succeed = yes;
          }),
      );
    const mount = () =>
      render(
        <ScheduleWork
          place={editor}
          view={{ ...base, position: trail.positions[1] }}
          saved={save}
          client={{ read } as unknown as MeliClient}
        />,
      );
    let ui = mount();
    act(() =>
      surface.entries!.find((e) => e.title === "Work title")!.action!(),
    );
    expect(surface.command).toMatchObject({ purpose: "field", context: "Work title", required: true });
    act(() => surface.command!.submit("Release review"));
    act(() => action("Save to calendar").invoke());
    ui.unmount();
    trail.at(0);
    trail.at(1);
    ui = mount();
    expect(action("Save to calendar").disabled).toBe(true);
    act(() => action("Save to calendar").invoke());
    expect(read).toHaveBeenCalledTimes(1);
    await act(async () => fail(Error("Connection interrupted")));
    expect(surface.message).toMatchObject({
      message: expect.stringContaining("Check the calendar"),
    });
    expect(surface.entries!.find((e) => e.title === "Work title")?.detail).toBe(
      "Release review · Required",
    );
    act(() => action("Save to calendar").invoke());
    expect(read.mock.calls[0]).toEqual(read.mock.calls[1]);
    ui.unmount();
    trail.at(0);
    await act(async () => succeed({ rows: [{ id: "saved" }] }));
    expect(save).toHaveBeenCalledTimes(1);
    expect(trail.index).toBe(0);
    expect(trail.at(1)).toEqual(next);
    expect(trail.at(0)).toEqual(launch);
    expect(trail.entries).not.toContain(editor);
  });
  it("keeps midnight exclusive and handles leap months and pages containing only unsupported records", async () => {
    expect(monthGridDays("2028-02").days).toHaveLength(29);
    expect(shiftMonth("2026-12", 1)).toBe("2027-01");
    expect(dayKey(localDay("2027-01-07"))).toBe("2027-01-07");
    expect(
      eventTouchesDay(
        { ...event, endsAt: localDay("2027-02-09").toISOString() },
        "2027-02-09",
      ),
    ).toBe(false);
    const req = vi
      .fn()
      .mockResolvedValueOnce({ ...calendar, rows: [], cursor: "p2" })
      .mockResolvedValueOnce(calendar);
    const rows = await readCalendar(
      req,
      "2027-02",
      new AbortController().signal,
    );
    expect(rows.map((r) => r.id)).toEqual([event.id]);
  });
});

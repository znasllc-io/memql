import { act, cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { CanvasView } from "../src/Canvas";
import type { CalendarWork } from "../src/calendar";
import { type Place, datePath, Journey } from "../src/navigation";
import { History, type HistoryCache } from "../src/runtime/history";
import { calendarBranch, periodCalendar } from "../src/periodCalendar";

type Time = Extract<Place, { type: "time" }>;
let scene: CanvasView;
vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    scene = view;
    return null;
  },
}));
afterEach(cleanup);
const empty = { unit: "goal", buckets: [], rows: [], cursor: "" };
const event = (id: string, start: Date, end?: Date): CalendarWork => ({
  id,
  kind: "event",
  eventId: id,
  name: id,
  date: start.toISOString(),
  endsAt: end?.toISOString() ?? "",
  state: "scheduled",
  status: 3,
  context: "Calendar",
  allDay: false,
});
function harness(
  initial: Time,
  request: (url: string) => Promise<unknown>,
  work: boolean,
  calendar: boolean,
) {
  const cache: HistoryCache = { pages: new Map(), maps: new Map() };
  const push = vi.fn(),
    open = vi.fn();
  const props = {
    cache,
    request,
    view: { key: "view", heading: "" },
    push,
    open,
    hasWorkAccess: work,
    calendarAllowed: calendar,
  };
  const { rerender } = render(<History {...props} place={initial} />);
  return {
    push,
    open,
    cache,
    visit: (place: Time) => rerender(<History {...props} place={place} />),
  };
}
const grid = () => scene.entries![0]!.periodGrid!;
describe("Calendar on the Hive canvas", () => {
  it("preserves the selected year/month/week across the switch and opens days and hours in calendar mode", async () => {
    const morning = new Date(2027, 1, 8, 9);
    const meeting = event("Monthly review", morning, new Date(2027, 1, 8, 10));
    const request = vi.fn(async (url: string) => {
      if (url.includes("/calendar"))
        return { unit: "occurrence", rows: [meeting], cursor: "" };
      return url.includes("view=cells")
        ? { unit: "goal", cells: [], cursor: "" }
        : empty;
    });
    const place: Time = { type: "time", path: ["2027", "02"], week: "08" };
    const ui = harness(place, request, false, true);
    await waitFor(() => expect(scene.hiveToolbar).toBeDefined());
    act(() => scene.hiveToolbar!.setMode("calendar"));
    const switched = { ...place, presentation: "calendar" as const };
    expect(ui.push).toHaveBeenCalledWith(switched);
    ui.visit(switched);
    await waitFor(() =>
      expect(grid().cells.find((cell) => cell.title === "8")?.count).toBe(1),
    );
    expect(scene.hiveMap).toBeUndefined();
    expect(grid().cells.map((cell) => cell.title)).toEqual([
      "8",
      "9",
      "10",
      "11",
      "12",
      "13",
      "14",
    ]);
    expect(scene.hiveDepth!.active).toBe(3);
    act(() => scene.hiveToolbar!.setMode("hive"));
    expect(ui.push).toHaveBeenLastCalledWith({
      ...place,
      presentation: "hive",
    });
    act(() => grid().cells[0]!.open());
    const day = {
      type: "time" as const,
      path: ["2027", "02", "08"],
      presentation: "calendar" as const,
    };
    expect(ui.push).toHaveBeenLastCalledWith(day);
    ui.visit(day);
    await waitFor(() =>
      expect(grid().cells.find((cell) => cell.key.endsWith("/09"))?.count).toBe(
        1,
      ),
    );
    expect(grid().cells.find((cell) => cell.key.endsWith("/10"))?.count).toBe(
      0,
    );
    act(() =>
      grid()
        .cells.find((cell) => cell.key.endsWith("/09"))!
        .open(),
    );
    const hour = { ...day, path: [...day.path, "09"] };
    expect(ui.push).toHaveBeenLastCalledWith(hour);
    ui.visit(hour);
    await waitFor(() =>
      expect(scene.entries?.some((entry) => entry.title === meeting.name)).toBe(
        true,
      ),
    );
    act(() =>
      scene.entries!.find((entry) => entry.title === meeting.name)!.action!(),
    );
    expect(ui.push).toHaveBeenLastCalledWith({
      type: "event",
      row: expect.objectContaining({ id: meeting.id }),
    });
    act(() => scene.hiveDepth!.select(2));
    expect(ui.push).toHaveBeenLastCalledWith({
      type: "time",
      path: ["2027", "02"],
      presentation: "calendar",
    });
    expect(request.mock.calls.some(([u]) => u.includes("/history"))).toBe(
      false,
    );
  });

  it("opens empty months and days, indicates incomplete year counts, and avoids a year of requests", async () => {
    const request = vi.fn(async () => ({
      unit: "occurrence",
      rows: [],
      cursor: "",
    }));
    const ui = harness(
      { type: "time", presentation: "calendar", path: ["2002"] },
      request,
      false,
      true,
    );
    await waitFor(() => expect(grid().cells).toHaveLength(12));
    expect(
      grid().cells.every((c) => !c.complete && c.count === undefined),
    ).toBe(true);
    expect(request.mock.calls).toHaveLength(1);
    act(() => grid().cells[1]!.open());
    const month = {
      type: "time" as const,
      path: ["2002", "02"],
      presentation: "calendar" as const,
    };
    expect(ui.push).toHaveBeenLastCalledWith(month);
    ui.visit(month);
    await waitFor(() => expect(grid().cells[0]?.complete).toBe(true));
    expect(grid().cells).toHaveLength(28);
    expect(grid().cells[0]?.count).toBe(0);
    act(() => grid().cells[0]!.open());
    expect(ui.push).toHaveBeenLastCalledWith({
      ...month,
      path: ["2002", "02", "01"],
    });
    expect(scene.hiveDepth!.stops).toHaveLength(6);
  });
  it("counts authorized work and overlapping calendar events once per slot", () => {
    const start = new Date(2027, 1, 8, 23, 30),
      end = new Date(2027, 1, 10, 0, 0);
    const linked = {
      ...event("Linked", start, end),
      workId: "work/1",
      workDate: start.toISOString(),
    };
    const unlinked = event("Meeting", start, end);
    const data = {
      work: [{ key: "08", count: 1 }],
      events: [linked, unlinked],
      workAllowed: true,
      workKnown: true,
      eventsKnown: () => true,
    };
    const grid = periodCalendar(
      { type: "time", path: ["2027", "02"] },
      data,
      vi.fn(),
    ).periodGrid!;
    expect(
      grid.cells.filter((c) => c.count).map((c) => [c.key, c.count]),
    ).toEqual([
      ["2027/02/08", 2],
      ["2027/02/09", 2],
    ]);
  });
  it("shows actual hour work while calendar permission is absent", async () => {
    const date = new Date(2027, 1, 8, 9, 30);
    const row = {
      id: "work/1",
      kind: "goal",
      name: "Review release",
      state: "active",
      status: 1,
      date: date.toISOString(),
      context: "Release",
    };
    const request = vi.fn(async (url: string) =>
      url.includes("view=cells")
        ? { unit: "goal", cells: [], cursor: "" }
        : { ...empty, rows: [row] },
    );
    const ui = harness(
      { type: "time", path: datePath(date), presentation: "calendar" },
      request,
      true,
      false,
    );
    await waitFor(() => expect(scene.entries?.[0]?.title).toBe(row.name));
    act(() => scene.entries![0]!.action!());
    expect(ui.open).toHaveBeenCalledWith(
      expect.objectContaining({ id: row.id }),
    );
    expect(request.mock.calls.some(([url]) => url.includes("/calendar"))).toBe(
      false,
    );
  });
  it("steps across December and January even when no events or work exist", () => {
    const select = vi.fn(),
      data = {
        work: [],
        events: [],
        workAllowed: false,
        workKnown: true,
        eventsKnown: () => true,
      };
    const year = periodCalendar(
      { type: "time", path: ["2040"] },
      data,
      select,
    ).periodGrid!;
    year.adjacent!.next.invoke();
    expect(select).toHaveBeenLastCalledWith(["2041"], undefined);
    const month = periodCalendar(
      { type: "time", path: ["2040", "01"] },
      data,
      select,
    ).periodGrid!;
    month.adjacent!.previous.invoke();
    expect(select).toHaveBeenLastCalledWith(["2039", "12"], undefined);
    const week = periodCalendar(
      { type: "time", path: ["2027", "12"], week: "27" },
      data,
      select,
    ).periodGrid!;
    week.adjacent!.next.invoke();
    expect(select).toHaveBeenLastCalledWith(["2028", "01"], "01");
  });
  it("keeps the presentation switch available without claiming empty work when the account lacks both permissions", async () => {
    const request = vi.fn(async () => {
      throw Error("Unexpected data read");
    });
    const place: Time = {
      type: "time",
      path: ["2027", "02"],
      presentation: "calendar",
    };
    const ui = harness(place, request, false, false);
    await waitFor(() =>
      expect(scene.subtitle).toMatch(/unavailable for this account/i),
    );
    expect(scene.entries).toEqual([]);
    act(() => scene.hiveToolbar!.setMode("hive"));
    expect(ui.push).toHaveBeenLastCalledWith({
      ...place,
      presentation: "hive",
    });
    expect(request).not.toHaveBeenCalled();
  });
  it("keeps a brief appointment agenda and browses into unmaterialized work in the same hour", async () => {
    const date = new Date(2027, 1, 8, 9);
    const work = Array.from({ length: 36 }, (_, i) => ({
      id: "work/" + i,
      kind: "goal",
      name: "Review " + i,
      state: "finished",
      status: 0,
      date: date.toISOString(),
      context: "Release",
    }));
    const api = vi.fn(async (url: string) => {
      const query = new URL(url, "https://meli.test").searchParams;
      if (query.get("view") === "cells")
        return {
          unit: "goal",
          cells: work.map((row) => ({ id: row.id, status: row.status })),
          cursor: "",
        };
      if (query.has("goal"))
        return {
          ...empty,
          rows: work.filter((row) => row.id === query.get("goal")),
        };
      return query.has("cursor")
        ? { ...empty, rows: work.slice(25) }
        : { ...empty, rows: work.slice(0, 25), cursor: "25" };
    });
    const ui = harness(
      { type: "time", path: datePath(date), presentation: "calendar" },
      api,
      true,
      false,
    );
    await waitFor(() => expect(scene.subtitle).toBe("36 work items"));
    expect(scene.entries?.length).toBeLessThanOrEqual(12);
    for (let page = 1; page <= 3; page++) {
      act(() =>
        scene.entries!.find((e) => e.title.startsWith("Next "))!.action!(),
      );
      const last = Math.min(page * 10 + 9, 35);
      await waitFor(() =>
        expect(scene.entries!.some((e) => e.title === "Review " + last)).toBe(
          true,
        ),
      );
    }
    await waitFor(() =>
      expect(scene.entries!.some((e) => e.title === "Review 35")).toBe(true),
    );
    act(() => scene.entries!.find((e) => e.title === "Review 35")!.action!());
    expect(ui.open).toHaveBeenCalledWith(
      expect.objectContaining({ id: "work/35" }),
    );
    expect(scene.entries!.length).toBeLessThanOrEqual(12);
    expect(
      api.mock.calls.filter(([url]) => url.includes("cursor=25")),
    ).toHaveLength(1);
  });
  it("carries the current Hive camera and list position through a same-period presentation change", () => {
    const place: Time = { type: "time", path: ["2027", "02"], week: "08" };
    const journey = new Journey(place);
    const pose = { angle: 0.4, elevation: 0.3, zoom: 3, panX: 2, panY: 1 };
    journey.positions[0]!.hiveCamera = pose;
    journey.positions[0]!.hiveRow = 17;
    journey.push({ ...place, presentation: "calendar" });
    journey.positions[1]!.calendarRow = 10;
    journey.push({ ...place, presentation: "hive" });
    expect(journey.positions[2]).toMatchObject({
      hiveCamera: pose,
      hiveRow: 17,
      calendarRow: 10,
    });
    expect(journey.at(1)).toEqual({ ...place, presentation: "calendar" });
  });
  it("uses a valid day even when the stored date falls outside the active week", () => {
    const now = new Date(2027, 1, 27, 10);
    expect(
      calendarBranch(
        { type: "time", path: ["2027", "02"], week: "08" },
        undefined,
        now,
      ),
    ).toEqual(["2027", "02", "08", "00"]);
  });
});

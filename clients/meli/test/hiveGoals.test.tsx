import { act, cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import type { CanvasView } from "../src/Canvas";
import { api } from "../src/data";
import { MeliFailure } from "../src/problems";
import {
  History,
  type HistoryCache,
  type HiveGoal,
} from "../src/runtime/history";
import {
  datePath,
  hiveWeek,
  hiveWeekLabel,
  type Place,
} from "../src/navigation";

let surface: CanvasView;
vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    surface = view;
    return null;
  },
}));
afterEach(cleanup);

const empty = { unit: "goal", buckets: [], rows: [], cursor: "" };
const day = ["2026", "12", "03"];
function goal(index: number): HiveGoal {
  return {
    kind: "goal",
    id: "v1:work:goal:" + index,
    name: "Goal " + index,
    date: "2026-12-03T09:00:00Z",
    context: "Work",
    state: "ready_for_review",
    status: 2,
    run: "v1:work:run:" + index,
  };
}
const cached = (): HistoryCache => ({ pages: new Map(), maps: new Map() });
const view = { key: "test", heading: "" };

describe("goal-level Hive", () => {
  it("keeps the whole Hive in place through year, month, week, day and hour", async () => {
    const rows = [
      [2026, 12, 15, 9],
      [2026, 12, 3, 15],
      [2026, 12, 3, 10],
      [2026, 12, 2, 12],
      [2026, 8, 1, 9],
      [2025, 5, 10, 8],
    ].map(([y, m, d, h], i) => ({
      ...goal(i),
      date: new Date(y!, m! - 1, d!, h!).toISOString(),
    }));
    const queryHistory = vi.fn(async (url: string) => {
      const q = new URL(url, "https://meli.test").searchParams;
      const path = q.get("path")?.split("/").filter(Boolean) ?? [];
      const filtered = rows
        .map((r) => ({ r, time: datePath(new Date(r.date)) }))
        .filter(({ time }) => path.every((p, i) => p === time[i]));
      if (q.has("goal"))
        return {
          ...empty,
          rows: filtered
            .filter(({ r }) => r.id === q.get("goal"))
            .map(({ r }) => r),
        };
      if (q.get("view") === "cells")
        return {
          unit: "goal",
          cursor: "",
          cells: filtered.map(({ r, time }) => ({
            id: r.id,
            status: r.status,
            group: time.slice(0, path.length + 1).join("/"),
          })),
        };
      if (
        path.length === 4 ||
        (path.length === 3 && q.get("byHour") !== "true") ||
        q.get("view") === "goals"
      )
        return { ...empty, rows: filtered.map(({ r }) => r) };
      const buckets = new Map<string, number>();
      for (const { time } of filtered)
        buckets.set(
          time[path.length]!,
          (buckets.get(time[path.length]!) ?? 0) + 1,
        );
      return {
        ...empty,
        buckets: [...buckets].map(([key, count]) => ({
          key,
          count,
          status: 2,
        })),
      };
    });
    const push = vi.fn(),
      open = vi.fn(),
      cache = cached();
    type Time = Extract<Place, { type: "time" }>;
    const element = (place: Time) => (
      <History
        key={JSON.stringify(place)}
        place={place}
        request={queryHistory}
        hasWorkAccess
        cache={cache}
        view={view}
        push={push}
        open={open}
      />
    );
    const home: Time = { type: "time", path: [] };
    const { rerender } = render(element(home));
    const year: Time = { type: "time", path: ["2026"] };
    const month: Time = { type: "time", path: ["2026", "12"] };
    const week: Time = { ...month, week: "01" };
    const dayPlace: Time = { type: "time", path: ["2026", "12", "03"] };
    const hours: Time = { ...dayPlace, byHour: true };
    const hour: Time = { type: "time", path: [...dayPlace.path, "15"] };
    const hierarchy: [Time, number[], Time | undefined, Time | undefined][] = [
      [home, [0, 1, 2, 3, 4, 5], year, undefined],
      [year, [0, 1, 2, 3, 4], month, home],
      [month, [0, 1, 2, 3], week, year],
      [week, [1, 2, 3], dayPlace, month],
      [dayPlace, [1, 2], undefined, week],
      [hours, [1, 2], hour, week],
      [hour, [1], undefined, dayPlace],
    ];
    for (const [place, indexes, deeper, up] of hierarchy) {
      rerender(element(place));
      await waitFor(() =>
        expect(
          surface.hiveMap?.items.filter((c) => !c.outline).map((c) => c.key),
        ).toEqual(indexes.map((i) => rows[i]!.id)),
      );
      expect(
        surface.hiveMap!.items.map((c) => [c.key, c.region, c.order]),
      ).toEqual(rows.map((r, i) => [r.id, datePath(new Date(r.date))[0], i]));
      if (place.week) {
        expect(surface.heading).toMatch(/Week of/);
        expect(surface.entries).toHaveLength(2);
        expect(surface.subtitle).toBe("2026 · 3 work cells · Daily combs");
        await act(async () =>
          surface
            .actions!.find((a) => a.label === "Review flagged work")!
            .invoke(),
        );
        expect(open).toHaveBeenLastCalledWith(
          expect.objectContaining({ id: rows[1]!.id }),
        );
        const reads = queryHistory.mock.calls.filter(([url]) =>
          url.includes("goal="),
        );
        expect(reads).toHaveLength(1);
        expect(
          new URL(reads[0]![0], "https://meli.test").searchParams.get("path"),
        ).toBe("2026/12");
      }
      if (place === month) {
        expect(surface.subtitle).toBe("4 work cells · Weekly combs");
        expect(surface.entries).toHaveLength(2);
      }
      const outline = surface.hiveMap!.items.find((c) => c.outline);
      if (outline) {
        push.mockClear();
        open.mockClear();
        await act(async () => surface.hiveMap!.open(outline.key));
        expect(push).not.toHaveBeenCalled();
        expect(open).not.toHaveBeenCalled();
      }
      if (deeper) {
        await act(async () => surface.hiveMap!.open(rows[1]!.id));
        expect(push).toHaveBeenLastCalledWith(deeper);
        await act(async () =>
          surface.entries!.find(
            (e) => e.key === surface.hiveMap!.items[1]!.group,
          )!.action!(),
        );
        expect(push).toHaveBeenLastCalledWith(deeper);
      } else {
        await act(async () => surface.hiveMap!.open(rows[1]!.id));
        expect(open).toHaveBeenLastCalledWith(
          expect.objectContaining({ id: rows[1]!.id }),
        );
      }
      expect(surface.back).toBeUndefined();
      expect(surface.trail).toBeUndefined();
      if (up) {
        surface.hiveDepth!.select(surface.hiveDepth!.active - 1);
        expect(push).toHaveBeenLastCalledWith(up);
      }
    }
    const rootMaps = queryHistory.mock.calls.filter(([url]) => {
      const p = new URL(url, "https://meli.test").searchParams;
      return !p.get("path") && p.get("view") === "cells";
    });
    expect(rootMaps).toHaveLength(1);
  });

  it("resolves a sole branch without visiting intermediate views and lets the rail revisit every level", async () => {
    const work = goal(1);
    const parts = datePath(new Date(work.date));
    const cache = cached(),
      push = vi.fn(),
      open = vi.fn();
    let deliverHour!: (body: unknown) => void;
    const pendingHour = new Promise((resolve) => {
      deliverHour = resolve;
    });
    const request = vi.fn(async (url: string) => {
      const q = new URL(url, "https://meli.test").searchParams;
      const path = (q.get("path") || "").split("/").filter(Boolean);
      if (q.get("view") === "cells")
        return {
          unit: "goal",
          cells: [
            {
              id: work.id,
              status: 2,
              group: parts.slice(0, path.length + 1).join("/"),
            },
          ],
          cursor: "",
        };
      if (path.length === 4) return pendingHour;
      if (path.length === 3 && q.get("byHour") !== "true")
        return { ...empty, rows: [work] };
      return {
        ...empty,
        buckets: [{ key: parts[path.length], count: 1, status: 2 }],
      };
    });
    const element = (path: string[]) => (
      <History
        place={{ type: "time", path }}
        view={view}
        hasWorkAccess
        cache={cache}
        request={request}
        push={push}
        open={open}
      />
    );
    const { rerender } = render(element([]));
    await waitFor(() =>
      expect(surface.hiveDepth?.stops.map((s) => s.label)).toEqual([
        "Hive",
        "Year",
        "Month",
        "Week",
        "Day",
        "Hour",
      ]),
    );
    expect(push).not.toHaveBeenCalled();
    await act(async () => surface.hiveMap!.open(work.id));
    expect(push.mock.calls).toEqual([[{ type: "time", path: parts }]]);
    expect(open).not.toHaveBeenCalled();
    rerender(element(parts));
    expect(
      surface.hiveMap?.items.map((cell) => [cell.key, !!cell.outline]),
    ).toEqual([[work.id, false]]);
    await act(async () => surface.hiveMap!.open(work.id));
    expect(open).not.toHaveBeenCalled();
    expect(
      request.mock.calls.some(([u]) =>
        new URL(u, "https://meli.test").searchParams.has("goal"),
      ),
    ).toBe(false);
    await act(async () => deliverHour({ ...empty, rows: [work] }));
    await waitFor(() => expect(surface.entries?.[0]?.title).toBe(work.name));
    expect(surface.hiveDepth?.stops[5]?.value).toContain(parts[0]);
    expect(surface.subtitle).toContain(parts[0]);
    surface.hiveDepth!.select(0);
    expect(push).toHaveBeenLastCalledWith({ type: "time", path: [] });
    rerender(element([]));
    expect(surface.hiveDepth?.stops).toHaveLength(6);
    surface.hiveDepth!.select(3);
    expect(push).toHaveBeenLastCalledWith({
      type: "time",
      path: parts.slice(0, 2),
      week: hiveWeek(parts[0]!, parts[1]!, parts[2]!),
    });
    const bucketReads = request.mock.calls
      .map(([u]) => new URL(u, "https://meli.test").searchParams)
      .filter(
        (q) => q.get("path") === parts.slice(0, 2).join("/") && !q.get("view"),
      );
    expect(bucketReads).toHaveLength(1);
  });

  it("keeps the last clicked year when an earlier branch finishes later", async () => {
    const cache = cached(),
      push = vi.fn();
    let finish!: (v: unknown) => void;
    const slow = new Promise((resolve) => {
      finish = resolve;
    });
    const pair = (keys: string[]) => ({
      ...empty,
      buckets: keys.map((key) => ({ key, count: 1, status: 2 })),
    });
    const request = vi.fn(async (url: string) => {
      const q = new URL(url, "https://meli.test").searchParams;
      if (q.get("view") === "cells")
        return {
          unit: "goal",
          cursor: "",
          cells: ["2025", "2026"].map((group, i) => ({
            group,
            id: goal(i).id,
            status: 2,
          })),
        };
      if (q.get("path") === "2025") return slow;
      if (q.get("path") === "2026") return pair(["01", "02"]);
      return {
        ...empty,
        buckets: [
          { key: "2025", count: 3, status: 2 },
          { key: "2026", count: 2, status: 2 },
        ],
      };
    });
    render(
      <History
        hasWorkAccess
        cache={cache}
        place={{ type: "time", path: [] }}
        request={request}
        view={view}
        push={push}
        open={vi.fn()}
      />,
    );
    await waitFor(() => expect(surface.hiveMap!.items).toHaveLength(2));
    await act(async () => {
      surface.hiveMap!.open(goal(0).id);
      await surface.hiveMap!.open(goal(1).id);
      finish(pair(["02", "03"]));
    });
    expect(push.mock.calls).toEqual([[{ type: "time", path: ["2026"] }]]);
  });

  it("retains the signed-in Hive while a new period loads, then reconciles newly discovered work", async () => {
    const saved = goal(10),
      created = goal(11);
    const cache = cached();
    cache.maps.set("overview", [
      { key: saved.id, status: 2, hiveKind: "cell", group: "2026" },
    ]);
    cache.overviewUpdated = Date.now();
    let deliverDay!: (v: unknown) => void, deliverMap!: (v: unknown) => void;
    const pendingDay = new Promise<unknown>((resolve) => {
      deliverDay = resolve;
    });
    const pendingMap = new Promise<unknown>((resolve) => {
      deliverMap = resolve;
    });
    const request = vi.fn(async (url: string) =>
      url.includes("view=cells") ? pendingMap : pendingDay,
    );
    const props = {
      hasWorkAccess: true,
      place: { type: "time" as const, path: day },
      view,
      request,
      cache,
      push: vi.fn(),
      open: vi.fn(),
    };
    const { rerender } = render(<History {...props} />);
    expect(surface.hiveMap!.items).toEqual([
      expect.objectContaining({ key: saved.id, outline: true }),
    ]);
    await act(async () => deliverDay({ ...empty, rows: [created, saved] }));
    expect(surface.hiveMap!.items.map((c) => c.key)).toContain(created.id);
    expect(
      request.mock.calls.filter(([url]) => url.includes("view=cells")),
    ).toHaveLength(1);
    await act(async () =>
      deliverMap({
        unit: "goal",
        cursor: "",
        cells: [created, saved].map((r) => ({
          id: r.id,
          group: "2026",
          status: r.status,
        })),
      }),
    );
    expect(surface.hiveMap!.items.map((c) => c.key)).toEqual([
      created.id,
      saved.id,
    ]);
    expect(surface.hiveMap!.items.some((c) => c.outline)).toBe(false);
    rerender(<History {...props} hasWorkAccess={false} />);
    expect(surface.hiveMap!.items).toEqual([]);
  });

  it("clips Monday-start weeks to each calendar month and year", () => {
    expect(hiveWeek("2027", "01", "01")).toBe("01");
    expect(hiveWeek("2027", "01", "03")).toBe("01");
    expect(hiveWeek("2027", "01", "04")).toBe("04");
    expect(hiveWeek("2027", "01", "31")).toBe("25");
    expect(hiveWeek("2027", "02", "01")).toBe("01");
    expect(hiveWeek("2028", "02", "29")).toBe("28");
    expect(hiveWeekLabel("2028", "02", "28")).toContain("29");
  });

  it("starts with an empty Hive before the first goal", async () => {
    const push = vi.fn(),
      startGoal = vi.fn();
    render(
      <History
        hasWorkAccess
        place={{ type: "time", path: [] }}
        view={view}
        request={async () => empty}
        cache={cached()}
        push={push}
        open={vi.fn()}
        startGoal={startGoal}
      />,
    );
    await waitFor(() => expect(surface.subtitle).toBe("No work cells yet."));
    expect(surface.entries).toEqual([]);
    expect(surface.actions!.find((a) => a.label === "Start work")?.invoke).toBe(
      startGoal,
    );
    expect(startGoal).not.toHaveBeenCalled();
    surface.emptyHive!.start!();
    expect(startGoal).toHaveBeenCalledOnce();
  });

  it("waits for both sources and replaces the empty illustration when work arrives", async () => {
    const calendar = { unit: "occurrence", rows: [], cursor: "" };
    let releaseCalendar!: (value: typeof calendar) => void;
    const pendingCalendar = new Promise<typeof calendar>((resolve) => {
      releaseCalendar = resolve;
    });
    const request = vi.fn(async (path: string) =>
      path.startsWith("/meli/calendar") ? pendingCalendar : empty,
    );
    const cache = cached();
    render(
      <History
        hasWorkAccess
        calendarAllowed
        place={{ type: "time", path: [] }}
        view={view}
        request={request}
        cache={cache}
        push={vi.fn()}
        open={vi.fn()}
      />,
    );
    await waitFor(() => expect(cache.pages.size).toBe(1));
    expect(surface.emptyHive).toBeUndefined();
    expect(surface.subtitle).toBe("Reading work…");
    await act(async () => releaseCalendar(calendar));
    expect(surface.emptyHive).toBeDefined();
    expect(surface.emptyHive!.start).toBeUndefined();
    request.mockImplementation(async (path) =>
      path.startsWith("/meli/calendar")
        ? calendar
        : { ...empty, buckets: [{ key: "2026", count: 1, status: 1 }] },
    );
    act(() => window.dispatchEvent(new Event("focus")));
    await waitFor(() => expect(surface.entries?.[0]?.hiveKind).toBe("comb"));
    expect(surface.emptyHive).toBeUndefined();
  });

  it.each([
    {
      name: "history fails",
      path: [],
      calendarAllowed: false,
      historyOkay: false,
      calendarOkay: true,
      allCells: false,
    },
    {
      name: "calendar fails",
      path: [],
      calendarAllowed: true,
      historyOkay: true,
      calendarOkay: false,
      allCells: false,
    },
    {
      name: "a day is empty",
      path: day,
      calendarAllowed: false,
      historyOkay: true,
      calendarOkay: true,
      allCells: false,
    },
    {
      name: "the all-cells view is empty",
      path: [],
      calendarAllowed: false,
      historyOkay: true,
      calendarOkay: true,
      allCells: true,
    },
  ])(
    "omits the first-session illustration when $name",
    async ({ path, calendarAllowed, historyOkay, calendarOkay, allCells }) => {
      const request = vi.fn(async (url: string) => {
        if (url.startsWith("/meli/calendar") && calendarOkay)
          return { unit: "occurrence", rows: [], cursor: "" };
        if (url.startsWith("/meli/history") && historyOkay) return empty;
        throw new Error("Unavailable");
      });
      render(
        <History
          hasWorkAccess
          calendarAllowed={calendarAllowed}
          place={{ type: "time", path, allCells }}
          view={view}
          request={request}
          cache={cached()}
          push={vi.fn()}
          open={vi.fn()}
          startGoal={vi.fn()}
        />,
      );
      await waitFor(() => expect(surface.subtitle).not.toBe("Reading work…"));
      expect(surface.emptyHive).toBeUndefined();
      if (!historyOkay || !calendarOkay)
        expect(surface.subtitle).toBe("Work history unavailable");
    },
  );

  it.each([true, false])(
    "handles calendar-only access (%s) without inventing access to work",
    async (calendarAllowed) => {
      const request = vi.fn(async () => ({
        unit: "occurrence",
        rows: [],
        cursor: "",
      }));
      render(
        <History
          hasWorkAccess={false}
          calendarAllowed={calendarAllowed}
          place={{ type: "time", path: [] }}
          view={view}
          request={request}
          cache={cached()}
          push={vi.fn()}
          open={vi.fn()}
        />,
      );
      if (calendarAllowed) {
        await waitFor(() => expect(surface.emptyHive).toBeDefined());
        expect(surface.emptyHive!.start).toBeUndefined();
      } else {
        expect(surface.emptyHive).toBeUndefined();
        expect(surface.subtitle).toBe(
          "Work history is unavailable for this account.",
        );
      }
      expect(surface.actions?.some((a) => a.label === "Start work")).toBe(
        false,
      );
      expect(request.mock.calls).toHaveLength(calendarAllowed ? 1 : 0);
    },
  );

  it("maps every durable goal in a large Hive and opens a goal beyond the summary page", async () => {
    const total = 12037,
      count = 512;
    const compact = Array.from({ length: total }, (_, i) => ({
      id: goal(i).id,
      group: "2026",
      status: 2,
    }));
    const open = vi.fn(),
      push = vi.fn();
    let failLastRow = true;
    const request = vi.fn(async (path: string) => {
      const query = new URL(path, "https://meli.test").searchParams;
      if (query.has("goal")) {
        if (failLastRow) {
          failLastRow = false;
          throw Error("unavailable");
        }
        return { ...empty, rows: [goal(total - 1)] };
      }
      if (query.get("view") === "cells") {
        const start = Number(query.get("cursor"));
        return {
          unit: "goal",
          cells: compact.slice(start, start + count),
          cursor: start + count < total ? String(start + count) : "",
        };
      }
      expect(query.get("view")).toBe("goals");
      return {
        ...empty,
        rows: Array.from({ length: 25 }, (_, i) => goal(i)),
        cursor: "row25",
      };
    });
    const place: Extract<Place, { type: "time" }> = {
      type: "time",
      path: [],
      allCells: true,
    };
    render(
      <History
        hasWorkAccess
        place={place}
        view={view}
        request={request}
        cache={cached()}
        push={push}
        open={open}
      />,
    );
    await waitFor(() => expect(surface.hiveMap!.items).toHaveLength(total));
    expect(surface.entries).toHaveLength(25);
    expect(surface.hiveMap!.items.at(-1)).toEqual({
      key: goal(total - 1).id,
      region: "2026",
      order: total - 1,
      status: 2,
      hiveKind: "cell",
    });
    expect(surface.hiveList!.count).toBe(total);
    expect(surface.hiveList!.entry(0)?.title).toBe(goal(0).name);
    expect(surface.hiveList!.entry(total - 1)).toBeUndefined();
    const reveal = surface.hiveList!.reveal;
    await act(async () => {
      await expect(
        reveal(total - 1, total, new AbortController().signal),
      ).rejects.toThrow("unavailable");
    });
    expect(surface.message).toBeInstanceOf(Error);
    expect(surface.hiveList!.reveal).toBe(reveal);
    await act(async () =>
      reveal(total - 1, total, new AbortController().signal),
    );
    expect(surface.message).not.toBeInstanceOf(Error);
    expect(surface.hiveList!.entry(total - 1)?.title).toBe(
      goal(total - 1).name,
    );
    expect(surface.entries).toHaveLength(25);
    expect(surface.actions?.some((a) => a.label === "Load more work")).toBe(
      false,
    );
    await act(async () => surface.hiveMap!.open(goal(total - 1).id));
    expect(open).toHaveBeenCalledWith(
      expect.objectContaining({
        id: goal(total - 1).id,
        run: goal(total - 1).run,
      }),
    );
    expect(
      request.mock.calls.filter(([path]) =>
        new URL(path, "https://meli.test").searchParams.has("goal"),
      ),
    ).toHaveLength(2);
    expect(surface.subtitle).toBe(total.toLocaleString() + " work cells");
    expect(surface.actions!.map((a) => a.label)).not.toContain(
      "Calendar combs",
    );
    await act(async () =>
      surface.actions!.find((a) => a.label === "Review flagged work")!.invoke(),
    );
    expect(open).toHaveBeenLastCalledWith(goal(0));
  });

  it.each(["page", "map"])(
    "keeps verified Hive content on a background %s outage, retries, and clears it on access loss",
    async (failureTarget) => {
      let status = 200;
      let latest = goal(1);
      const other = goal(2);
      const fetchMock = vi
        .spyOn(globalThis, "fetch")
        .mockImplementation(async (input) => {
          const query = new URL(String(input), "https://meli.test")
            .searchParams;
          const target = query.get("view") === "cells" ? "map" : "page";
          if (target === failureTarget && status !== 200) {
            return Response.json({ error_id: "ERR-abcdef" }, { status });
          }
          return Response.json(
            target === "map"
              ? {
                  unit: "goal",
                  cells: [latest, other].map((row) => ({
                    id: row.id,
                    status: row.status,
                    group: "2026",
                  })),
                  cursor: "",
                }
              : { ...empty, rows: [latest], cursor: "next-summary" },
          );
        });
      onTestFinished(() => fetchMock.mockRestore());
      const request = api({
        bearer: async () => "test",
        refresh: async () => "test",
      });
      render(
        <History
          hasWorkAccess
          place={{ type: "time", path: [], allCells: true }}
          view={view}
          request={request}
          cache={cached()}
          push={vi.fn()}
          open={vi.fn()}
        />,
      );
      await waitFor(() => expect(surface.hiveMap?.items).toHaveLength(2));
      expect(surface.entries?.[0]?.title).toBe(latest.name);
      const initialCells = surface.hiveMap!.items.map((cell) => cell.key);
      status = 503;
      act(() => window.dispatchEvent(new Event("focus")));
      await waitFor(() => expect(surface.message).toBeInstanceOf(MeliFailure));
      expect(surface.hiveMap!.items.map((cell) => cell.key)).toEqual(
        initialCells,
      );
      expect(surface.entries?.[0]?.title).toBe(latest.name);
      expect(surface.hiveList?.count).toBe(2);
      const retry = surface.menu?.find((action) => action.label === "Retry");
      expect(retry).toBeDefined();

      latest = {
        ...latest,
        name: "Updated work",
        state: "accepted",
        status: 0,
      };
      status = 200;
      act(() => retry!.invoke());
      await waitFor(() => expect(surface.hiveMap?.items[0]?.status).toBe(0));
      expect(surface.entries?.[0]?.title).toBe(latest.name);
      expect(surface.message).not.toBeInstanceOf(MeliFailure);

      status = 403;
      act(() => window.dispatchEvent(new Event("focus")));
      await waitFor(() => expect(surface.message).toBeInstanceOf(MeliFailure));
      expect(surface.hiveMap?.items).toEqual([]);
      expect(surface.entries).toEqual([]);
      expect(surface.hiveList?.count ?? 0).toBe(0);
    },
  );

  it("uses a current goal's latest state and run when the Hive regains focus", async () => {
    let row = goal(1);
    const open = vi.fn(),
      request = vi.fn(async (url: string) =>
        url.includes("view=cells")
          ? {
              unit: "goal",
              cursor: "",
              cells: [{ id: row.id, status: row.status, group: "2026" }],
            }
          : { ...empty, rows: [row] },
      );
    render(
      <History
        hasWorkAccess
        place={{ type: "time", path: day }}
        view={view}
        request={request}
        cache={cached()}
        push={vi.fn()}
        open={open}
      />,
    );
    await waitFor(() => expect(surface.hiveMap?.items[0]?.status).toBe(2));
    row = { ...row, state: "accepted", status: 0, run: "v1:work:run:later" };
    act(() => {
      window.dispatchEvent(new Event("focus"));
    });
    await waitFor(() => expect(surface.hiveMap?.items[0]?.status).toBe(0));
    expect(surface.hiveMap!.items).toHaveLength(1);
    surface.hiveMap!.open(row.id);
    expect(open).toHaveBeenCalledWith(
      expect.objectContaining({ id: row.id, run: row.run, state: "accepted" }),
    );
  });
});

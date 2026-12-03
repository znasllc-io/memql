import { act, cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { CanvasView } from "../src/Canvas";
import {
  History,
  type HistoryCache,
  type HiveGoal,
} from "../src/runtime/history";
import { layoutHive } from "../src/hiveGeometry.js";
import { type Place } from "../src/navigation";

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
  it("draws one calendar comb per period and starts with an empty Hive before the first goal", async () => {
    const push = vi.fn(),
      startGoal = vi.fn();
    const request = vi.fn(async () => ({
      ...empty,
      buckets: [{ key: "2026", count: 12001, status: 2 }],
    }));
    const { unmount } = render(
      <History
        hasWorkAccess
        place={{ type: "time", path: [] }}
        view={view}
        request={request}
        cache={cached()}
        push={push}
        open={vi.fn()}
        startGoal={startGoal}
      />,
    );
    await waitFor(() => expect(surface.entries).toHaveLength(1));
    expect(surface.emptyHive).toBeUndefined();
    const period = surface.entries![0]!;
    expect(period.detail).toContain((12001).toLocaleString() + " work cells");
    expect(period.hiveKind).toBe("comb");
    expect(
      layoutHive([{ key: period.key!, hiveKind: "comb", status: 2 }]).cells,
    ).toHaveLength(1);
    expect(
      surface.actions!.find((a) => a.label === "Show all cells"),
    ).toBeDefined();
    period.action!();
    expect(push).toHaveBeenCalledWith({ type: "time", path: ["2026"] });
    unmount();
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
      status: 2,
    }));
    const open = vi.fn(),
      push = vi.fn();
    const request = vi.fn(async (path: string) => {
      const query = new URL(path, "https://meli.test").searchParams;
      if (query.has("goal")) return { ...empty, rows: [goal(total - 1)] };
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
      status: 2,
      hiveKind: "cell",
    });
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
    ).toHaveLength(1);
    expect(surface.subtitle).toBe(total.toLocaleString() + " work cells");
    surface.actions!.find((a) => a.label === "Calendar combs")!.invoke();
    expect(push).toHaveBeenCalledWith({ ...place, allCells: false });
  });

  it("uses a current goal's latest state and run when the Hive regains focus", async () => {
    let row = goal(1);
    const open = vi.fn(),
      request = vi.fn(async () => ({ ...empty, rows: [row] }));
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

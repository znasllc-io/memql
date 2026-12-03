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
        place={{ type: "time", path: [] }}
        view={view}
        request={async () => empty}
        cache={cached()}
        push={push}
        open={vi.fn()}
        startGoal={startGoal}
      />,
    );
    await waitFor(() => expect(surface.subtitle).toContain("first work cell"));
    expect(surface.entries).toEqual([]);
    surface.actions!.find((a) => a.label === "Start work")!.invoke();
    expect(startGoal).toHaveBeenCalledOnce();
  });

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

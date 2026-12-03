import { expect, it, vi } from "vitest";
import { hiveRows } from "../src/runtime/hiveRows";
import type { HiveGoal } from "../src/runtime/history";

function goal(i: number): HiveGoal {
  return {
    id: "goal-" + i,
    name: "Work " + i,
    kind: "goal",
    date: "2026-12-03T15:00:00Z",
    state: "done",
    status: 0,
  };
}
const first = Array.from({ length: 25 }, (_, i) => goal(i));
const index = Array.from({ length: 1500 }, (_, i) => ({ key: goal(i).id }));

it("uses the next cursor for nearby work and a bounded number of direct reads for distant rows", async () => {
  let running = 0,
    peak = 0;
  const read = vi.fn(
    async (selection: { cursor: string } | { goal: string }) => {
      if ("cursor" in selection)
        return { rows: first.map((_, i) => goal(25 + i)), cursor: "50" };
      peak = Math.max(peak, ++running);
      await Promise.resolve();
      running--;
      return { rows: [goal(+selection.goal.slice(5))], cursor: "" };
    },
  );
  const rows = hiveRows({ rows: first, cursor: "25" }, read);
  const signal = new AbortController().signal;
  await rows.reveal(index, 22, 32, signal);
  await rows.reveal(index, 26, 34, signal);
  expect(read).toHaveBeenCalledTimes(1);
  expect(read.mock.calls[0]![0]).toEqual({ cursor: "25" });
  await rows.reveal(index, 885, 896, signal);
  expect(peak).toBe(3);
  expect(read).toHaveBeenCalledTimes(12);
  expect(rows.get("goal-895")).toEqual(goal(895));
  expect(rows.get("goal-600")).toBeUndefined();
});

it("retains successful rows on a partial failure, retries only missing rows, and ignores cancelled responses", async () => {
  let failed = false;
  const read = vi.fn(
    async (selection: { cursor: string } | { goal: string }) => {
      if (!("goal" in selection)) throw Error("unexpected cursor");
      await Promise.resolve();
      if (!failed && selection.goal === "goal-782") {
        failed = true;
        throw Error("temporary read failure");
      }
      return { rows: [goal(+selection.goal.slice(5))], cursor: "" };
    },
  );
  const rows = hiveRows({ rows: first, cursor: "25" }, read);
  const signal = new AbortController().signal;
  await expect(rows.reveal(index, 780, 784, signal)).rejects.toThrow(
    "temporary read failure",
  );
  expect(rows.get("goal-782")).toBeUndefined();
  expect(rows.get("goal-781")).toEqual(goal(781));
  read.mockClear();
  await rows.reveal(index, 780, 784, signal);
  expect(read).toHaveBeenCalledTimes(1);
  const c = new AbortController();
  const pending = rows.reveal(index, 900, 910, c.signal);
  c.abort();
  await expect(pending).rejects.toMatchObject({ name: "AbortError" });
  expect(rows.get("goal-900")).toBeUndefined();
});

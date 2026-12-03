import type { HiveGoal } from "./history";

interface RowsPage {
  rows: HiveGoal[];
  cursor: string;
}

type Selection = { cursor: string } | { goal: string };

// The compact index already contains every visible work ID in order. Keep the
// first summary page and a bounded working set for the portion being explored.
export function hiveRows(
  initial: RowsPage,
  read: (selection: Selection, signal: AbortSignal) => Promise<RowsPage>,
) {
  const first = new Map(initial.rows.map((row) => [row.id, row]));
  const recent = new Map<string, HiveGoal>();
  let cursor = initial.cursor,
    nextOffset = initial.rows.length,
    version = 0;
  const get = (id: string) => first.get(id) ?? recent.get(id);
  function store(row: HiveGoal, limit: number) {
    recent.delete(row.id);
    recent.set(row.id, row);
    if (recent.size > limit) recent.delete(recent.keys().next().value!);
    version++;
  }
  async function byId(id: string, signal: AbortSignal) {
    const page = await read({ goal: id }, signal);
    signal.throwIfAborted();
    if (page.rows.length !== 1 || page.rows[0]!.id !== id)
      throw Error("This work cell is no longer available.");
    return page.rows[0]!;
  }
  async function reveal(
    cells: readonly { key: string }[],
    start: number,
    end: number,
    signal: AbortSignal,
  ) {
    signal.throwIfAborted();
    const from = Math.max(0, Math.floor(start));
    const visible = cells.slice(from, Math.max(from, Math.ceil(end)));
    const missing = visible.findIndex((cell) => !get(cell.key));
    if (missing < 0) return;
    const limit = Math.max(100, visible.length + initial.rows.length);
    // Keep visible cached summaries at the recent end while filling holes
    // in this window, even when visiting the oldest part of the cache.
    for (const cell of visible) {
      const row = recent.get(cell.key);
      if (row) {
        recent.delete(cell.key);
        recent.set(cell.key, row);
      }
    }
    // A nearby scroll can take the cheaper sequential summary page. A far
    // jump goes directly to the IDs at the thumb's destination.
    const firstMissing = from + missing;
    if (
      cursor &&
      firstMissing >= nextOffset &&
      firstMissing < nextOffset + initial.rows.length
    ) {
      const token = cursor;
      const page = await read({ cursor: token }, signal);
      signal.throwIfAborted();
      if (page.cursor && (!page.rows.length || page.cursor === token))
        throw Error("Work history returned an invalid continuation.");
      for (const row of page.rows) store(row, limit);
      if (cursor === token) {
        cursor = page.cursor;
        nextOffset += page.rows.length;
      }
    }
    const ids = visible
      .filter((cell) => !get(cell.key))
      .map((cell) => cell.key);
    let index = 0;
    async function worker() {
      while (index < ids.length) {
        signal.throwIfAborted();
        const row = await byId(ids[index++]!, signal);
        store(row, limit);
      }
    }
    const results = await Promise.allSettled(
      Array.from({ length: Math.min(3, ids.length) }, worker),
    );
    for (const result of results)
      if (result.status === "rejected") throw result.reason;
  }
  return {
    get,
    byId,
    reveal,
    get version() {
      return version;
    },
  };
}

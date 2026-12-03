import { useEffect, useRef, useState } from "react";
import { Canvas, type CanvasView, type Entry } from "../Canvas";
import { record } from "../scene";
import {
  showsSessions,
  statusOf,
  timeLabel,
  today,
  workDetail,
  type Place,
  type Work,
} from "../navigation";
import type { Request } from "../data";
export interface Activity extends Work {
  kind: "ask" | "goal" | "run" | "pipeline" | "worker" | "platform";
}
interface Bucket {
  key: string;
  count: number;
  status: number;
}
interface Page {
  buckets: Bucket[];
  rows: Activity[];
  cursor: string;
}
const empty: Page = { buckets: [], rows: [], cursor: "" };
export function readHistory(v: unknown): Page {
  if (
    !record(v) ||
    !Array.isArray(v.buckets) ||
    !Array.isArray(v.rows) ||
    typeof v.cursor !== "string"
  )
    throw Error("The cluster returned an invalid history page.");
  const buckets = v.buckets.map((b) => {
    if (
      !record(b) ||
      typeof b.key !== "string" ||
      typeof b.count !== "number" ||
      !Number.isSafeInteger(b.count) ||
      b.count < 0 ||
      typeof b.status !== "number" ||
      ![-1, 0, 1, 2].includes(b.status)
    )
      throw Error("The cluster returned an invalid interval.");
    return { key: b.key, count: b.count, status: b.status };
  });
  const rows = v.rows.map((row) => {
    if (
      !record(row) ||
      typeof row.id !== "string" ||
      !row.id ||
      !["ask", "goal", "run", "pipeline", "worker", "platform"].includes(
        String(row.kind),
      ) ||
      typeof row.date !== "string" ||
      Number.isNaN(Date.parse(row.date)) ||
      typeof row.name !== "string" ||
      typeof row.context !== "string" ||
      typeof row.state !== "string"
    )
      throw Error("The cluster returned an invalid activity record.");
    return {
      id: row.id,
      name: row.name,
      date: row.date,
      context: row.context,
      state: row.state,
      status: row.state ? statusOf(row.state) : -1,
      kind: row.kind as Activity["kind"],
      run: typeof row.run === "string" ? row.run : undefined,
      session: typeof row.session === "string" ? row.session : undefined,
    };
  });
  return { buckets, rows, cursor: v.cursor };
}
export type HistoryCache = Map<string, Page>;
export function History({
  place,
  view,
  request,
  push,
  open,
  cache,
}: {
  place: Extract<Place, { type: "time" }>;
  view: CanvasView;
  request: Request;
  push: (p: Place) => void;
  open: (a: Activity) => void;
  cache: HistoryCache;
}) {
  const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC",
    key = place.path.join("/"),
    byHour = !!place.byHour;
  const cacheKey = JSON.stringify([tz, key, byHour]);
  const [page, set] = useState<Page>(() => cache.get(cacheKey) ?? empty),
    [error, fail] = useState(""),
    [busy, lock] = useState(false);
  const ctrl = useRef<AbortController | null>(null);
  const load = async (cursor = "") => {
    if (ctrl.current) return;
    const c = new AbortController();
    ctrl.current = c;
    lock(true);
    fail("");
    try {
      const q = new URLSearchParams({ tz, path: key, byHour: String(byHour) });
      if (cursor) q.set("cursor", cursor);
      const next = readHistory(
        await request("/meli/history?" + q, "GET", undefined, c.signal),
      );
      if (c.signal.aborted) return;
      if (cursor === next.cursor && cursor)
        throw Error("History returned a repeated page.");
      const prior = cache.get(cacheKey) ?? empty;
      const merged = cursor
        ? {
            ...next,
            rows: [
              ...new Map(
                [...prior.rows, ...next.rows].map((r) => [r.id, r]),
              ).values(),
            ],
          }
        : next;
      cache.set(cacheKey, merged);
      if (cache.size > 48) cache.delete(cache.keys().next().value!);
      set(merged);
    } catch (e) {
      if (!c.signal.aborted) fail(e instanceof Error ? e.message : String(e));
    } finally {
      if (ctrl.current === c) {
        ctrl.current = null;
        lock(false);
      }
    }
  };
  useEffect(() => {
    const saved = cache.get(cacheKey);
    if (saved) set(saved);
    if (!saved || (!saved.cursor && saved.rows.length <= 25)) void load();
    return () => {
      ctrl.current?.abort();
      ctrl.current = null;
    };
  }, [key, byHour, request]);
  const leaves = showsSessions(place.path, byHour),
    total = leaves
      ? page.rows.length
      : page.buckets.reduce((n, b) => n + b.count, 0);
  const entries: Entry[] = leaves
    ? page.rows.map((row) => ({
        key: row.id,
        title: row.name,
        detail: workDetail(row),
        weight: 1,
        status: row.status,
        members: [{ id: row.id, status: row.status }],
        action: () => open(row),
      }))
    : page.buckets.map((bucket) => {
        const path = [...place.path, bucket.key];
        return {
          key: path.join("/"),
          title: timeLabel(path, false),
          detail:
            bucket.count +
            " " +
            (bucket.count === 1 ? "activity" : "activities") +
            (bucket.status === 2 ? " · Needs attention" : ""),
          status: bucket.status,
          // Aggregate cells represent intervals. Retain the exact count in the row while bounding rendering cost independently of archive size.
          weight: Math.max(
            1,
            Math.round((200 * bucket.count) / Math.max(total, 200)),
          ),
          action: () => push({ type: "time", path }),
        };
      });
  return (
    <Canvas
      view={{
        ...view,
        key: "history/" + key + (byHour ? "/hours" : "/work"),
        hive: true,
        heading: timeLabel(place.path),
        trail: [
          "Account",
          ...place.path.map((_, i) =>
            timeLabel(place.path.slice(0, i + 1), false),
          ),
        ].join("   ›   "),
        subtitle: error
          ? "History unavailable"
          : busy && !total
            ? "Reading activity…"
            : total
              ? total +
                (page.cursor ? "+" : "") +
                (total === 1 ? " activity" : " activities")
              : "No activity in this interval",
        entries,
        actions: [
          ...(place.path.length === 3
            ? [
                {
                  label: byHour ? "Day sessions" : "By hour",
                  invoke: () => push({ ...place, byHour: !byHour }),
                },
              ]
            : []),
          ...(key !== today().join("/")
            ? [
                {
                  label: "Today",
                  invoke: () => push({ type: "time", path: today() }),
                },
              ]
            : []),
          ...(place.path.length
            ? [
                {
                  label: "All work",
                  invoke: () => push({ type: "time", path: [] }),
                },
              ]
            : []),
          { label: "Apps", invoke: () => push({ type: "apps" }) },
          ...(page.cursor
            ? [
                {
                  label: "Load older activity",
                  disabled: busy,
                  invoke: () => void load(page.cursor),
                },
              ]
            : []),
          ...(error ? [{ label: "Retry", invoke: () => void load() }] : []),
        ],
        message: error || view.message,
      }}
    />
  );
}

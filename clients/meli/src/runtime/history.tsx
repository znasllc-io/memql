import { problem, type MeliMessage } from "../problems";
import { useEffect, useMemo, useRef, useState } from "react";
import { useCalendar, dayKey, eventTime } from "../calendar";
import { datePath } from "../navigation";
import { Canvas, type CanvasView, type Entry } from "../Canvas";
import { record } from "../scene";
import type { Terrain } from "../graphics.js";
import {
  showsWorkCells,
  timeLabel,
  today,
  workDetail,
  type Place,
  type Work,
} from "../navigation";
import type { Request } from "../data";
export interface HiveGoal extends Work {
  kind: "goal";
}
interface Bucket {
  key: string;
  count: number;
  status: number;
}
interface Page {
  buckets: Bucket[];
  rows: HiveGoal[];
  cursor: string;
}
const empty: Page = { buckets: [], rows: [], cursor: "" };
export function readHistory(v: unknown): Page {
  if (
    !record(v) ||
    v.unit !== "goal" ||
    !Array.isArray(v.buckets) ||
    !Array.isArray(v.rows) ||
    typeof v.cursor !== "string"
  )
    throw Error("The cluster returned an invalid work history page.");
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
      row.kind !== "goal" ||
      typeof row.status !== "number" ||
      ![-1, 0, 1, 2].includes(row.status) ||
      typeof row.date !== "string" ||
      Number.isNaN(Date.parse(row.date)) ||
      typeof row.name !== "string" ||
      typeof row.context !== "string" ||
      typeof row.state !== "string"
    )
      throw Error("The cluster returned an invalid work cell.");
    return {
      id: row.id,
      name: row.name,
      date: row.date,
      context: row.context,
      state: row.state,
      status: row.status,
      kind: "goal" as const,
      run: typeof row.run === "string" ? row.run : undefined,
      session: typeof row.session === "string" ? row.session : undefined,
    };
  });
  return { buckets, rows, cursor: v.cursor };
}
function cellsLabel(count: number, more = false) {
  return (
    count.toLocaleString() +
    (more ? "+" : "") +
    (count === 1 && !more ? " work cell" : " work cells")
  );
}

function goalMap(v: unknown) {
  if (
    !record(v) ||
    v.unit !== "goal" ||
    !Array.isArray(v.cells) ||
    typeof v.cursor !== "string"
  )
    throw Error("The cluster returned an invalid work cell map.");
  const cells: Terrain[] = v.cells.map((cell) => {
    if (
      !record(cell) ||
      typeof cell.id !== "string" ||
      !cell.id ||
      typeof cell.status !== "number" ||
      ![-1, 0, 1, 2].includes(cell.status)
    )
      throw Error("The cluster returned an invalid work cell.");
    return { key: cell.id, status: cell.status, hiveKind: "cell" };
  });
  return { cells, cursor: v.cursor };
}

export interface HistoryCache {
  pages: Map<string, Page>;
  maps: Map<string, Terrain[]>;
}

export function History({
  place,
  view,
  request,
  push,
  open,
  startGoal,
  hasWorkAccess,
  calendarAllowed = false,
  canSchedule = false,
  cache,
}: {
  place: Extract<Place, { type: "time" }>;
  view: CanvasView;
  request: Request;
  push: (p: Place) => void;
  open: (a: HiveGoal) => void;
  startGoal?: () => void;
  hasWorkAccess: boolean;
  calendarAllowed?: boolean;
  canSchedule?: boolean;
  cache: HistoryCache;
}) {
  const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  const key = place.path.join("/");
  const byHour = !!place.byHour;
  const allCells = !!place.allCells;
  const leaves = allCells || showsWorkCells(place.path, byHour);
  const params = useMemo(
    () => new URLSearchParams({ tz, path: key, byHour: String(byHour) }),
    [tz, key, byHour],
  );
  const cacheKey = JSON.stringify([tz, key, byHour, allCells]);
  const month = place.path.length >= 2 ? place.path.slice(0, 2).join("-") : "";
  const schedule = useCalendar(request, calendarAllowed, month);
  const planned = useMemo(
    () =>
      schedule.rows.filter((row) => {
        // An appointment linked to existing work supplies its calendar date without
        // creating a second Hive identity for the same work.
        if (row.workId || row.state !== "scheduled" || row.status !== 3)
          return false;
        const path = datePath(new Date(row.date));
        return place.path.every((part, i) => path[i] === part);
      }),
    [schedule.rows, key],
  );
  const plannedById = useMemo(
    () => new Map(planned.map((e) => [e.id, e])),
    [planned],
  );

  const [page, set] = useState<Page>(() => cache.pages.get(cacheKey) ?? empty);
  const [map, setMap] = useState<Terrain[] | undefined>(() =>
    cache.maps.get(cacheKey),
  );
  const [revision, refreshMap] = useState(0),
    [mapping, setMapping] = useState(false);
  const [error, fail] = useState<MeliMessage>(""),
    [mapError, failMap] = useState<MeliMessage>(""),
    [pickError, failPick] = useState<MeliMessage>("");
  const [busy, lock] = useState(false),
    [opening, setOpening] = useState(false);
  const ctrl = useRef<AbortController | null>(null),
    pick = useRef<AbortController | null>(null);
  const load = async (cursor = "") => {
    if (!hasWorkAccess || ctrl.current) return;
    const c = new AbortController();
    ctrl.current = c;
    lock(true);
    fail("");
    try {
      const prior = cache.pages.get(cacheKey) ?? empty;
      const rows = new Map(
        (cursor ? prior.rows : []).map((row) => [row.id, row]),
      );
      const seen = new Set<string>();
      let token = cursor,
        next: Page;
      // Revisiting a comb refreshes all the detailed rows already revealed.
      do {
        seen.add(token);
        const query = new URLSearchParams(params);
        if (allCells) query.set("view", "goals");
        if (token) query.set("cursor", token);
        next = readHistory(
          await request("/meli/history?" + query, "GET", undefined, c.signal),
        );
        if (c.signal.aborted) return;
        for (const row of next.rows) rows.set(row.id, row);
        token = next.cursor;
        if (token && (seen.has(token) || !next.rows.length))
          throw Error("Work history returned an invalid continuation.");
      } while (!cursor && token && rows.size < prior.rows.length);
      const merged = { ...next, rows: [...rows.values()] };
      cache.pages.set(cacheKey, merged);
      if (cache.pages.size > 48)
        cache.pages.delete(cache.pages.keys().next().value!);
      set(merged);
      if (!cursor) refreshMap((n) => n + 1);
    } catch (e) {
      if (!c.signal.aborted) {
        fail(problem(e, "Meli couldn’t load your work history."));
        cache.pages.delete(cacheKey);
        cache.maps.delete(cacheKey);
        set(empty);
        setMap(undefined);
      }
    } finally {
      if (ctrl.current === c) {
        ctrl.current = null;
        lock(false);
      }
    }
  };
  useEffect(() => {
    if (!hasWorkAccess) return;
    void load();
    const refresh = () => {
      if (!document.hidden) void load();
    };
    const timer = window.setInterval(refresh, 60000);
    window.addEventListener("focus", refresh);
    document.addEventListener("visibilitychange", refresh);
    return () => {
      window.clearInterval(timer);
      window.removeEventListener("focus", refresh);
      document.removeEventListener("visibilitychange", refresh);
      ctrl.current?.abort();
      ctrl.current = null;
      pick.current?.abort();
    };
  }, [cacheKey, request, cache, hasWorkAccess]);

  const needsMap = leaves && !!page.cursor;
  useEffect(() => {
    if (!needsMap) {
      setMapping(false);
      failMap("");
      return;
    }
    const c = new AbortController();
    async function fetchMap() {
      setMapping(true);
      failMap("");
      const query = new URLSearchParams(params);
      query.set("view", "cells");
      const cells = new Map<string, Terrain>(),
        seen = new Set<string>();
      let nextPublish = 1;
      try {
        for (;;) {
          const batch = goalMap(
            await request("/meli/history?" + query, "GET", undefined, c.signal),
          );
          if (c.signal.aborted) return;
          for (const cell of batch.cells) cells.set(cell.key, cell);
          if (!batch.cursor) break;
          if (!batch.cells.length || seen.has(batch.cursor))
            throw Error("The work cell map returned an invalid continuation.");
          seen.add(batch.cursor);
          query.set("cursor", batch.cursor);
          // Render a growing map promptly on first load. On refresh keep the
          // last complete map in place until its replacement is ready.
          if (!cache.maps.has(cacheKey) && cells.size >= nextPublish) {
            setMap([...cells.values()]);
            nextPublish = cells.size * 2;
          }
        }
        const complete = [...cells.values()];
        cache.maps.delete(cacheKey);
        cache.maps.set(cacheKey, complete);
        if (cache.maps.size > 3)
          cache.maps.delete(cache.maps.keys().next().value!);
        setMap(complete);
      } catch (e) {
        if (!c.signal.aborted) {
          cache.maps.delete(cacheKey);
          setMap(undefined);
          failMap(problem(e, "Meli couldn’t load your Hive."));
        }
      } finally {
        if (!c.signal.aborted) setMapping(false);
      }
    }
    void fetchMap();
    return () => c.abort();
  }, [needsMap, revision, request, cache, cacheKey, params]);

  const rowsById = useMemo(
    () => new Map(page.rows.map((r) => [r.id, r])),
    [page.rows],
  );
  const rowCells = useMemo<Terrain[]>(
    () =>
      page.rows.map((row) => ({
        key: row.id,
        hiveKind: "cell",
        status: row.status,
      })),
    [page.rows],
  );
  const goalCells = needsMap && map ? map : rowCells;
  const visibleCells = useMemo<Terrain[]>(
    () =>
      planned.length
        ? [
            ...goalCells,
            ...planned.map((e) => ({
              key: e.id,
              status: 3,
              hiveKind: "cell" as const,
            })),
          ]
        : goalCells,
    [goalCells, planned],
  );
  async function openCell(id: string) {
    pick.current?.abort();
    failPick("");
    const meeting = plannedById.get(id);
    if (meeting) {
      push({ type: "event", row: meeting });
      return;
    }
    const row = rowsById.get(id);
    if (row) {
      open(row);
      return;
    }
    const c = new AbortController();
    pick.current = c;
    setOpening(true);
    try {
      const query = new URLSearchParams(params);
      query.set("goal", id);
      const result = readHistory(
        await request("/meli/history?" + query, "GET", undefined, c.signal),
      );
      if (c.signal.aborted) return;
      if (result.rows.length !== 1 || result.rows[0]!.id !== id)
        throw Error("This work cell is no longer available.");
      open(result.rows[0]!);
    } catch (e) {
      if (!c.signal.aborted)
        failPick(problem(e, "Meli couldn’t open this work cell."));
    } finally {
      if (pick.current === c) {
        pick.current = null;
        setOpening(false);
      }
    }
  }

  const buckets = new Map(page.buckets.map((row) => [row.key, { ...row }]));
  if (!leaves)
    for (const item of planned) {
      const period = datePath(new Date(item.date))[place.path.length]!;
      const row = buckets.get(period);
      if (row) {
        row.count++;
        if (row.status < 1) row.status = 3;
      } else buckets.set(period, { key: period, count: 1, status: 3 });
    }
  const total = leaves
    ? visibleCells.length
    : [...buckets.values()].reduce((n, b) => n + b.count, 0);
  const [eventLimit, setEventLimit] = useState(6);
  const goalEntries = page.rows.map((row) => ({
    key: row.id,
    title: row.name,
    detail: workDetail(row),
    hiveKind: "cell" as const,
    status: row.status,
    action: () => open(row),
  }));
  const eventEntries = planned.slice(0, eventLimit).map((row) => ({
    key: row.id,
    title: row.name,
    detail: "Planned · " + eventTime(row),
    hiveKind: "cell" as const,
    status: 3,
    action: () => push({ type: "event", row }),
  }));
  const entries: Entry[] = leaves
    ? [...eventEntries, ...goalEntries]
    : [...buckets.values()]
        .sort((a, b) => b.key.localeCompare(a.key))
        .map((bucket) => {
          const path = [...place.path, bucket.key];
          return {
            key: path.join("/"),
            title: timeLabel(path, false),
            detail:
              cellsLabel(bucket.count) +
              (bucket.status === 2
                ? " · Needs attention"
                : bucket.status === 3
                  ? " · Planned"
                  : ""),
            status: bucket.status,
            hiveKind: "comb",
            action: () => push({ type: "time", path }),
          };
        });
  const periodLabels = [
    "Yearly combs",
    "Monthly combs",
    "Daily combs",
    "Hourly combs",
  ];
  const canViewHive = hasWorkAccess || calendarAllowed;
  const loaded = !hasWorkAccess || cache.pages.has(cacheKey);
  // A cached empty result can predate work started in the previous session.
  const checkedWork = !hasWorkAccess || revision > 0;
  const emptyPeriod =
    canViewHive &&
    loaded &&
    checkedWork &&
    !error &&
    !schedule.loading &&
    !schedule.error &&
    total === 0;
  const initialHive = !place.path.length && !allCells && !byHour;
  return (
    <Canvas
      view={{
        ...view,
        key: "history/" + cacheKey,
        hive: true,
        emptyHive:
          initialHive && emptyPeriod ? { start: startGoal } : undefined,
        hiveMap: leaves ? { items: visibleCells, open: openCell } : undefined,
        heading: timeLabel(place.path),
        trail: place.path.length
          ? [
              "Hive",
              ...place.path.map((_, i) =>
                timeLabel(place.path.slice(0, i + 1), false),
              ),
            ].join("   ›   ")
          : undefined,
        subtitle: !canViewHive
          ? "Work history is unavailable for this account."
          : error || (schedule.error && !total)
            ? "Work history unavailable"
            : !loaded || ((!checkedWork || schedule.loading) && !total)
              ? "Reading work…"
              : total
                ? cellsLabel(total, needsMap && !cache.maps.has(cacheKey)) +
                  (leaves ? "" : " · " + periodLabels[place.path.length])
                : place.path.length
                  ? "No work in this period."
                  : "No work cells yet.",
        entries,
        actions: [
          ...(calendarAllowed
            ? [
                {
                  label: "Work calendar",
                  invoke: () =>
                    push({
                      type: "calendar",
                      month: month || dayKey(new Date()).slice(0, 7),
                    }),
                },
              ]
            : []),
          ...(canSchedule
            ? [
                {
                  label: "Schedule work",
                  invoke: () =>
                    push({
                      type: "schedule",
                      day:
                        place.path.length >= 3
                          ? place.path.slice(0, 3).join("-")
                          : undefined,
                    }),
                },
              ]
            : []),
          ...(emptyPeriod && startGoal
            ? [{ label: "Start work", invoke: startGoal }]
            : []),
          ...(allCells || (!leaves && total)
            ? [
                {
                  label: allCells ? "Calendar combs" : "Show all cells",
                  invoke: () => push({ ...place, allCells: !allCells }),
                },
              ]
            : []),
          ...(!allCells && place.path.length === 3
            ? [
                {
                  label: byHour ? "Day’s work cells" : "By hour",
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
                  label: "Your Hive",
                  invoke: () => push({ type: "time", path: [] }),
                },
              ]
            : []),
          { label: "Apps", invoke: () => push({ type: "apps" }) },
          ...(leaves && planned.length > eventLimit
            ? [
                {
                  label: "More calendar work",
                  invoke: () => setEventLimit(eventLimit + 6),
                },
              ]
            : []),
          ...(page.cursor
            ? [
                {
                  label: "Load more work",
                  disabled: busy,
                  invoke: () => void load(page.cursor),
                },
              ]
            : []),
          ...(error || mapError || schedule.error
            ? [
                {
                  label: "Retry",
                  invoke: () => {
                    schedule.retry();
                    void load();
                  },
                },
              ]
            : []),
        ],
        message:
          error ||
          mapError ||
          schedule.error ||
          pickError ||
          (opening
            ? "Opening work cell…"
            : mapping && !map
              ? "Reading work cell map…"
              : view.message),
      }}
    />
  );
}

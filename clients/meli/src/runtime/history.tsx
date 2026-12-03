import { problem, type MeliMessage } from "../problems";
import { useEffect, useMemo, useRef, useState } from "react";
import { useCalendar, dayKey, eventTime, type CalendarWork } from "../calendar";
import { datePath } from "../navigation";
import { Canvas, type CanvasView, type Entry } from "../Canvas";
import { record } from "../scene";
import type { Terrain } from "../graphics.js";
import {
  hiveWeek,
  hiveWeekLabel,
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

function goalMap(v: unknown, sectionDepth: number, parent: string) {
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
    const group =
      sectionDepth && typeof cell.group === "string" ? cell.group : "";
    if (
      sectionDepth &&
      (!/^\d{4}(?:\/\d{2}){0,3}$/.test(group) ||
        group.split("/").length !== sectionDepth ||
        (parent && !group.startsWith(parent + "/")))
    )
      throw Error("The cluster returned an invalid work section.");
    return {
      key: cell.id,
      status: cell.status,
      hiveKind: "cell",
      ...(group ? { group } : {}),
    };
  });
  return { cells, cursor: v.cursor };
}

export interface HistoryCache {
  pages: Map<string, Page>;
  maps: Map<string, Terrain[]>;
  calendarWindows?: Map<string, CalendarWork[]>;
  overviewUpdated?: number;
}

function useCellMap(
  request: Request,
  cache: HistoryCache,
  cacheKey: string,
  params: URLSearchParams,
  sectionDepth: number,
  key: string,
  enabled: boolean,
  revision: number,
  reconcile = false,
) {
  const [map, setMap] = useState<Terrain[] | undefined>(() =>
    cache.maps.get(cacheKey),
  );
  const [mapping, setMapping] = useState(false);
  const [mapError, failMap] = useState<MeliMessage>("");
  useEffect(() => {
    if (!enabled) {
      setMap(undefined);
      setMapping(false);
      failMap("");
      return;
    }
    const snapshot = cache.maps.get(cacheKey);
    if (snapshot) setMap(snapshot);
    if (
      snapshot &&
      !reconcile &&
      cacheKey === "overview" &&
      Date.now() - (cache.overviewUpdated ?? 0) < 60000
    ) {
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
            sectionDepth,
            key,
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
        if (cacheKey === "overview") cache.overviewUpdated = Date.now();
        if (cache.maps.size > 4) {
          const oldest = [...cache.maps.keys()].find(
            (key) => key !== "overview",
          );
          if (oldest !== undefined) cache.maps.delete(oldest);
        }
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
  }, [
    enabled,
    revision,
    request,
    cache,
    cacheKey,
    params,
    sectionDepth,
    key,
    reconcile,
  ]);

  return {
    cells: enabled ? map : undefined,
    loading: enabled && mapping,
    error: enabled ? mapError : "",
  };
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
  const week = place.path.length === 2 ? place.week : undefined;
  const weekFor = (day: string) =>
    hiveWeek(place.path[0]!, place.path[1]!, day);
  const headingWeek = week
    ? hiveWeekLabel(place.path[0]!, place.path[1]!, week)
    : "";
  const horizon = useCalendar(request, calendarAllowed, "");
  const selectedMonth = useCalendar(request, calendarAllowed && !!month, month);
  const schedule = {
    loading: horizon.loading || selectedMonth.loading,
    error: horizon.error || selectedMonth.error,
    retry: () => {
      horizon.retry();
      if (month) selectedMonth.retry();
    },
  };
  const windows = (cache.calendarWindows ??= new Map());
  useEffect(() => {
    if (!calendarAllowed) return;
    for (const [scope, result] of [
      ["", horizon],
      [month, selectedMonth],
    ] as const) {
      if (!scope && result === selectedMonth) continue;
      if (result.error) windows.delete(scope);
      else if (!result.loading) windows.set(scope, result.rows);
    }
    if (windows.size > 13) {
      const oldest = [...windows.keys()].find((k) => k && k !== month);
      if (oldest) windows.delete(oldest);
    }
  }, [
    windows,
    calendarAllowed,
    month,
    horizon.rows,
    horizon.loading,
    horizon.error,
    selectedMonth.rows,
    selectedMonth.loading,
    selectedMonth.error,
  ]);
  const plannedAll = useMemo(() => {
    if (!calendarAllowed) return [];
    const rows = new Map<string, CalendarWork>();
    const add = (items: CalendarWork[], exceptMonth = "") => {
      for (const row of items) {
        if (row.workId || row.state !== "scheduled" || row.status !== 3)
          continue;
        if (exceptMonth && dayKey(new Date(row.date)).startsWith(exceptMonth))
          continue;
        rows.set(row.id, row);
      }
    };
    const overviewRows = horizon.loading
      ? (windows.get("") ?? [])
      : horizon.rows;
    const monthRows = selectedMonth.loading
      ? windows.get(month)
      : selectedMonth.rows;
    add(overviewRows, month && monthRows ? month : "");
    if (month && monthRows) add(monthRows);
    return [...rows.values()].sort(
      (a, b) =>
        Date.parse(b.date) - Date.parse(a.date) || a.id.localeCompare(b.id),
    );
  }, [
    calendarAllowed,
    month,
    windows,
    horizon.rows,
    horizon.loading,
    selectedMonth.rows,
    selectedMonth.loading,
  ]);
  const planned = useMemo(
    () =>
      plannedAll.filter((row) => {
        const path = datePath(new Date(row.date));
        return (
          place.path.every((part, i) => path[i] === part) &&
          (!week || hiveWeek(path[0]!, path[1]!, path[2]!) === week)
        );
      }),
    [plannedAll, key, week],
  );
  const plannedById = useMemo(
    () => new Map(planned.map((e) => [e.id, e])),
    [planned],
  );

  const [storedPage, set] = useState<Page>(
    () => cache.pages.get(cacheKey) ?? empty,
  );
  const page = hasWorkAccess && cache.pages.has(cacheKey) ? storedPage : empty;
  const [revision, refreshMap] = useState(0);
  const [error, fail] = useState<MeliMessage>(""),
    [pickError, failPick] = useState<MeliMessage>("");
  const [busy, lock] = useState(false),
    [opening, setOpening] = useState(false);
  const ctrl = useRef<AbortController | null>(null),
    pick = useRef<AbortController | null>(null);
  const load = async (cursor = "", recheckOverview = false) => {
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
      if (
        !key &&
        !merged.cursor &&
        !merged.rows.length &&
        !merged.buckets.some((b) => b.count)
      ) {
        cache.maps.delete("overview");
        cache.overviewUpdated = 0;
      }
      if (cache.pages.size > 48)
        cache.pages.delete(cache.pages.keys().next().value!);
      set(merged);
      if (!cursor) {
        if (recheckOverview) cache.overviewUpdated = 0;
        refreshMap((n) => n + 1);
      }
    } catch (e) {
      if (!c.signal.aborted) {
        fail(problem(e, "Meli couldn’t load your work history."));
        cache.pages.delete(cacheKey);
        cache.maps.delete(cacheKey);
        set(empty);
        cache.maps.delete("overview");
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
      if (!document.hidden) void load("", true);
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

  const sectionDepth = leaves ? 0 : place.path.length + 1;
  const loaded = !hasWorkAccess || cache.pages.has(cacheKey);
  const needsMap =
    hasWorkAccess &&
    loaded &&
    !error &&
    (leaves ? !!page.cursor : page.buckets.some((b) => b.count > 0));
  // The full index determines the physical arrangement. Narrower queries
  // provide only the current period's membership and picking targets.
  const overviewParams = useMemo(
    () => new URLSearchParams({ tz, path: "", byHour: "false" }),
    [tz],
  );
  const scoped = useCellMap(
    request,
    cache,
    cacheKey,
    params,
    sectionDepth,
    key,
    !!key && needsMap,
    revision,
  );
  const cachedOverview = cache.maps.get("overview");
  const needsOverview =
    hasWorkAccess &&
    !error &&
    !scoped.error &&
    (!!key || (loaded && (needsMap || page.rows.length > 0)));
  const overviewIds = useMemo(
    () => new Set(cachedOverview?.map((cell) => cell.key)),
    [cachedOverview],
  );
  // Returning from creating work can reveal a new ID or count before the ordinary refresh.
  const reconcile =
    !!cachedOverview &&
    loaded &&
    (page.rows.some((row) => !overviewIds.has(row.id)) ||
      !!scoped.cells?.some((cell) => !overviewIds.has(cell.key)) ||
      (!key &&
        !leaves &&
        page.buckets.reduce((n, b) => n + b.count, 0) !==
          cachedOverview.length) ||
      (!key &&
        leaves &&
        !page.cursor &&
        page.rows.length !== cachedOverview.length));
  const overview = useCellMap(
    request,
    cache,
    "overview",
    overviewParams,
    1,
    "",
    needsOverview,
    revision,
    reconcile,
  );
  const activeMap = key ? scoped : overview;
  const map = activeMap.cells;
  const mapError = activeMap.error || overview.error;
  const mapping = activeMap.loading || overview.loading;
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
        region: datePath(new Date(row.date))[0],
      })),
    [page.rows],
  );
  const goalCells = needsMap && map ? map : rowCells;
  function childGroup(group: string) {
    if (place.path.length !== 2) return group;
    const day = group.split("/")[2]!;
    return week ? group : key + "/W" + weekFor(day);
  }
  const visibleCells = useMemo<Terrain[]>(() => {
    const active = new Map<string, Terrain>();
    for (const cell of goalCells) {
      if (week && (!cell.group || weekFor(cell.group.split("/")[2]!) !== week))
        continue;
      active.set(cell.key, cell);
    }
    const items: Terrain[] = [];
    const full = overview.cells ?? [];
    const baseline = new Map(full.map((cell) => [cell.key, cell]));
    // A newly admitted item may reach the scoped read first. Show it immediately
    // while the overview refreshes, then retain its canonical position.
    if (hasWorkAccess && !error && !mapError) {
      for (const cell of goalCells)
        if (!baseline.has(cell.key)) baseline.set(cell.key, cell);
    }
    for (const cell of baseline.values()) {
      const scopedCell = active.get(cell.key);
      const interactive = key ? scopedCell : cell;
      items.push({
        key: cell.key,
        hiveKind: "cell",
        status: interactive?.status ?? cell.status,
        region: cell.region ?? cell.group?.split("/")[0] ?? place.path[0] ?? "",
        order: items.length,
        ...(interactive
          ? !leaves && interactive.group
            ? { group: childGroup(interactive.group) }
            : {}
          : { outline: true }),
      });
    }
    for (const row of plannedAll) {
      const path = datePath(new Date(row.date));
      const scopedEvent = plannedById.has(row.id);
      items.push({
        key: row.id,
        status: 3,
        hiveKind: "cell",
        region: path[0],
        order: items.length,
        ...(scopedEvent
          ? !leaves
            ? { group: childGroup(path.slice(0, sectionDepth).join("/")) }
            : {}
          : { outline: true }),
      });
    }
    return items;
  }, [
    overview.cells,
    hasWorkAccess,
    error,
    mapError,
    goalCells,
    plannedAll,
    plannedById,
    key,
    leaves,
    week,
    sectionDepth,
  ]);
  const cellsById = useMemo(
    () => new Map(visibleCells.map((cell) => [cell.key, cell])),
    [visibleCells],
  );
  function openSection(group: string) {
    const path = group.split("/");
    const last = path.at(-1)!;
    push(
      last.startsWith("W")
        ? { type: "time", path: path.slice(0, -1), week: last.slice(1) }
        : { type: "time", path },
    );
  }
  async function openCell(id: string) {
    pick.current?.abort();
    failPick("");
    const cell = cellsById.get(id);
    if (!cell || cell.outline) return;
    if (!leaves) {
      if (cell.group) openSection(cell.group);
      return;
    }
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

  const buckets = new Map<string, Bucket>();
  function addBucket(part: string, count: number, status: number) {
    if (week && weekFor(part) !== week) return;
    const section = childGroup(key ? key + "/" + part : part);
    const prior = buckets.get(section);
    if (prior) {
      prior.count += count;
      if (status === 3) {
        if (prior.status < 1) prior.status = 3;
      } else if (prior.status !== 3 || status >= 1)
        prior.status =
          prior.status === 3 ? status : Math.max(prior.status, status);
    } else buckets.set(section, { key: section, count, status });
  }
  if (!leaves) {
    for (const row of page.buckets) addBucket(row.key, row.count, row.status);
    for (const item of planned)
      addBucket(datePath(new Date(item.date))[place.path.length]!, 1, 3);
  }
  const total = leaves
    ? goalCells.length + planned.length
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
          const path = bucket.key.split("/");
          const last = path.at(-1)!;
          return {
            key: path.join("/"),
            title: last.startsWith("W")
              ? hiveWeekLabel(path[0]!, path[1]!, last.slice(1))
              : timeLabel(path, false),
            detail:
              cellsLabel(bucket.count) +
              (bucket.status === 2
                ? " · Needs attention"
                : bucket.status === 3
                  ? " · Planned"
                  : ""),
            status: bucket.status,
            hiveKind: "comb",
            action: () => openSection(bucket.key),
          };
        });
  const periodLabels = [
    "Yearly combs",
    "Monthly combs",
    week ? "Daily combs" : "Weekly combs",
    "Hourly combs",
  ];
  const canViewHive = hasWorkAccess || calendarAllowed;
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
        key: "history/" + cacheKey + (week ? "/W" + week : ""),
        hive: true,
        emptyHive:
          initialHive && emptyPeriod ? { start: startGoal } : undefined,
        hiveMap: { items: visibleCells, open: openCell },
        back:
          allCells || place.path.length
            ? {
                label: "Zoom out one level",
                invoke: () =>
                  push(
                    allCells
                      ? { ...place, allCells: false }
                      : week
                        ? { type: "time", path: place.path }
                        : place.path.length === 3
                          ? {
                              type: "time",
                              path: place.path.slice(0, 2),
                              week: weekFor(place.path[2]!),
                            }
                          : {
                              type: "time",
                              path: place.path.slice(0, -1),
                              ...(place.path.length === 4
                                ? { byHour: true }
                                : {}),
                            },
                  ),
              }
            : view.back,
        heading: headingWeek || timeLabel(place.path),
        trail: place.path.length
          ? [
              "Hive",
              ...place.path.flatMap((_, i) =>
                i === 2
                  ? [
                      hiveWeekLabel(
                        place.path[0]!,
                        place.path[1]!,
                        weekFor(place.path[2]!),
                      ),
                      timeLabel(place.path.slice(0, i + 1), false),
                    ]
                  : [timeLabel(place.path.slice(0, i + 1), false)],
              ),
              ...(headingWeek ? [headingWeek] : []),
            ].join("   ›   ")
          : undefined,
        subtitle: !canViewHive
          ? "Work history is unavailable for this account."
          : error || (schedule.error && !total)
            ? "Work history unavailable"
            : !loaded || ((!checkedWork || schedule.loading) && !total)
              ? "Reading work…"
              : total
                ? cellsLabel(
                    total,
                    leaves &&
                      needsMap &&
                      !cache.maps.has(key ? cacheKey : "overview"),
                  ) + (leaves ? "" : " · " + periodLabels[place.path.length])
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
          ...(allCells || (!leaves && !week && total)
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
                    void load("", true);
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

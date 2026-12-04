import { problem, temporaryFailure, type MeliMessage } from "../problems";
import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  useCalendar,
  readCalendar,
  calendarShortcut,
  dayKey,
  eventTime,
  type CalendarWork,
} from "../calendar";
import { hiveRows } from "./hiveRows";
import { calendarBranch, periodCalendar } from "../periodCalendar";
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
import {
  childPeriod,
  depthLabels,
  lineage,
  period,
  periodDate,
  periodKey,
  periodValue,
  resolvePeriod,
} from "./hiveDrill";
export interface HiveGoal extends Work {
  kind: "goal";
  surface?: "settings" | "apps";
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
      ...(row.surface === "settings" || row.surface === "apps"
        ? { surface: row.surface as "settings" | "apps" } : {}),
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
  pageReadAt?: WeakMap<Page, number>;
  depthLineage?: string[];
  selection?: { periods: Set<string>; members: Set<string>; until: number };
}

function rememberPage(cache: HistoryCache, key: string, page: Page) {
  cache.pages.set(key, page);
  (cache.pageReadAt ??= new WeakMap()).set(page, Date.now());
  if (cache.pages.size > 48)
    cache.pages.delete(cache.pages.keys().next().value!);
}

function isDenied(error: unknown) {
  const status = (error as { status?: number } | null)?.status;
  return status === 401 || status === 403;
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
  accessLost: (failure: MeliMessage) => void,
  reconcile = false,
) {
  const [map, setMap] = useState<Terrain[] | undefined>(() =>
    cache.maps.get(cacheKey),
  );
  const [mapping, setMapping] = useState(false);
  const [mapError, failMap] = useState<MeliMessage>("");
  const [refreshError, failRefresh] = useState<MeliMessage>("");
  useEffect(() => {
    failRefresh("");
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
          const failure = problem(e, "Meli couldn’t load your Hive.");
          if (isDenied(e)) accessLost(failure);
          if (cache.maps.has(cacheKey) && temporaryFailure(e)) {
            failRefresh(failure);
          } else {
            cache.maps.delete(cacheKey);
            setMap(undefined);
            failMap(failure);
          }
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
    accessLost,
  ]);

  return {
    cells: enabled ? map : undefined,
    loading: enabled && mapping,
    error: enabled ? mapError : "",
    refreshError: enabled ? refreshError : "",
  };
}

interface HistoryProps {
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
}

export function History(props: HistoryProps) {
  const [scene, present] = useState<CanvasView>();
  const { path, week, byHour, allCells, presentation } = props.place;
  const calendar = presentation === "calendar";
  return (
    <>
      <PeriodData
        key={JSON.stringify([
          path,
          week,
          calendar ? path.length === 3 : !!byHour,
          !calendar && !!allCells,
        ])}
        {...props}
        present={present}
      />
      {scene && <Canvas view={scene} />}
    </>
  );
}

// Restart the period's reads when depth changes, while the WebGL context,
// camera and keyboard focus stay on the same canvas.
const PeriodData = memo(function PeriodData({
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
  present,
}: HistoryProps & { present: (scene: CanvasView) => void }) {
  const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  const key = place.path.join("/");
  const presentation = place.presentation ?? "hive";
  const calendar = presentation === "calendar";
  const byHour = calendar ? place.path.length === 3 : !!place.byHour;
  const allCells = !calendar && !!place.allCells;
  function setPresentation(mode: "hive" | "calendar") {
    if (mode !== presentation) push({ ...place, presentation: mode });
  }
  function openCalendarDate(path: string[], week?: string) {
    const next: Extract<Place, { type: "time" }> = {
      type: "time",
      path,
      presentation: "calendar",
      ...(week ? { week } : {}),
    };
    cache.depthLineage = lineage(next);
    push(next);
  }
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
      if (result.error && !result.rows.length) windows.delete(scope);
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
  const calendarRows = useMemo(() => {
    if (!calendarAllowed) return [];
    const rows = new Map<string, CalendarWork>();
    const add = (items: CalendarWork[], exceptMonth = "") => {
      for (const row of items) {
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
  const calendarEvents = useMemo<CalendarWork[]>(
    () =>
      !calendarAllowed
        ? []
        : month
          ? selectedMonth.loading
            ? (windows.get(month) ?? [])
            : selectedMonth.rows
          : calendarRows,
    [
      calendarAllowed,
      month,
      selectedMonth.loading,
      selectedMonth.rows,
      windows,
      calendarRows,
    ],
  );
  const plannedAll = useMemo(
    () =>
      calendarRows.filter(
        (row) => !row.workId && row.state === "scheduled" && row.status === 3,
      ),
    [calendarRows],
  );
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

  const [agendaOffset, setAgendaOffset] = useState(
    () => view.position?.calendarRow ?? 0,
  );
  function showAgenda(index: number) {
    if (view.position) view.position.calendarRow = index;
    setAgendaOffset(index);
  }
  const [agendaAttempt, retryAgenda] = useState(0);
  const [storedPage, set] = useState<Page>(
    () => cache.pages.get(cacheKey) ?? empty,
  );
  const page = hasWorkAccess && cache.pages.has(cacheKey) ? storedPage : empty;
  const [revision, refreshMap] = useState(0);
  const [error, fail] = useState<MeliMessage>(""),
    [refreshError, failRefresh] = useState<MeliMessage>(""),
    [pickError, failPick] = useState<MeliMessage>(""),
    [rowError, failRow] = useState<MeliMessage>("");
  const [opening, setOpening] = useState(false);
  const ctrl = useRef<AbortController | null>(null),
    pick = useRef<AbortController | null>(null);
  const accessLost = useCallback(
    (failure: MeliMessage) => {
      ctrl.current?.abort();
      pick.current?.abort();
      cache.pages.clear();
      cache.maps.clear();
      cache.selection = undefined;
      set(empty);
      fail(failure);
    },
    [cache],
  );
  const load = async (recheckOverview = false) => {
    if (!hasWorkAccess || ctrl.current) return;
    const c = new AbortController();
    ctrl.current = c;
    fail("");
    failRefresh("");
    try {
      const query = new URLSearchParams(params);
      if (allCells) query.set("view", "goals");
      const merged = readHistory(
        await request("/meli/history?" + query, "GET", undefined, c.signal),
      );
      if (c.signal.aborted) return;
      rememberPage(cache, cacheKey, merged);
      if (
        !key &&
        !merged.cursor &&
        !merged.rows.length &&
        !merged.buckets.some((b) => b.count)
      ) {
        cache.maps.delete("overview");
        cache.overviewUpdated = 0;
      }
      set(merged);
      if (recheckOverview) cache.overviewUpdated = 0;
      refreshMap((n) => n + 1);
    } catch (e) {
      if (!c.signal.aborted) {
        const failure = problem(e, "Meli couldn’t load your work history.");
        if (isDenied(e)) {
          accessLost(failure);
          return;
        }
        if (cache.pages.has(cacheKey) && temporaryFailure(e)) {
          failRefresh(failure);
          return;
        }
        fail(failure);
        cache.pages.delete(cacheKey);
        cache.maps.delete(cacheKey);
        set(empty);
        cache.maps.delete("overview");
      }
    } finally {
      if (ctrl.current === c) {
        ctrl.current = null;
      }
    }
  };
  useEffect(() => {
    if (!hasWorkAccess) return;
    void load();
    const refresh = () => {
      if (!document.hidden) void load(true);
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
    accessLost,
  );
  const cachedOverview = cache.maps.get("overview");
  const needsOverview =
    (!calendar || !key) &&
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
    accessLost,
    reconcile,
  );
  const activeMap = key ? scoped : overview;
  const map = activeMap.cells;
  const mapError = activeMap.error || overview.error;
  const backgroundFailure =
    refreshError || activeMap.refreshError || overview.refreshError;
  const mapping = activeMap.loading || overview.loading;
  const summaries = useMemo(
    () =>
      hiveRows(page, async (selection, signal) => {
        const query = new URLSearchParams(params);
        if ("goal" in selection) query.set("goal", selection.goal);
        else {
          if (allCells) query.set("view", "goals");
          query.set("cursor", selection.cursor);
        }
        return readHistory(
          await request("/meli/history?" + query, "GET", undefined, signal),
        );
      }),
    [page, params, request, allCells, cache],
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
  const selection = cache.selection;
  const pendingMembership =
    hasWorkAccess &&
    !error &&
    !mapError &&
    !schedule.error &&
    selection &&
    Date.now() < selection.until &&
    selection.periods.has(periodKey(place)) &&
    (!loaded || (needsMap && !cache.maps.has(cacheKey)))
      ? selection.members
      : undefined;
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
          : pendingMembership?.has(cell.key)
            ? {}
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
    pendingMembership,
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
  async function openSection(group: string) {
    const count = buckets.get(group)?.count;
    if (!count) return;
    pick.current?.abort();
    const c = new AbortController();
    pick.current = c;
    failPick("");
    try {
      const preview = pendingDepth.current;
      let destination: string;
      if (preview?.group === group && preview.count === count) {
        try {
          destination = await preview.destination;
        } catch (e) {
          // A focus/calendar refresh can replace lookahead underneath a click.
          // The click still owns its own lifetime and may finish independently.
          if (c.signal.aborted || !preview.signal.aborted) throw e;
          destination = await discover(group, count, c.signal);
        }
      } else {
        destination = await discover(group, count, c.signal);
      }
      if (!c.signal.aborted && destination) {
        const next = period(destination);
        if (calendar) next.presentation = "calendar";
        const stops = lineage(next);
        cache.depthLineage = stops;
        const members = new Set(
          visibleCells
            .filter((cell) => !cell.outline && cell.group === group)
            .map((cell) => cell.key),
        );
        // Paint the already verified group while its destination loads. The
        // fresh scoped index supplies child assignments and picking targets.
        cache.selection =
          members.size === count
            ? {
                periods: new Set(stops.slice(stops.indexOf(group))),
                members,
                until: Date.now() + 60000,
              }
            : undefined;
        push(next);
      }
    } catch (e) {
      if (!c.signal.aborted)
        failPick(problem(e, "Meli couldn’t open this Hive period."));
    } finally {
      if (pick.current === c) pick.current = null;
    }
  }
  async function openCell(id: string) {
    pick.current?.abort();
    failPick("");
    const cell = cellsById.get(id);
    if (!cell || cell.outline) return;
    if (
      pendingMembership?.has(id) &&
      !plannedById.has(id) &&
      !goalCells.some((goal) => goal.key === id)
    )
      return;
    if (!leaves) {
      if (cell.group) return openSection(cell.group);
      return;
    }
    const meeting = plannedById.get(id);
    if (meeting) {
      push({ type: "event", row: meeting });
      return;
    }
    return openGoal(id);
  }
  async function openGoal(id: string) {
    pick.current?.abort();
    failPick("");
    const row = summaries.get(id);
    if (row) {
      setOpening(false);
      open(row);
      return;
    }
    const c = new AbortController();
    pick.current = c;
    setOpening(true);
    try {
      const summary = await summaries.byId(id, c.signal);
      if (!c.signal.aborted) open(summary);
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
    const section = childPeriod(place, part);
    if (!section) return;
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
  const discover = useMemo(
    () => (group: string, count: number, signal: AbortSignal) => {
      const months = new Map<string, Promise<readonly CalendarWork[]>>();
      function calendarFor(target: string) {
        if (!calendarAllowed) return Promise.resolve([]);
        if (!target && !horizon.loading && !horizon.error)
          return Promise.resolve(horizon.rows);
        if (target === month && !selectedMonth.loading && !selectedMonth.error)
          return Promise.resolve(selectedMonth.rows);
        let read = months.get(target);
        if (!read) {
          read = readCalendar(request, target, signal);
          months.set(target, read);
        }
        return read;
      }
      async function workFor(path: string[]) {
        if (!hasWorkAccess) return [];
        const scope = path.join("/");
        const hours = path.length === 3;
        const token = JSON.stringify([tz, scope, hours, false]);
        const previous = cache.pages.get(token);
        if (
          previous &&
          Date.now() - (cache.pageReadAt?.get(previous) ?? 0) < 60000
        )
          return previous.buckets;
        const query = new URLSearchParams({
          tz,
          path: scope,
          byHour: String(hours),
        });
        const next = readHistory(
          await request("/meli/history?" + query, "GET", undefined, signal),
        );
        signal.throwIfAborted();
        rememberPage(cache, token, next);
        return next.buckets;
      }
      return resolvePeriod(group, count, workFor, calendarFor, signal);
    },
    [
      calendarAllowed,
      hasWorkAccess,
      request,
      cache,
      tz,
      month,
      horizon.rows,
      horizon.loading,
      horizon.error,
      selectedMonth.rows,
      selectedMonth.loading,
      selectedMonth.error,
    ],
  );

  // Learn a sole branch without changing the mounted scene. At a fork we
  // wait for the user to choose, then inspect only the selected period.
  let only = buckets.size === 1 ? buckets.values().next().value : undefined;
  if (
    !allCells &&
    leaves &&
    place.path.length === 3 &&
    loaded &&
    !page.cursor
  ) {
    const hours = new Set(
      [...page.rows, ...planned].map((row) =>
        datePath(new Date(row.date)).join("/"),
      ),
    );
    if (hours.size === 1)
      only = {
        key: hours.values().next().value!,
        count: page.rows.length + planned.length,
        status: 0,
      };
  }
  const onlyGroup = only?.key,
    onlyCount = only?.count;
  const pendingDepth = useRef<{
    group: string;
    count: number;
    destination: Promise<string>;
    signal: AbortSignal;
  } | null>(null);
  const [found, setFound] = useState<{
    group: string;
    end: string;
    count: number;
    discover: typeof discover;
    revision: number;
  }>();
  const canDiscover =
    !calendar && loaded && !error && !schedule.loading && !schedule.error;
  useEffect(() => {
    if (!onlyGroup || !onlyCount || !canDiscover) return;
    const c = new AbortController();
    const destination = discover(onlyGroup, onlyCount, c.signal);
    const pending = {
      group: onlyGroup,
      count: onlyCount,
      destination,
      signal: c.signal,
    };
    pendingDepth.current = pending;
    destination
      .then((end) => {
        if (!c.signal.aborted)
          setFound({
            group: onlyGroup,
            count: onlyCount,
            end,
            discover,
            revision,
          });
      })
      .catch(() => {
        // The known child is still reachable. An explicit click retries discovery.
        if (pendingDepth.current === pending) pendingDepth.current = null;
      });
    return () => {
      c.abort();
      if (pendingDepth.current === pending) pendingDepth.current = null;
    };
  }, [onlyGroup, onlyCount, canDiscover, discover, revision]);
  useEffect(
    () => () => pick.current?.abort(),
    [cache, key, week, presentation, hasWorkAccess, calendarAllowed, request],
  );
  const ancestors = lineage(place);
  const activeDepth = ancestors.length - 1;
  const remembered = cache.depthLineage;
  const child = remembered?.[ancestors.length];
  // Returning to an ancestor preserves the chosen fork. A different branch or
  // a removed period cannot accidentally inherit someone else's selected date.
  const validMemory =
    !!child &&
    remembered[activeDepth] === ancestors[activeDepth] &&
    (!loaded ||
      buckets.has(child) ||
      (leaves &&
        place.path.length === 3 &&
        [...page.rows, ...planned].some(
          (row) => datePath(new Date(row.date)).join("/") === child,
        )));
  const previewEnd =
    found &&
    found.group === onlyGroup &&
    found.count === onlyCount &&
    found.discover === discover &&
    found.revision === revision
      ? found.end
      : undefined;
  const calendarStops = calendar
    ? lineage({ type: "time", path: calendarBranch(place, remembered) })
    : undefined;
  const stops =
    calendarStops ??
    (validMemory
      ? remembered
      : onlyGroup
        ? lineage(period(previewEnd ?? onlyGroup))
        : ancestors);
  function selectDepth(index: number) {
    const target = stops[index];
    if (target === undefined || index === activeDepth) return;
    pick.current?.abort();
    cache.depthLineage = stops;
    push(
      calendar
        ? { ...period(target), presentation: "calendar" }
        : period(target),
    );
  }
  const total = leaves
    ? goalCells.length + planned.length
    : [...buckets.values()].reduce((n, b) => n + b.count, 0);
  const goalEntry = (row: HiveGoal): Entry => ({
    key: row.id,
    title: row.name,
    detail: workDetail(row),
    hiveKind: "cell",
    status: row.status,
    action: () => open(row),
  });
  const eventEntry = (row: CalendarWork): Entry => ({
    key: row.id,
    title: row.name,
    detail: "Planned · " + eventTime(row),
    hiveKind: "cell",
    status: 3,
    action: () => push({ type: "event", row }),
  });
  const [, summariesChanged] = useState(0);
  const reveal = useMemo(
    () => async (from: number, to: number, signal: AbortSignal) => {
      if (!hasWorkAccess || error || mapError) return;
      const before = summaries.version;
      try {
        await summaries.reveal(
          goalCells,
          from - planned.length,
          to - planned.length,
          signal,
        );
        if (!signal.aborted) failRow("");
      } catch (e) {
        if (!signal.aborted)
          failRow(problem(e, "Meli couldn’t load the selected work rows."));
        throw e;
      } finally {
        if (!signal.aborted && before !== summaries.version)
          summariesChanged((n) => n + 1);
      }
    },
    [summaries, goalCells, planned.length, hasWorkAccess, error, mapError],
  );
  function entryAt(index: number) {
    if (index < 0) return;
    const appointment = planned[index];
    if (appointment) return eventEntry(appointment);
    const cell = goalCells[index - planned.length];
    const row = cell && summaries.get(cell.key);
    return row && goalEntry(row);
  }
  const hiveEntries: Entry[] = leaves
    ? [...planned.slice(0, 6).map(eventEntry), ...page.rows.map(goalEntry)]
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
  // The rolling read contains future occurrences only. A selected month is
  // read explicitly, including past and continuing appointments. Outside that
  // window a displayed year count is a lower bound until the user drills in.
  const now = new Date();
  const horizonStart = new Date(
    now.getFullYear(),
    now.getMonth(),
    now.getDate(),
  );
  const horizonEnd = new Date(horizonStart);
  horizonEnd.setFullYear(horizonEnd.getFullYear() + 1);
  const hourStart =
    place.path.length === 4
      ? new Date(
          +place.path[0]!,
          +place.path[1]! - 1,
          +place.path[2]!,
          +place.path[3]!,
        )
      : undefined;
  const hourEnd =
    hourStart &&
    new Date(
      +place.path[0]!,
      +place.path[1]! - 1,
      +place.path[2]!,
      +place.path[3]! + 1,
    );
  const agendaEvents = useMemo(() => {
    if (!calendar || !hourStart || !hourEnd) return [];
    return calendarEvents
      .filter((row) => {
        const start = Date.parse(row.date);
        const end = row.endsAt ? Date.parse(row.endsAt) : start;
        return (
          start < +hourEnd &&
          (end > start ? end > +hourStart : start >= +hourStart)
        );
      })
      .sort(
        (a, b) =>
          Date.parse(a.date) - Date.parse(b.date) || a.id.localeCompare(b.id),
      );
  }, [calendar, calendarEvents, key]);
  const agendaCells = useMemo(() => {
    if (!calendar || !hourStart) return [];
    const linked = new Set(
      agendaEvents.map((event) => event.workId).filter(Boolean),
    );
    return goalCells.filter((cell) => !linked.has(cell.key));
  }, [calendar, key, goalCells, agendaEvents]);
  const agendaCount = agendaEvents.length + agendaCells.length;
  const agendaSize = 10;
  const agendaFrom = Math.min(
    agendaOffset,
    Math.max(0, Math.ceil(agendaCount / agendaSize) - 1) * agendaSize,
  );
  const agendaTo = Math.min(agendaCount, agendaFrom + agendaSize);
  useEffect(() => {
    if (
      !calendar ||
      !hourStart ||
      !hasWorkAccess ||
      error ||
      mapError ||
      !page.cursor
    )
      return;
    const ctrl = new AbortController();
    const version = summaries.version;
    summaries
      .reveal(
        agendaCells,
        agendaFrom - agendaEvents.length,
        agendaTo - agendaEvents.length,
        ctrl.signal,
      )
      .then(() => {
        if (!ctrl.signal.aborted) failRow("");
      })
      .catch((e) => {
        if (!ctrl.signal.aborted)
          failRow(problem(e, "Meli couldn’t load the selected work rows."));
      })
      .finally(() => {
        if (!ctrl.signal.aborted && summaries.version !== version)
          summariesChanged((n) => n + 1);
      });
    return () => ctrl.abort();
  }, [
    calendar,
    key,
    hasWorkAccess,
    error,
    mapError,
    page.cursor,
    summaries,
    agendaCells,
    agendaFrom,
    agendaTo,
    agendaEvents.length,
    agendaAttempt,
  ]);
  const agenda: Entry[] = [];
  if (calendar && hourStart) {
    if (agendaFrom)
      agenda.push({
        title: "Previous work",
        action: () => showAgenda(agendaFrom - agendaSize),
      });
    for (let i = agendaFrom; i < agendaTo; i++) {
      const event = agendaEvents[i];
      if (event) {
        agenda.push({
          key: event.id,
          title: event.name,
          detail: eventTime(event) + " · Calendar",
          action: () => push({ type: "event", row: event }),
        });
      } else {
        const cell = agendaCells[i - agendaEvents.length]!;
        const row = summaries.get(cell.key);
        if (row) agenda.push(goalEntry(row));
        else
          agenda.push(
            rowError
              ? {
                  title: "Retry loading work",
                  action: () => retryAgenda((n) => n + 1),
                }
              : { title: "Loading work…" },
          );
      }
    }
    if (agendaTo < agendaCount)
      agenda.push({
        title:
          "Next " +
          Math.min(agendaSize, agendaCount - agendaTo) +
          " work items",
        action: () => showAgenda(agendaFrom + agendaSize),
      });
  }
  const canViewHive = hasWorkAccess || calendarAllowed;
  const calendarEntries = !canViewHive
    ? []
    : calendar && !hourStart
      ? [
          periodCalendar(
            place,
            {
              work: page.buckets,
              events: calendarEvents,
              workAllowed: hasWorkAccess,
              workKnown: !hasWorkAccess || (loaded && !error),
              eventsKnown: (start, end) =>
                !calendarAllowed ||
                (!!month && !selectedMonth.loading && !selectedMonth.error) ||
                (!horizon.loading &&
                  !horizon.error &&
                  +start >= +now &&
                  +end <= +horizonEnd),
            },
            openCalendarDate,
            now,
          ),
        ]
      : agenda;
  const entries = calendar ? calendarEntries : hiveEntries;
  const periodLabels = [
    "Yearly combs",
    "Monthly combs",
    week ? "Daily combs" : "Weekly combs",
    "Hourly combs",
  ];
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
  // The compact index is newest first. Use scoped membership so an outlined
  // cell elsewhere in the Hive can never become this period's shortcut.
  const targets = useMemo(() => {
    const first = new Map<number, string>();
    if (!hasWorkAccess || !loaded || error || mapError) return first;
    for (const cell of goalCells) {
      if (cell.status < 0 || first.has(cell.status)) continue;
      if (week) {
        const row = summaries.get(cell.key);
        const day =
          cell.group?.split("/")[2] ?? (row && datePath(new Date(row.date))[2]);
        if (!day || hiveWeek(place.path[0]!, place.path[1]!, day) !== week)
          continue;
      }
      first.set(cell.status, cell.key);
      if (first.size === 3) break;
    }
    return first;
  }, [hasWorkAccess, loaded, error, mapError, goalCells, summaries, key, week]);
  const workActions: NonNullable<CanvasView["actions"]> = [];
  function addWorkAction(status: number, label: string) {
    const id = targets.get(status);
    if (id) workActions.push({ label, invoke: () => void openGoal(id) });
  }
  addWorkAction(2, "Review flagged work");
  addWorkAction(1, "Check active work");
  if (!workActions.length) addWorkAction(0, "Revisit finished work");
  const appointment = calendarShortcut(
    calendar ? calendarRows : planned,
    place.path,
    week,
    +now,
  );
  if (appointment)
    workActions.push({
      label: appointment.label,
      invoke: () => push({ type: "event", row: appointment.row }),
    });
  useLayoutEffect(() => {
    present({
      ...view,
      key:
        (calendar ? "calendar/" : "history/") +
        cacheKey +
        (week ? "/W" + week : ""),
      hive: !calendar,
      emptyHive:
        !calendar && initialHive && emptyPeriod
          ? { start: startGoal }
          : undefined,
      hiveMap: calendar ? undefined : { items: visibleCells, open: openCell },
      hiveList:
        !calendar && leaves && (!!page.cursor || planned.length > 6)
          ? { count: total, entry: entryAt, reveal }
          : undefined,
      trail: undefined,
      hiveHome: undefined,
      hiveDepth: {
        stops: stops.map((key, i) => ({
          label: depthLabels[i]!,
          value: periodValue(key),
        })),
        active: activeDepth,
        select: selectDepth,
      },
      heading:
        calendar && !key
          ? "Work calendar"
          : headingWeek || timeLabel(place.path),
      subtitle: calendar
        ? !canViewHive
          ? "Calendar and work history are unavailable for this account."
          : hourStart
            ? agendaCount
              ? agendaCount.toLocaleString() +
                " work " +
                (agendaCount === 1 ? "item" : "items")
              : !loaded || schedule.loading
                ? "Reading work…"
                : error || schedule.error
                  ? "Work unavailable"
                  : "No work in this hour."
            : undefined
        : !canViewHive
          ? "Work history is unavailable for this account."
          : error || (schedule.error && !total)
            ? "Work history unavailable"
            : !loaded || ((!checkedWork || schedule.loading) && !total)
              ? "Reading work…"
              : total
                ? (place.path.length === 4
                    ? periodDate(place.path) + " · "
                    : week || place.path.length === 3
                      ? place.path[0] + " · "
                      : "") +
                  cellsLabel(
                    total,
                    leaves &&
                      needsMap &&
                      !cache.maps.has(key ? cacheKey : "overview"),
                  ) +
                  (leaves ? "" : " · " + periodLabels[place.path.length])
                : place.path.length
                  ? "No work in this period."
                  : "No work cells yet.",
      entries,
      hiveToolbar: {
        mode: presentation,
        setMode: setPresentation,
        utilities: [
          { label: "Apps", invoke: () => push({ type: "apps" }) },
          { label: "Settings", invoke: () => push({ type: "settings" }) },
        ],
      },
      actions: [
        ...workActions,
        ...(emptyPeriod &&
        (!calendar || (!appointment && !agendaCount)) &&
        startGoal
          ? [{ label: "Start work", invoke: startGoal }]
          : []),
        ...(!calendar && total > 0 && !allCells && place.path.length === 3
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
                invoke: () =>
                  push({
                    type: "time",
                    path: today(),
                    ...(calendar ? { presentation } : {}),
                  }),
              },
            ]
          : []),
        ...(error || mapError || schedule.error
          ? [
              {
                label: "Retry",
                invoke: () => {
                  schedule.retry();
                  void load(true);
                },
              },
            ]
          : []),
      ],
      menu: [
        ...(calendar && canSchedule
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
        ...(backgroundFailure
          ? [{ label: "Retry", invoke: () => void load(true) }]
          : []),
        ...(view.menu ?? []).filter(
          (a) => !calendar || a.label !== "Work calendar",
        ),
      ],
      activity: opening || (mapping && !map) ? 1 : view.activity,
      message:
        error ||
        mapError ||
        schedule.error ||
        pickError ||
        rowError ||
        backgroundFailure ||
        view.message,
    });
  });
  return null;
});

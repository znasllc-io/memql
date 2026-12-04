import { JourneyRail } from "./journeyRail";
import type { CalendarWork } from "./calendar";
import type { HiveGoal } from "./runtime/history";
import { useEffect, useRef, useState } from "react";
import type { Browse } from "./collection";
import type { Data } from "./scene";

export interface DirectorySearchGroup {
  destination?: string;
  root?: number;
  after?: import("./choiceDeck").DeckAnchor;
  query: string;
  start: number;
  limit?: number;
  origin?: number;
}
interface DirectorySearchState {
  search?: string;
  finding?: boolean;
  page?: number;
  start?: number;
  limit?: number;
  origin?: number;
  searches?: {
    groups: DirectorySearchGroup[];
    active: number;
    transition?: import("./choiceDeck").ChoiceDeckTrail["transition"];
  };
}
export type Place = { receiptId?: string } & (
  | { type: "goal"; row: HiveGoal }
  | { type: "event"; row: CalendarWork }
  | { type: "calendar"; month: string; day?: string }
  | {
      type: "schedule";
      suggestionId?: string;
      notes?: string;
      day?: string;
      name?: string;
      startsAt?: string;
      endsAt?: string;
    }
  | {
      type: "time";
      presentation?: "hive" | "calendar";
      path: string[];
      week?: string;
      byHour?: boolean;
      allCells?: boolean;
    }
  | {
      type: "session";
      receiptId?: string;
      id?: string;
      run?: string;
      goalId?: string;
      reviewId?: string;
      draftSeed?: string;
      focusComposer?: boolean;
      context?: string;
      subject?: string;
    }
  | { type: "suggestions"; selection?: string }
  | { type: "notifications"; notice?: string }
  | ({ type: "settings"; goalId?: string } & DirectorySearchState)
  | ({ type: "apps"; goalId?: string } & DirectorySearchState)
  | {
      type: "context";
      app: string;
      topic?: string;
      page?: number;
      start?: number;
      search?: string;
      finding?: boolean;
    }
  | {
      type: "collection";
      detailOnly?: boolean;
      initialWords?: string;
      receiptId: string;
      app: string;
      tool: string;
      name: string;
      browse: Browse;
      local?: { rows: Data[]; schema: Data; path: string };
    }
  | { type: "operation"; app: string; tool: string }
  | {
      type: "result";
      directAction?: string;
      app: string;
      tool: string;
      data: unknown;
      schema: Data;
      label: string;
      path: string;
    }
);

export interface CanvasPosition {
  conversationDepartures?: Set<string>;
  conversationWindow?: { first?: string; last?: string };
  readings?: Map<string, { offset: number; max: number; submission?: string; anchor?: number }>;
  visualDefaultOpen?: { pending: boolean };
  visuals?: {
    request: import("./data").Request;
    scope: string;
    authority?: string;
    history: import("./visualHistory").VisualHistory;
  };
  resultOffset?: number;
  schedule?: import("./WorkCalendar").ScheduleEditor;
  draft?: string;
  composerFocused?: boolean;
  receiptId?: string;
  hiveCamera?: import("./hiveCamera").HivePose;
  hiveRow?: number;
  calendarRow?: number;
  appSelection?: string;
  appearanceDraft?: import("./appearance").Appearance;
  operation?: {
    request: import("./data").Request;
    key: string;
    values: Record<string, string>;
    result?: Extract<Place, { type: "result" }>;
  };
  receipt?: { key: string; intro: number; offset: number; group?: string };
}
export class Journey {
  readonly entries: Place[];
  readonly rail = new JourneyRail();
  readonly positions: CanvasPosition[] = [{}];
  index = 0;
  constructor(start: Place) {
    this.entries = [start];
    this.rail.replace(this.positions[0]!, this.positions[0]!, start);
  }
  get settingsAppearanceOwner(): CanvasPosition | undefined {
    const isWorkspaceDetail = (place: Place) =>
      (place.type === "operation" || place.type === "result" || place.type === "collection") && place.app === "settings";
    const place = this.entries[this.index]!;
    const current = this.positions[this.index]!;
    if (place.type === "settings") return current;
    if (!isWorkspaceDetail(place)) return;
    for (const parent of this.rail.ancestors(current, this.positions)) {
      const entry = this.rail.savedPlace(parent) ?? this.entries[this.positions.indexOf(parent)]!;
      if (entry.type === "settings") return parent;
      if (!isWorkspaceDetail(entry)) return;
    }
  }
  // The result/action page sits between these visits. Keep just turn IDs in
  // history so each visit restores its own part of the live conversation.
  continueConversation(next: Extract<Place,{type:"session"}>, previous: string, first: string) {
    const current = this.positions[this.index]!;
    const parents = [current, ...this.rail.ancestors(current, this.positions)];
    const prior = parents.find(p => {
      const place = this.entries[this.positions.indexOf(p)];
      return place?.type === "session" && (place.receiptId ?? p.receiptId) === next.receiptId;
    });
    const step = this.push(next);
    if (prior) {
      prior.conversationWindow = { ...prior.conversationWindow, last: prior.conversationWindow?.last ?? previous };
      this.positions[step]!.conversationWindow = { first };
    }
    return step;
  }
  push(next: Place, restored?: number, refreshDirectory = false) {
    const current = this.entries[this.index];
    if (restored === undefined && current?.type === "operation" && next.type === "operation" &&
        current.app === next.app && current.tool === next.tool && current.receiptId === next.receiptId)
      return this.index;
    const prior = this.positions[this.index]!;
    const position: CanvasPosition = {};
    if (current?.type === "time" && next.type === "time") {
      const samePeriod =
        current.path.length === next.path.length &&
        current.path.every((part, i) => part === next.path[i]) &&
        current.week === next.week &&
        !!current.byHour === !!next.byHour &&
        !!current.allCells === !!next.allCells;
      if (prior.hiveCamera) {
        position.hiveCamera = samePeriod
          ? { ...prior.hiveCamera }
          : { ...prior.hiveCamera, zoom: 1, panX: 0, panY: 0 };
      }
      if (samePeriod) {
        position.hiveRow = prior.hiveRow;
        position.calendarRow = prior.calendarRow;
      }
    }
    const visit = this.rail.push(prior, position, next, restored, refreshDirectory);
    this.entries.splice(this.index + 1, Infinity, visit.place);
    this.positions.splice(this.index + 1, Infinity, visit.position);
    this.rail.prune(this.positions);
    return ++this.index;
  }
  replace(from: Place, next: Place, preservePosition = false) {
    const at = this.entries[this.index] === from ? this.index : this.entries.indexOf(from);
    if (at < 0) return false;
    this.entries[at] = next;
    const prior = this.positions[at]!;
    const position = preservePosition ? prior : {};
    this.rail.replace(prior, position, next);
    this.positions[at] = position;
    return at === this.index;
  }
  at(i: number) {
    if (!Number.isInteger(i) || i < 0 || i >= this.entries.length) return null;
    if (i !== this.index) this.rail.leave(this.positions[this.index]!, this.positions[i]!, i > this.index ? 1 : -1);
    this.index = i;
    const saved = this.rail.savedPlace(this.positions[i]!);
    if (saved) this.entries[i] = { ...saved };
    return this.entries[i]!;
  }
}
export function useJourney(start: Place) {
  const [journey] = useState(() => new Journey(start)),
    [place, set] = useState<Place>(start);
  const id = useRef(crypto.randomUUID());
  useEffect(() => {
    const handle = (event: PopStateEvent) => {
      const state = event.state;
      if (state?.canvas !== id.current) return;
      const p = journey.at(state.step);
      if (p) set(p);
    };
    history.replaceState({ canvas: id.current, step: 0 }, "");
    window.addEventListener("popstate", handle);
    return () => window.removeEventListener("popstate", handle);
  }, [journey]);
  function push(next: Place, restored?: number, refreshDirectory = false) {
    const previous = journey.index;
    const step = journey.push(next, restored, refreshDirectory);
    if (step === previous) return;
    history.pushState({ canvas: id.current, step }, "");
    set(journey.entries[step]!);
  }
  return {
    place,
    viewKey: journey.rail.viewKey(journey.positions[journey.index]!),
    settingsAppearanceOwner: journey.settingsAppearanceOwner,
    canGoBack: journey.index > 0,
    rail: journey.rail.forVisit(journey.positions, journey.index, (step) => {
      if (step !== journey.index) history.go(step - journey.index);
    }, push),
    continueConversation: (next: Extract<Place,{type:"session"}>, previous: string, first: string) => {
      const step = journey.continueConversation(next, previous, first);
      history.pushState({ canvas: id.current, step }, "");
      set(journey.entries[step]!);
    },
    position: journey.positions[journey.index]!,
    push,
    replace: (from: Place, next: Place, preservePosition = false) => {
      if (journey.replace(from, next, preservePosition)) set(next);
    },
    backToHive: () => {
      for (let at = journey.index - 1; at >= 0; at--) {
        if (journey.entries[at]?.type === "time") {
          history.go(at - journey.index);
          return;
        }
      }
      const home: Place = { type: "time", path: [] };
      if (journey.replace(place, home)) set(home);
    },
    back: () => {
      if (journey.index > 0) history.back();
    },
    index: journey.index,
  };
}
export function datePath(date: Date) {
  return [
    String(date.getFullYear()),
    String(date.getMonth() + 1).padStart(2, "0"),
    String(date.getDate()).padStart(2, "0"),
    String(date.getHours()).padStart(2, "0"),
  ];
}
export const today = () => datePath(new Date()).slice(0, 3);
// A week stays within its month, including the short first and last weeks.
export function hiveWeek(year: string, month: string, day: string) {
  const weekday = new Date(+year, +month - 1, +day).getDay();
  return String(Math.max(1, +day - ((weekday + 6) % 7))).padStart(2, "0");
}
export function hiveWeekLabel(year: string, month: string, day: string) {
  const first = new Date(+year, +month - 1, +day);
  const lastDay = new Date(+year, +month, 0).getDate();
  const last = Math.min(lastDay, +day + ((7 - first.getDay()) % 7));
  const date = (n: number) =>
    new Date(+year, +month - 1, n).toLocaleDateString(undefined, {
      month: "short",
      day: "numeric",
    });
  return "Week of " + date(+day) + (last === +day ? "" : " – " + date(last));
}
export interface Work {
  id: string;
  session?: string;
  run?: string;
  name: string;
  date: string;
  status: number;
  state: string;
  context?: string;
}
export function statusOf(value: string) {
  return /fail|error|wait|block|feedback|abandon/i.test(value)
    ? 2
    : /running|pend|queued|active|progress|stream/i.test(value)
      ? 1
      : /^(success|successful|succeeded|passed|completed|complete|done)$/i.test(
            value,
          )
        ? 0
        : -1;
}
export function timeLabel(path: string[], full = true) {
  if (!path.length) return "Your Hive";
  const d = new Date(
    +path[0]!,
    +(path[1] ?? 1) - 1,
    +(path[2] ?? 1),
    +(path[3] ?? 0),
  );
  const formats: Intl.DateTimeFormatOptions[] = [
    { year: "numeric" },
    { month: "long", ...(full ? { year: "numeric" } : {}) },
    { ...(full ? { weekday: "long", month: "long" } : {}), day: "numeric" },
    { hour: "numeric" },
  ];
  return d.toLocaleString(undefined, formats[path.length - 1]);
}
export function showsWorkCells(path: string[], byHour = false) {
  return path.length >= 4 || (path.length === 3 && !byHour);
}

export function workDetail(row: Work) {
  const time = new Date(row.date).toLocaleTimeString(undefined, {
    hour: "numeric",
    minute: "2-digit",
  });
  return [row.context, row.state.replace(/_/g, " "), time]
    .filter(Boolean)
    .join(" · ");
}

export function intervals(work: Work[], path: string[], byHour = false) {
  const leaves = showsWorkCells(path, byHour);
  const groups = new Map<string, Work[]>();
  for (const row of work) {
    const date = new Date(row.date);
    if (!Number.isFinite(date.getTime())) continue;
    const parts = datePath(date);
    if (!path.every((s, i) => parts[i] === s)) continue;
    const key = leaves ? row.id : parts[path.length]!;
    const rows = groups.get(key) ?? [];
    rows.push(row);
    groups.set(key, rows);
  }
  const newestFirst = (a: Work, b: Work) =>
    Date.parse(b.date) - Date.parse(a.date) || a.id.localeCompare(b.id);
  return [...groups]
    .map(([key, rows]) => {
      rows.sort(newestFirst);
      let status = -1;
      if (rows.some((r) => r.status === 2)) status = 2;
      else if (rows.some((r) => r.status === 1)) status = 1;
      else if (rows.every((r) => r.status === 0)) status = 0;
      return { key, rows, status };
    })
    .sort((a, b) =>
      leaves ? newestFirst(a.rows[0]!, b.rows[0]!) : b.key.localeCompare(a.key),
    );
}

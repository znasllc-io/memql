import type { Activity } from "./runtime/history";
import { useEffect, useRef, useState } from "react";
import type { Browse } from "./collection";
import type { Data } from "./scene";

export type Place = { receiptId?: string } & (
  | { type: "activity"; row: Activity }
  | { type: "time"; path: string[]; byHour?: boolean }
  | {
      type: "session";
      receiptId?: string;
      id?: string;
      run?: string;
      context?: string;
      subject?: string;
    }
  | { type: "notifications" }
  | { type: "apps"; page?: number; search?: string; finding?: boolean }
  | {
      type: "context";
      app: string;
      topic?: string;
      page?: number;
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
      app: string;
      tool: string;
      data: unknown;
      schema: Data;
      label: string;
      path: string;
    }
  | { type: "review"; id: string }
);

export interface CanvasPosition {
  hiveRow?: number;
  receipt?: { key: string; intro: number; offset: number };
}
export class Journey {
  readonly entries: Place[];
  readonly positions: CanvasPosition[] = [{}];
  index = 0;
  constructor(start: Place) {
    this.entries = [start];
  }
  push(next: Place) {
    this.entries.splice(this.index + 1, Infinity, next);
    this.positions.splice(this.index + 1, Infinity, {});
    return ++this.index;
  }
  at(i: number) {
    if (!Number.isInteger(i) || i < 0 || i >= this.entries.length) return null;
    this.index = i;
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
  return {
    place,
    canGoBack: journey.index > 0,
    position: journey.positions[journey.index]!,
    push: (next: Place) => {
      const step = journey.push(next);
      history.pushState({ canvas: id.current, step }, "");
      set(next);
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
  if (!path.length) return "Your work hive";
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
export function showsSessions(path: string[], byHour = false) {
  return path.length >= 4 || (path.length === 3 && !byHour);
}

export function workDetail(row: Work) {
  const time = new Date(row.date).toLocaleTimeString(undefined, {
    hour: "numeric",
    minute: "2-digit",
  });
  return [row.context, row.state, time].filter(Boolean).join(" · ");
}

export function intervals(work: Work[], path: string[], byHour = false) {
  const leaves = showsSessions(path, byHour);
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

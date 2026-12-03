import { useEffect, useRef, useState } from "react";
import type { Data } from "./scene";

export type Place =
  | { type: "time"; path: string[] }
  | {
      type: "session";
      id?: string;
      run?: string;
      context?: string;
      subject?: string;
    }
  | { type: "apps" | "notifications" }
  | { type: "context"; app: string }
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
  | { type: "review"; id: string };

export class Journey {
  readonly entries: Place[];
  index = 0;
  constructor(start: Place) {
    this.entries = [start];
  }
  push(next: Place) {
    this.entries.splice(this.index + 1, Infinity, next);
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
}
export function statusOf(value: string) {
  return /fail|error|wait|block|feedback|abandon/i.test(value)
    ? 2
    : /running|pend|queued|active|progress|stream/i.test(value)
      ? 1
      : 0;
}
export function timeLabel(path: string[], full = true) {
  if (!path.length) return "All work";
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
export function intervals(work: Work[], path: string[]) {
  const groups = new Map<string, Work[]>();
  for (const row of work) {
    const date = new Date(row.date);
    if (!Number.isFinite(date.getTime())) continue;
    const parts = datePath(date);
    if (!path.every((s, i) => parts[i] === s)) continue;
    const key = parts[path.length] ?? row.id;
    const rows = groups.get(key) ?? [];
    rows.push(row);
    groups.set(key, rows);
  }
  return [...groups]
    .sort(([a, ar], [b, br]) =>
      path.length === 4
        ? ar[0]!.date.localeCompare(br[0]!.date)
        : a.localeCompare(b),
    )
    .map(([key, rows]) => ({
      key,
      rows,
      status: Math.max(...rows.map((r) => r.status)),
    }));
}

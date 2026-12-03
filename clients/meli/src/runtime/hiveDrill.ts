import {
  datePath,
  hiveWeek,
  hiveWeekLabel,
  timeLabel,
  type Place,
} from "../navigation";
import type { CalendarWork } from "../calendar";

export type HiveTime = Extract<Place, { type: "time" }>;
export const depthLabels = ["Hive", "Year", "Month", "Week", "Day", "Hour"];

export function periodKey(place: HiveTime) {
  return [...place.path, ...(place.week ? ["W" + place.week] : [])].join("/");
}

export function period(key: string): HiveTime {
  const parts = key ? key.split("/") : [];
  const last = parts.at(-1);
  return last?.startsWith("W")
    ? { type: "time", path: parts.slice(0, -1), week: last.slice(1) }
    : { type: "time", path: parts };
}

export function lineage(place: HiveTime): string[] {
  const [year, month, day, hour] = place.path;
  const keys = [""];
  if (!year) return keys;
  keys.push(year);
  if (!month) return keys;
  const ym = year + "/" + month;
  keys.push(ym);
  const week = day ? hiveWeek(year, month, day) : place.week;
  if (week) keys.push(ym + "/W" + week);
  if (day) keys.push(ym + "/" + day);
  if (hour) keys.push(ym + "/" + day + "/" + hour);
  return keys;
}

export function periodValue(key: string) {
  const { path, week } = period(key);
  if (week) return hiveWeekLabel(path[0]!, path[1]!, week) + ", " + path[0];
  if (path.length < 3) return timeLabel(path);
  return periodDate(path) + (path.length === 4 ? " · " + timeLabel(path) : "");
}

export function periodDate(path: string[]) {
  return new Date(+path[0]!, +path[1]! - 1, +path[2]!).toLocaleDateString(
    undefined,
    {
      month: "short",
      day: "numeric",
      year: "numeric",
    },
  );
}

// Month summaries contain day buckets, so the same bounded read answers
// both the month and week questions. Days can be queried by hour.
export function childPeriod(place: HiveTime, part: string) {
  const { path, week } = place;
  const full = [...path, part].join("/");
  if (path.length !== 2) return full;
  const start = hiveWeek(path[0]!, path[1]!, part);
  if (week) return week === start ? full : undefined;
  return path.join("/") + "/W" + start;
}

export async function resolvePeriod(
  selected: string,
  expectedCount: number,
  buckets: (
    path: string[],
  ) => Promise<readonly { key: string; count: number }[]>,
  events: (month: string) => Promise<readonly CalendarWork[]>,
  signal: AbortSignal,
) {
  let current = selected;
  for (;;) {
    const scope = period(current);
    signal.throwIfAborted();
    if (scope.path.length >= 4) return current;
    const month =
      scope.path.length >= 2 ? scope.path.slice(0, 2).join("-") : "";
    const [work, calendar] = await Promise.all([
      buckets(scope.path),
      events(month),
    ]);
    signal.throwIfAborted();
    const children = new Map<string, number>();
    function add(part: string, count: number) {
      const child = childPeriod(scope, part);
      if (child && count)
        children.set(child, (children.get(child) ?? 0) + count);
    }
    for (const row of work) add(row.key, row.count);
    for (const row of calendar) {
      if (row.workId || row.state !== "scheduled" || row.status !== 3) continue;
      const path = datePath(new Date(row.date));
      if (scope.path.every((part, i) => path[i] === part))
        add(path[scope.path.length]!, 1);
    }
    if (children.size !== 1) return current;
    const [child, count] = children.entries().next().value!;
    // A change to the selected set during discovery deserves its own stop.
    if (count !== expectedCount) return current;
    current = child;
  }
}

import {
  localDay,
  monthGridDays,
  weekLabels,
  type CalendarWork,
} from "./calendar";
import { datePath, hiveWeek, timeLabel, type Place } from "./navigation";
import type { Entry } from "./Canvas";

type TimePlace = Extract<Place, { type: "time" }>;
type Action = { label: string; invoke: () => void };
type Tile = {
  key: string;
  title: string;
  label: string;
  count?: number;
  complete: boolean;
  current: boolean;
  open: () => void;
};
export interface PeriodGrid {
  cells: Tile[];
  columns: number;
  offset?: number;
  weekdays?: boolean;
  adjacent?: { previous: Action; next: Action };
}
type CalendarMarks = {
  work: readonly { key: string; count: number }[];
  events: readonly CalendarWork[];
  workAllowed: boolean;
  workKnown: boolean;
  eventsKnown: (start: Date, end: Date) => boolean;
};

// A work timestamp and its linked appointment count once inside each period.
// Events span their half-open interval, including midnight and DST boundaries.
function calendarCount(
  start: Date,
  end: Date,
  part: string,
  data: CalendarMarks,
) {
  const appointments = new Set<string>();
  for (const row of data.events) {
    const from = Date.parse(row.date);
    const until = row.endsAt ? Date.parse(row.endsAt) : from;
    if (from >= +end || (until > from ? until <= +start : from < +start))
      continue;
    if (row.workId && row.workDate && data.workAllowed) {
      const work = Date.parse(row.workDate);
      if (work >= +start && work < +end) continue;
    }
    appointments.add(row.workId || row.id);
  }
  return (
    (data.work.find((bucket) => bucket.key === part)?.count ?? 0) +
    appointments.size
  );
}

export function periodCalendar(
  place: TimePlace,
  data: CalendarMarks,
  select: (path: string[], week?: string) => void,
  now = new Date(),
): Entry {
  const [year, month, day] = place.path;
  const cells: Tile[] = [];
  function tile(start: Date, end: Date, path: string[], title: string) {
    const part = path.at(-1)!;
    const count = calendarCount(start, end, part, data);
    const complete = data.workKnown && data.eventsKnown(start, end);
    const humanLabel =
      path.length === 3
        ? start.toLocaleDateString(undefined, {
            weekday: "long",
            day: "numeric",
            month: "long",
            year: "numeric",
          })
        : path.length === 4
          ? start.toLocaleString(undefined, {
              month: "short",
              day: "numeric",
              hour: "numeric",
            })
          : timeLabel(path);
    cells.push({
      key: path.join("/"),
      title,
      label: humanLabel,
      count: count || complete ? count : undefined,
      complete,
      current: +now >= +start && +now < +end,
      open: () => select(path),
    });
  }
  const stepUnit = place.week ? "week" : day ? "day" : month ? "month" : "year";
  function step(direction: 1 | -1) {
    const date = new Date(
      +(year ?? 0),
      +(month ?? 1) - 1,
      +(place.week ?? day ?? 1),
    );
    switch (stepUnit) {
      case "year":
        date.setFullYear(date.getFullYear() + direction);
        break;
      case "month":
        date.setMonth(date.getMonth() + direction);
        break;
      case "day":
        date.setDate(date.getDate() + direction);
        break;
      case "week":
        do {
          date.setDate(date.getDate() + direction);
        } while (
          date.getMonth() === +month! - 1 &&
          hiveWeek(year!, month!, String(date.getDate())) === place.week
        );
        break;
    }
    const next = datePath(date);
    return () =>
      select(
        next.slice(0, place.path.length),
        place.week ? hiveWeek(next[0]!, next[1]!, next[2]!) : undefined,
      );
  }
  const adjacent = year
    ? {
        previous: { label: "Previous " + stepUnit, invoke: step(-1) },
        next: { label: "Next " + stepUnit, invoke: step(1) },
      }
    : undefined;
  if (!year) {
    const years = new Set([
      now.getFullYear() - 1,
      now.getFullYear(),
      now.getFullYear() + 1,
    ]);
    for (const row of data.work) {
      const n = Number(row.key);
      if (Number.isInteger(n) && n >= 1 && n <= 9999) years.add(n);
    }
    for (const row of data.events) years.add(new Date(row.date).getFullYear());
    for (const value of [...years].sort((a, b) => b - a)) {
      tile(
        new Date(value, 0, 1),
        new Date(value + 1, 0, 1),
        [String(value)],
        String(value),
      );
    }
    return { title: "Years", periodGrid: { cells, columns: 4 } };
  }
  if (!month) {
    for (let i = 0; i < 12; i++) {
      const start = new Date(+year, i, 1);
      tile(
        start,
        new Date(+year, i + 1, 1),
        datePath(start).slice(0, 2),
        start.toLocaleString(undefined, { month: "short" }),
      );
    }
    return { title: year, periodGrid: { cells, columns: 4, adjacent } };
  }
  if (!day) {
    const grid = monthGridDays(year + "-" + month);
    for (const key of grid.days) {
      const start = localDay(key),
        end = new Date(start);
      end.setDate(start.getDate() + 1);
      const path = datePath(start).slice(0, 3);
      if (place.week && hiveWeek(year, month, path[2]!) !== place.week)
        continue;
      tile(start, end, path, String(start.getDate()));
    }
    const offset = cells.length
      ? (localDay(cells[0]!.key.replaceAll("/", "-")).getDay() + 6) % 7
      : 0;
    return {
      title: timeLabel(place.path),
      periodGrid: { cells, columns: 7, offset, weekdays: true, adjacent },
    };
  }
  for (let h = 0; h < 24; h++) {
    const start = new Date(+year, +month - 1, +day, h),
      end = new Date(+year, +month - 1, +day, h + 1);
    if (start.getHours() !== h) continue;
    tile(
      start,
      end,
      datePath(start),
      start.toLocaleTimeString(undefined, { hour: "numeric" }),
    );
  }
  return {
    title: timeLabel(place.path),
    periodGrid: { cells, columns: 6, adjacent },
  };
}

export function drawPeriodGrid(
  c: CanvasRenderingContext2D,
  grid: PeriodGrid,
  box: { x: number; y: number; w: number; top: number; bottom: number },
  color: {
    fg: string;
    muted: string;
    line: string;
    panel: string;
    accent: string;
  },
  hit: (action: Action, x: number, y: number, w: number, h: number) => void,
) {
  const columns = grid.weekdays
    ? 7
    : Math.max(1, Math.min(grid.columns, Math.floor(box.w / 75)));
  const width = Math.min(840, box.w),
    left = box.x + (box.w - width) / 2,
    cw = width / columns;
  const pitch = grid.weekdays ? Math.max(46, Math.min(66, cw * 0.78)) : 66;
  const navHeight = grid.adjacent ? 44 : 0;
  const body = box.y + navHeight + (grid.weekdays ? 25 : 0),
    offset = grid.offset ?? 0;
  c.save();
  c.textBaseline = "middle";
  c.textAlign = "left";
  if (grid.adjacent) {
    c.fillStyle = color.muted;
    c.font = "520 12px Inter, system-ui, sans-serif";
    const clippedTop = Math.max(box.y, box.top),
      clippedEnd = Math.min(box.y + navHeight, box.bottom);
    for (const [action, right] of [
      [grid.adjacent.previous, false],
      [grid.adjacent.next, true],
    ] as const) {
      const label = right ? action.label + "  ›" : "‹  " + action.label;
      c.textAlign = right ? "right" : "left";
      c.fillText(
        label,
        left + (right ? width - 5 : 5),
        box.y + 20,
        width * 0.5 - 8,
      );
      if (clippedEnd > clippedTop) {
        const hitWidth = Math.min(width / 2, c.measureText(label).width + 22);
        hit(
          action,
          right ? left + width - hitWidth : left,
          clippedTop,
          hitWidth,
          clippedEnd - clippedTop,
        );
      }
    }
    c.textAlign = "left";
  }
  if (grid.weekdays) {
    c.fillStyle = color.muted;
    c.font = "500 12px Inter, system-ui, sans-serif";
    weekLabels.forEach((label, i) =>
      c.fillText(label, left + i * cw + 5, box.y + navHeight + 11, cw - 8),
    );
  }
  grid.cells.forEach((cell, i) => {
    const pos = offset + i;
    const x = left + (pos % columns) * cw,
      y = body + Math.floor(pos / columns) * pitch;
    const minY = Math.max(y, box.top),
      maxY = Math.min(y + pitch, box.bottom);
    if (maxY <= minY) return;
    if (cell.current) {
      c.fillStyle = color.panel;
      c.strokeStyle = color.line;
      c.lineWidth = 1;
      c.beginPath();
      c.roundRect(x + 1, y + 2, Math.max(1, cw - 3), pitch - 5, 8);
      c.fill();
      c.stroke();
    }
    const inset = grid.weekdays ? 6 : 10;
    c.fillStyle = color.fg;
    c.font =
      (cell.current ? "620 " : "480 ") +
      (cw < 55 ? 15 : 18) +
      "px Inter, system-ui, sans-serif";
    c.fillText(cell.title, x + inset, y + pitch * 0.35, cw - inset - 3);
    if (cell.count || !cell.complete) {
      c.fillStyle = cell.count ? color.accent : color.muted;
      if (cell.count) {
        c.beginPath();
        c.arc(x + inset + 2.5, y + pitch * 0.71, 2.5, 0, Math.PI * 2);
        c.fill();
      }
      c.font = "500 11px Inter, system-ui, sans-serif";
      c.fillStyle = color.muted;
      c.fillText(
        cell.count
          ? cell.count.toLocaleString() + (cell.complete ? "" : "+")
          : "…",
        x + inset + (cell.count ? 10 : 0),
        y + pitch * 0.71,
        cw - inset - 10,
      );
    }
    const description =
      cell.complete || cell.count
        ? (cell.complete ? "" : "At least ") +
          (cell.count ?? 0) +
          " work " +
          (cell.count === 1 ? "item" : "items")
        : "Open to see work";
    hit(
      { label: cell.label + " · " + description, invoke: cell.open },
      x,
      minY,
      cw,
      maxY - minY,
    );
  });
  c.restore();
  return (
    body - box.y + Math.ceil((offset + grid.cells.length) / columns) * pitch + 8
  );
}

export function calendarBranch(
  place: TimePlace,
  remembered: string[] | undefined,
  now = new Date(),
) {
  const previous = remembered
    ?.at(-1)
    ?.split("/")
    .filter((part) => !part.startsWith("W"));
  const anchor = datePath(now);
  const branch = [...place.path];
  for (let i = branch.length; i < 4; i++) {
    const compatible = (candidate: string[] | undefined) =>
      candidate &&
      branch.every((part, index) => candidate[index] === part) &&
      candidate[i];
    const value =
      compatible(previous) || compatible(anchor) || (i === 3 ? "00" : "01");
    branch.push(value);
    if (
      i === 2 &&
      place.week &&
      hiveWeek(branch[0]!, branch[1]!, value) !== place.week
    )
      branch[2] = place.week;
  }
  return branch;
}

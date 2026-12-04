import type { Plot } from "./hiveCamera";

export interface WorkWindow {
  key: string;
  count: number;
  perPage: number;
  from: number;
  to: number;
  rail: Plot;
}

export function workRangeText(page: number, perPage: number, count: number) {
  const first = page * perPage + 1;
  const last = Math.min(first + perPage - 1, count);
  return (first === last ? String(first) : first + "–" + last) + " of " + count;
}

export const workRailInset = 10;
export function drawWorkPosition(
  c: CanvasRenderingContext2D,
  window: WorkWindow,
  preview: number | null,
  focused: boolean,
  track: string,
  ink: string,
) {
  const { rail, count, perPage, from } = window;
  const pages = Math.ceil(count / perPage);
  drawScrollPosition(c, rail, (preview ?? Math.floor(from / perPage)) / (pages - 1), pages, focused, track, ink);
}

export function drawScrollPosition(c: CanvasRenderingContext2D, rail: Plot, ratio: number, positions: number,
  focused: boolean, track: string, ink: string) {
  const end = positions - 1;
  if (end < 1) return;
  const x = rail.x + rail.w / 2;
  const top = rail.y + workRailInset,
    length = rail.h - 2 * workRailInset;
  const y = top + length * ratio;
  c.save();
  c.lineWidth = 1;
  c.strokeStyle = track;
  c.beginPath();
  c.moveTo(x, top);
  c.lineTo(x, top + length);
  c.stroke();
  const ticks = Math.min(6, positions);
  for (let i = 0; i < ticks; i++) {
    c.beginPath();
    c.arc(x, top + (length * i) / (ticks - 1), 2, 0, Math.PI * 2);
    c.fillStyle = track;
    c.fill();
  }
  c.beginPath();
  c.arc(x, y, 4, 0, Math.PI * 2);
  c.fillStyle = ink;
  c.fill();
  if (focused) {
    c.beginPath();
    c.arc(x, y, 8, 0, Math.PI * 2);
    c.strokeStyle = ink;
    c.stroke();
  }
  c.restore();
}


export function leftScrollTrack(left: number, top: number, height: number, preferred = 180): Plot {
  const h = Math.max(1, Math.min(height, preferred));
  return { x: Math.max(0, left - 44), y: top + (height - h) / 2, w: 44, h };
}

import {
  hiveElevation,
  hiveProjection,
  layoutHive,
  type HivePoint,
} from "./hiveGeometry.js";
import { hiveAngle } from "./hiveViewport";

type Point = { x: number; y: number };

// These positions are drawing geometry only. Slot zero is the starting place.
function projectedGuide() {
  const layout = layoutHive(
    Array.from({ length: 19 }, (_, i) => ({
      key: "guide-" + i,
      hiveKind: "cell",
      status: -1,
    })),
  );
  const project = hiveProjection(
    { centerX: 0, centerY: 0, scale: 1 },
    hiveAngle,
    -hiveElevation,
  );
  function point([x, y, z]: HivePoint) {
    return project(x, y, z * 0.55);
  }
  const cells = layout.cells.map((cell) => ({
    top: cell.top.map(point),
    base: cell.base.map(point),
    inner: cell.inner.map(point),
    center: point(cell.center),
  }));
  const core = cells[0]!;
  const vertices = cells.flatMap((cell) => [...cell.top, ...cell.base]);
  const rx = Math.max(...vertices.map((p) => Math.abs(p.x - core.center.x)));
  const ry = Math.max(...vertices.map((p) => Math.abs(p.y - core.center.y)));
  const footprint = [...core.base, ...core.top];
  const coreWidth =
    Math.max(...footprint.map((p) => p.x)) -
    Math.min(...footprint.map((p) => p.x));
  const coreHeight =
    Math.max(...footprint.map((p) => p.y)) -
    Math.min(...footprint.map((p) => p.y));
  return { cells, core, rx, ry, coreWidth, coreHeight };
}
let guide: ReturnType<typeof projectedGuide>;
function placement(w: number, h: number) {
  guide ??= projectedGuide();
  const { core, rx, ry, coreWidth, coreHeight } = guide;
  const fit = Math.min((w - 5) / (2 * rx), (h - 8) / (2 * ry));
  // On short displays let the outer construction lines fall outside the art
  // before reducing the central touch target.
  const scale = Math.max(
    0,
    Math.min(
      Math.max(fit, 46 / Math.min(coreWidth, coreHeight)),
      (h - 5) / coreHeight,
      (w - 4) / coreWidth,
    ),
  );
  const px = w / 2 - scale * core.center.x,
    py = h / 2 - scale * core.center.y;
  return {
    scale,
    at: (p: Point): Point => ({ x: px + p.x * scale, y: py + p.y * scale }),
  };
}

function rise(scale: number) {
  return Math.min(5, scale * 0.022);
}
function raised(p: Point, lift: number): Point {
  return { x: p.x + lift * 0.12, y: p.y - lift };
}
function cross(a: Point, b: Point, c: Point) {
  return (b.x - a.x) * (c.y - a.y) - (b.y - a.y) * (c.x - a.x);
}

// The hit area is shared by both poses so a hover near an edge stays stable.
export function firstCellOutline(w: number, h: number): Point[] {
  const { at, scale } = placement(w, h),
    core = guide.core;
  const top = core.top.map(at),
    points = [
      ...core.base.map(at),
      ...top,
      ...top.map((p) => raised(p, rise(scale))),
    ];
  points.sort((a, b) => a.x - b.x || a.y - b.y);
  function chain(sorted: Point[]) {
    const result: Point[] = [];
    for (const p of sorted) {
      while (
        result.length >= 2 &&
        cross(result[result.length - 2]!, result[result.length - 1]!, p) <= 0
      )
        result.pop();
      result.push(p);
    }
    result.pop();
    return result;
  }
  return [...chain(points), ...chain(points.reverse())];
}

function path(ctx: CanvasRenderingContext2D, points: Point[], close = true) {
  ctx.beginPath();
  ctx.moveTo(points[0]!.x, points[0]!.y);
  for (let i = 1; i < points.length; i++)
    ctx.lineTo(points[i]!.x, points[i]!.y);
  if (close) ctx.closePath();
}
function between(a: Point, b: Point, k: number): Point {
  return { x: a.x + (b.x - a.x) * k, y: a.y + (b.y - a.y) * k };
}

export function drawEmptyHive(
  ctx: CanvasRenderingContext2D,
  w: number,
  h: number,
  dark: boolean,
  emphasized: boolean,
  reducedMotion = false,
): void {
  if (w < 1 || h < 1) return;
  const { scale, at } = placement(w, h);
  ctx.save();
  ctx.beginPath();
  ctx.rect(0, 0, w, h);
  ctx.clip();
  ctx.lineJoin = "round";
  ctx.lineCap = "round";
  ctx.strokeStyle = dark ? "#b8b0a0" : "#6c6155";
  for (let i = guide.cells.length - 1; i > 0; i--) {
    const cell = guide.cells[i]!,
      outer = i > 6;
    const top = cell.top.map(at),
      base = cell.base.map(at);
    for (let j = 0; j < 6; j++) {
      // Intact seams near the starter cell, disappearing strokes on the
      // periphery. A few short returns expose the depth of the empty lattice.
      const pattern = (i * 5 + j * 3) % 11,
        next = (j + 1) % 6;
      if (outer && pattern < 3) continue;
      const a = top[j]!,
        b = top[next]!;
      const mid = between(a, b, 0.5);
      const d = Math.max(
        Math.abs((mid.x - w / 2) / (w / 2)),
        Math.abs((mid.y - h / 2) / (h / 2)),
      );
      const fade = Math.min(1, Math.max(0, (1 - d) * 4));
      const opacity = (outer ? 0.32 : 0.55) * fade;
      ctx.globalAlpha = opacity;
      ctx.lineWidth = outer ? 0.9 : 1.15;
      if ((outer && pattern === 4) || (!outer && pattern === 8)) {
        ctx.setLineDash([3, 4.2]);
        path(ctx, [a, b], false);
        ctx.stroke();
        ctx.setLineDash([]);
      } else {
        path(ctx, [outer && pattern === 3 ? between(a, b, 0.53) : a, b], false);
        ctx.stroke();
      }
      if ((j === 4 || j === 5) && pattern > 4) {
        ctx.globalAlpha = opacity * 0.51;
        path(
          ctx,
          [a, base[j]!, between(base[j]!, base[next]!, outer ? 0.33 : 0.7)],
          false,
        );
        ctx.stroke();
      }
    }
  }
  ctx.globalAlpha = 1;
  const core = guide.core;
  const lift = emphasized && !reducedMotion ? rise(scale) : 0;
  const top = core.top.map((p) => raised(at(p), lift)),
    inner = core.inner.map((p) => raised(at(p), lift)),
    base = core.base.map(at);
  const order = top
    .map((a, i) => ({ i, depth: (a.y + top[(i + 1) % 6]!.y) / 2 }))
    .sort((a, b) => a.depth - b.depth);
  const sides = dark
    ? ["#4d4840", "#4c473e", "#5a5246", "#776b59", "#6a6254", "#544f44"]
    : ["#81776a", "#8a8072", "#80786b", "#61594f", "#504a43", "#756c5f"];
  for (const { i } of order) {
    const j = (i + 1) % 6;
    path(ctx, [top[i]!, top[j]!, base[j]!, base[i]!]);
    ctx.fillStyle = sides[i]!;
    ctx.fill();
  }

  // The same six bevel facets and inset face as a work cell, with neutral
  // graphite and paper so the empty illustration carries no execution status.
  const rims = dark
    ? ["#c1b6a4", "#d7cbbb", "#c8bdad", "#9f9585", "#8d8476", "#afa493"]
    : ["#c4b8a6", "#ded4c2", "#eee7da", "#c2b7a6", "#aba18f", "#bbb09d"];
  path(ctx, top);
  ctx.fillStyle = rims[0]!;
  ctx.fill();
  for (let i = 0; i < 6; i++) {
    const j = (i + 1) % 6;
    path(ctx, [top[i]!, top[j]!, inner[j]!, inner[i]!]);
    ctx.fillStyle = rims[i]!;
    ctx.fill();
  }
  path(ctx, inner);
  const ink = ctx.createLinearGradient(
    inner[2]!.x,
    inner[2]!.y,
    inner[5]!.x,
    inner[5]!.y,
  );
  ink.addColorStop(0, dark ? (emphasized ? "#5e574b" : "#4b463d") : "#e8e0d1");
  ink.addColorStop(1, dark ? "#37342f" : emphasized ? "#c4b9a4" : "#cfc4b3");
  ctx.fillStyle = ink;
  ctx.fill();
  ctx.strokeStyle = dark ? "#514b40" : "#766d60";
  ctx.lineWidth = 0.9;
  ctx.stroke();
  path(ctx, top);
  ctx.strokeStyle = dark
    ? emphasized
      ? "#f5efdf"
      : "#ded5c5"
    : emphasized
      ? "#352f28"
      : "#544c40";
  ctx.lineWidth = emphasized ? 1.9 : 1.35;
  ctx.stroke();
  ctx.restore();
}

import {
  hiveElevation,
  hiveProjection,
  projectedBounds,
  type HiveLayout,
} from "./hiveGeometry.js";
import type { Camera } from "./graphics.js";
import type { Plot } from "./hiveCamera";
export const hiveAngle = -0.14;

function emptyBounds() {
  return { left: Infinity, right: -Infinity, top: Infinity, bottom: -Infinity };
}
type Extent = ReturnType<typeof emptyBounds>;
const frames = new WeakMap<
  HiveLayout,
  { angle: number; elevation: number; all: Extent; active: Extent }
>();

function include(
  bounds: Extent,
  left: number,
  right: number,
  top: number,
  bottom: number,
) {
  bounds.left = Math.min(bounds.left, left);
  bounds.right = Math.max(bounds.right, right);
  bounds.top = Math.min(bounds.top, top);
  bounds.bottom = Math.max(bounds.bottom, bottom);
}

function boundsOf(layout: HiveLayout, angle: number, elevation: number) {
  let saved = frames.get(layout);
  if (saved?.angle === angle && saved.elevation === elevation) return saved;
  const all = emptyBounds(),
    active = emptyBounds();
  const camera = { centerX: 0, centerY: 0, scale: 1 };
  const project = hiveProjection(camera, angle, elevation);
  if (layout.cells.length <= 64) {
    for (const cell of layout.cells) {
      for (const vertex of [...cell.top, ...cell.base]) {
        const p = project(...vertex);
        include(all, p.x, p.x, p.y, p.y);
        if (!cell.outline) include(active, p.x, p.x, p.y, p.y);
      }
    }
  } else {
    for (const tile of layout.tiles) {
      const b = projectedBounds(tile.bounds, project);
      include(all, b.left, b.right, b.top, b.bottom);
      if (!tile.outline) include(active, b.left, b.right, b.top, b.bottom);
    }
  }
  saved = {
    angle,
    elevation,
    all,
    active: Number.isFinite(active.left) ? active : all,
  };
  frames.set(layout, saved);
  return saved;
}

export function fitHive(
  layout: HiveLayout,
  x: number,
  y: number,
  width: number,
  height: number,
  angle = hiveAngle,
  elevation = hiveElevation,
): Camera {
  const centered = {
    centerX: x + width / 2,
    centerY: y + height / 2,
    scale: 1,
  };
  if (!layout.cells.length) return centered;
  const {
    all: { left, right, top, bottom },
    active,
  } = boundsOf(layout, angle, elevation);
  const scale = Math.max(
    1,
    Math.min(
      width / Math.max(0.15, right - left),
      height / Math.max(0.15, bottom - top),
    ),
  );
  // Use the spare space on either axis to center the selected period while
  // keeping the outline of the entire account in the viewport.
  const center = (desired: number, low: number, high: number) =>
    Math.max(low, Math.min(high, desired));
  return {
    centerX: center(
      centered.centerX - ((active.left + active.right) * scale) / 2,
      x - left * scale,
      x + width - right * scale,
    ),
    centerY: center(
      centered.centerY - ((active.top + active.bottom) * scale) / 2,
      y - top * scale,
      y + height - bottom * scale,
    ),
    scale,
  };
}

export function hivePanes(
  screenWidth: number,
  margin: number,
  top: number,
  bottom: number,
  entryCount: number,
): { list: Plot; model: Plot } {
  const width = Math.max(0, screenWidth - margin * 2);
  const height = Math.max(0, bottom - top);
  // A phone needs enough room to wrap a work title, while a wide desktop
  // benefits more from extra model space than from a very long text line.
  const listWidth = entryCount
    ? Math.round(Math.min(360, width * 0.43, Math.max(158, width * 0.3)))
    : 0;
  const gap = entryCount ? Math.min(48, Math.max(10, width * 0.035)) : 0;
  const modelX = margin + listWidth + gap;
  return {
    list: { x: margin, y: top, w: listWidth, h: height },
    model: {
      x: modelX,
      y: top,
      w: Math.max(0, width - listWidth - gap),
      h: height,
    },
  };
}

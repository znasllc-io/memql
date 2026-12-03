import {
  projectHive,
  hiveProjection,
  projectedBounds,
  type HiveLayout,
} from "./hiveGeometry.js";
import type { Camera } from "./graphics.js";
export const hiveAngle = -0.14;

const frames = new WeakMap<
  HiveLayout,
  { left: number; right: number; bottom: number; top: number }
>();
function boundsOf(layout: HiveLayout) {
  let saved = frames.get(layout);
  if (saved) return saved;
  let left = Infinity,
    right = -Infinity,
    top = Infinity,
    bottom = -Infinity;
  const camera = { centerX: 0, centerY: 0, scale: 1 };
  if (layout.cells.length <= 64) {
    // Tight framing matters when only one comb is on screen.
    for (const cell of projectHive(layout, camera, hiveAngle).cells) {
      for (const p of [...cell.polygon, ...cell.base]) {
        left = Math.min(left, p.x);
        right = Math.max(right, p.x);
        top = Math.min(top, p.y);
        bottom = Math.max(bottom, p.y);
      }
    }
  } else {
    const project = hiveProjection(camera, hiveAngle);
    for (const tile of layout.tiles) {
      const b = projectedBounds(tile.bounds, project);
      left = Math.min(left, b.left);
      right = Math.max(right, b.right);
      top = Math.min(top, b.top);
      bottom = Math.max(bottom, b.bottom);
    }
  }
  saved = { left, right, top, bottom };
  frames.set(layout, saved);
  return saved;
}

export function fitHive(
  layout: HiveLayout,
  x: number,
  y: number,
  width: number,
  height: number,
): Camera {
  const centered = {
    centerX: x + width / 2,
    centerY: y + height / 2,
    scale: 1,
  };
  if (!layout.cells.length) return centered;
  const { left, right, top, bottom } = boundsOf(layout);
  const scale = Math.max(
    1,
    Math.min(
      width / Math.max(0.15, right - left),
      height / Math.max(0.15, bottom - top),
    ),
  );
  return {
    centerX: centered.centerX - ((left + right) * scale) / 2,
    centerY: centered.centerY - ((top + bottom) * scale) / 2,
    scale,
  };
}

import { projectHive, type HiveLayout } from "./hiveGeometry.js";
import type { Camera } from "./graphics.js";
export const hiveAngle = -0.14;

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
  const unit = projectHive(
    layout,
    { centerX: 0, centerY: 0, scale: 1 },
    hiveAngle,
  );
  let left = Infinity,
    right = -Infinity,
    top = Infinity,
    bottom = -Infinity;
  for (const cell of unit.cells) {
    for (const ring of [cell.polygon, cell.base])
      for (const p of ring) {
        left = Math.min(left, p.x);
        right = Math.max(right, p.x);
        top = Math.min(top, p.y);
        bottom = Math.max(bottom, p.y);
      }
  }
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

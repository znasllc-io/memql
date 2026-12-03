import { expect, it } from "vitest";
import {
  hiveProjection,
  layoutHive,
  pickHive,
  pickHiveAt,
  projectHive,
} from "../src/hiveGeometry.js";
import { fitHive } from "../src/hiveViewport";
import { firstCellOutline } from "../src/emptyHive";

it("picks the visible face after orbit and pan using the same depth as the drawn work cells", () => {
  const layout = layoutHive(
    Array.from({ length: 89 }, (_, i) => ({
      key: "work-" + i,
      hiveKind: "cell",
      status: i % 4,
    })),
  );
  const fitted = fitHive(layout, 16, 32, 960, 440);
  const camera = {
    centerX: fitted.centerX + 41,
    centerY: fitted.centerY - 23,
    scale: fitted.scale * 1.75,
  };
  for (const [angle, elevation] of [
    [0.35, 0.54],
    [-1.5, -0.62],
    [2.79, 0.95],
  ] as const) {
    const reference = projectHive(layout, camera, angle, elevation);
    for (const cell of reference.cells.filter((_, index) => index % 4 === 0)) {
      const { x, y } = cell.center;
      expect(pickHiveAt(layout, camera, angle, elevation, x, y)?.memberId).toBe(
        pickHive(reference.cells, x, y)?.memberId,
      );
    }
  }
  expect(pickHiveAt(layout, camera, 0, 0.5, -5000, -5000)).toBeNull();
});

it("indexes every actual work cell in a large Hive", () => {
  const count = 12288;
  const layout = layoutHive(
    Array.from({ length: count }, (_, i) => ({
      key: "work-" + i,
      hiveKind: "cell",
      status: 1,
    })),
  );
  expect(layout.cells).toHaveLength(count);
  expect(layout.tiles.length).toBeLessThan(count / 10);
  const last = layout.cells[count - 1]!,
    camera = { centerX: 400, centerY: 200, scale: 5000 };
  const p = hiveProjection(camera, 0, 0)(...last.center);
  expect(pickHiveAt(layout, camera, 0, 0, p.x, p.y)?.memberId).toBe(
    last.memberId,
  );
});

it("limits the empty Hive's touch target to the solid cell on desktop and phone", () => {
  for (const [w, h] of [
    [524, 280],
    [352, 242],
    [282, 194],
  ] as const) {
    const outline = firstCellOutline(w, h);
    const xs = outline.map((p) => p.x),
      ys = outline.map((p) => p.y);
    const left = Math.min(...xs),
      top = Math.min(...ys);
    const width = Math.max(...xs) - left,
      height = Math.max(...ys) - top;
    expect(width).toBeGreaterThanOrEqual(44);
    expect(height).toBeGreaterThanOrEqual(44);
    expect(width).toBeLessThan(w / 3);
    expect(height).toBeLessThan(h / 2);

    // The convex silhouette contains the art's center and excludes its own
    // bounding-box corner, where a rectangular button would receive stray hits.
    function contains(x: number, y: number) {
      return outline.every((p, i) => {
        const q = outline[(i + 1) % outline.length]!;
        return (q.x - p.x) * (y - p.y) >= (q.y - p.y) * (x - p.x);
      });
    }
    expect(contains(w / 2, h / 2)).toBe(true);
    expect(contains(left + 1, top + 1)).toBe(false);
  }
});

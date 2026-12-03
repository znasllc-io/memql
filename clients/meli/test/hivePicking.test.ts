import { expect, it } from "vitest";
import {
  hiveProjection,
  layoutHive,
  pickHive,
  pickHiveAt,
  projectHive,
} from "../src/hiveGeometry.js";
import { fitHive } from "../src/hiveViewport";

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

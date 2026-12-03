import { expect, it } from "vitest";
import { hiveProjection, layoutHive } from "../src/hiveGeometry.js";
import { fitHive } from "../src/hiveViewport";
import { Journey } from "../src/navigation";

it.each([6, 128])(
  "fits the complete outline around a focused work region with %i cells",
  (count) => {
    const layout = layoutHive(
      Array.from({ length: count }, (_, i) => ({
        key: "work-" + i,
        region: "2026",
        group: i < 2 ? "2026/11" : "2026/12",
        outline: i >= 2,
        status: 1,
        hiveKind: "cell" as const,
      })),
    );
    const angle = 0.7,
      elevation = 0.35;
    const camera = fitHive(layout, 20, 42, 680, 340, angle, elevation);
    const project = hiveProjection(camera, angle, elevation);
    for (const cell of layout.cells) {
      for (const vertex of [...cell.top, ...cell.base]) {
        const { x, y } = project(...vertex);
        expect(x).toBeGreaterThanOrEqual(20 - 0.001);
        expect(x).toBeLessThanOrEqual(700 + 0.001);
        expect(y).toBeGreaterThanOrEqual(42 - 0.001);
        expect(y).toBeLessThanOrEqual(382 + 0.001);
      }
    }
  },
);

it("keeps the Hive's orientation when entering a period and restores the original view on Back", () => {
  const journey = new Journey({ type: "time", path: [] });
  const orbit = { angle: 0.7, elevation: 0.35, zoom: 3, panX: 0.1, panY: -0.2 };
  journey.positions[0]!.hiveCamera = orbit;
  journey.push({ type: "time", path: ["2026"] });
  expect(journey.positions[1]!.hiveCamera).toEqual({
    ...orbit,
    zoom: 1,
    panX: 0,
    panY: 0,
  });
  journey.at(0);
  expect(journey.positions[0]!.hiveCamera).toEqual(orbit);
});

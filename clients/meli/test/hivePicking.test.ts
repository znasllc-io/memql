import { expect, it } from "vitest";
import {
  createHiveLayoutCache,
  hiveProjection,
  layoutHive,
  pickHive,
  pickHiveAt,
  projectHive,
} from "../src/hiveGeometry.js";
import { fitHive } from "../src/hiveViewport";
import { firstCellOutline } from "../src/emptyHive";

it("reuses the mesh for identical work and relabels equal groups without uploading new tiles", () => {
  const getLayout = createHiveLayoutCache();
  const work = ["a", "b", "c"].map((key, order) => ({
    key,
    order,
    region: "2026",
    group: "2026",
    status: 1,
    hiveKind: "cell" as const,
  }));
  const overview = getLayout(work);
  expect(getLayout(work.map((cell) => ({ ...cell })))).toBe(overview);
  const month = work.map((cell) => ({ ...cell, group: "2026/12" }));
  const renamed = getLayout(month);
  expect(renamed.tiles).toBe(overview.tiles);
  expect(renamed.groups.get("2026/12")).toBe(1);
  expect(renamed.groups.has("2026")).toBe(false);
  const split = getLayout(
    month.map((cell, i) => ({ ...cell, group: i ? "later" : "earlier" })),
  );
  expect(split.tiles).not.toBe(renamed.tiles);
  expect(split.groups.size).toBe(2);
  const filtered = getLayout(
    month.map((cell, i) => ({ ...cell, outline: i !== 0 })),
  );
  expect(filtered.cells.filter((cell) => !cell.outline)).toHaveLength(1);
});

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

it("forms edge-connected period regions from interleaved work while preserving identity and status", () => {
  const count = 12288,
    periods = 31;
  const items = Array.from({ length: count }, (_, i) => ({
    key: "work/" + i,
    group: "2026/12/" + String((i % periods) + 1).padStart(2, "0"),
    hiveKind: "cell" as const,
    status: i % 4,
  }));
  const layout = layoutHive(items);
  expect(layout.groups.size).toBe(periods);
  expect(layout.tiles.length).toBeLessThan(count / 10);
  const sections = new Map<number, Set<string>>();
  for (const cell of layout.cells) {
    const row = Math.round(((cell.y / cell.radius) * 2) / Math.sqrt(3));
    const col = Math.round(cell.x / cell.radius - row / 2);
    const group = layout.groups.get(items[cell.bucket]!.group)!;
    if (!sections.has(group)) sections.set(group, new Set());
    sections.get(group)!.add(col + "/" + row);
    if (
      cell.groupIndex !== group ||
      cell.memberId !== items[cell.bucket]!.key ||
      cell.status !== items[cell.bucket]!.status
    )
      throw new Error("Work identity changed inside its region");
  }
  expect(layout.cells.some((cell) => cell.border !== 0)).toBe(true);
  const neighbors = [
    [0, 1],
    [-1, 1],
    [-1, 0],
    [0, -1],
    [1, -1],
    [1, 0],
  ] as const;
  for (const cells of sections.values()) {
    const first = cells.values().next().value!;
    const queue = [first];
    cells.delete(first);
    while (queue.length) {
      const [q, r] = queue.pop()!.split("/").map(Number);
      for (const [dq, dr] of neighbors) {
        const key = q! + dq + "/" + (r! + dr);
        if (cells.delete(key)) queue.push(key);
      }
    }
    expect(cells.size).toBe(0);
  }
  const camera = { centerX: 300, centerY: 190, scale: 5100 };
  for (const index of [31, 1517, 9778]) {
    const cell = layout.cells[index]!;
    const p = hiveProjection(camera, 0.1, -0.15)(...cell.center);
    const picked = pickHiveAt(layout, camera, 0.1, -0.15, p.x, p.y);
    expect(picked?.memberId).toBe(cell.memberId);
    expect(picked?.groupIndex).toBe(cell.groupIndex);
  }
});

it("preserves the same connected cells and picks only solid work through time focus", () => {
  const items = Array.from({ length: 156 }, (_, order) => ({
    key: "work/" + order,
    hiveKind: "cell" as const,
    region: order < 100 ? "2026" : "2027",
    group: order < 100 ? "2026" : "2027",
    order,
    status: order % 4,
  }));
  const root = layoutHive(items);
  const focus = layoutHive(
    items
      .map((item) => ({
        ...item,
        group: item.order < 51 ? "2026/12/01" : "2026/12/02",
        outline: item.order < 42 || item.order > 60,
      }))
      .reverse(),
  );
  const original = new Map(root.cells.map((cell) => [cell.memberId, cell]));
  const camera = { centerX: 300, centerY: 200, scale: 480 };
  const projection = projectHive(focus, camera, 0, 0);
  for (const cell of projection.cells) {
    const drawn = focus.cells[cell.bucket]!;
    const earlier = original.get(cell.memberId)!;
    expect(drawn.center).toEqual(earlier.center);
    expect(drawn.radius).toBe(earlier.radius);
    const id = drawn.outline ? undefined : cell.memberId;
    expect(
      pickHiveAt(focus, camera, 0, 0, cell.center.x, cell.center.y)?.memberId,
    ).toBe(id);
    expect(
      pickHive(projection.cells, cell.center.x, cell.center.y)?.memberId,
    ).toBe(id);
  }
  expect(
    focus.tiles.every((tile) =>
      tile.cells.every((cell) => cell.outline === tile.outline),
    ),
  ).toBe(true);
  // Even a selected week crossing a row turn has no disconnected islands.
  for (let i = 1; i < root.cells.length; i++) {
    const a = root.cells[i - 1]!,
      b = root.cells[i]!;
    expect(Math.hypot(a.x - b.x, a.y - b.y) / a.radius).toBeCloseTo(1);
  }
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

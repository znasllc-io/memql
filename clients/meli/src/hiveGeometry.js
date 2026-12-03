// The CPU hit test and WebGL renderer share every vertex of the comb.
export const hiveElevation = 0.54;

function hash(text) {
  let value = 17;
  for (let i = 0; i < text.length; i++)
    value = (Math.imul(value, 31) + text.charCodeAt(i)) >>> 0;
  return value;
}

function slotsFor(count, seed) {
  const span = Math.ceil(Math.sqrt(count)) + 3;
  const slots = [];
  for (let row = -span; row <= span; row++) {
    for (let col = -span; col <= span; col++) {
      const x = col + row / 2;
      const y = (row * Math.sqrt(3)) / 2;
      const angle = Math.atan2(y, x);
      const radius = Math.hypot(x / 1.32, y);
      const score =
        radius *
        (1 +
          0.11 * Math.cos(3 * angle + seed) +
          0.07 * Math.sin(2 * angle + seed * 0.04));
      slots.push({ x, y, score });
    }
  }
  return slots.sort((a, b) => a.score - b.score).slice(0, count);
}

// Store one instance per goal. Construct its exact rings only when hit testing
// needs them. The vertex shader uses the same local coordinates and wax warp.
class Cell {
  constructor(item, bucket, x, y, radius) {
    this.bucket = bucket;
    this.memberId = item.key;
    this.kind = item.hiveKind;
    this.status = item.status;
    this.x = x;
    this.y = y;
    this.radius = radius;
    this.relief = Math.min(1, radius * 18);
    this.rimZ =
      (0.06 +
        0.04 * Math.sin(x * 2.6 + y * 1.3) +
        0.018 * Math.cos(y * 7) +
        0.025 * (hash(item.key) % 3)) *
      this.relief;
    this.center = this.vertex(0, 0, this.rimZ - 0.06 * this.relief);
    const [cx, cy, cz] = this.center;
    // The bounds include the three rings and the maximum slope of the warp.
    const delta = radius * 0.73,
      warp = radius * 0.32;
    const surface = cz - this.rimZ + 0.06 * this.relief;
    this.bounds = [
      cx - delta,
      cy - delta,
      surface - 0.11 * this.relief - warp,
      cx + delta,
      cy + delta,
      surface + Math.max(0, this.rimZ) + warp,
    ];
  }
  vertex(dx, dy, z) {
    const x = this.x + dx * this.radius,
      y = this.y + dy * this.radius;
    return [
      x + 0.065 * y + 0.026 * Math.sin(4 * y),
      y + 0.035 * Math.sin(x * 4) - 0.07 * x,
      z + 0.21 * Math.cos(x * 1.7) + 0.06 * Math.sin(y * 2.9),
    ];
  }
  ring(radial, z) {
    const comb = this.kind === "comb",
      sides = comb ? 12 : 6;
    return Array.from({ length: sides }, (_, i) => {
      const a = ((i + 0.5) * Math.PI * 2) / sides;
      return this.vertex(
        Math.cos(a) * (comb ? 0.47 : 0.57) * radial,
        Math.sin(a) * (comb ? 0.36 : 0.57) * radial,
        z,
      );
    });
  }
  get top() {
    return this.ring(0.99, this.rimZ);
  }
  get base() {
    return this.ring(0.99, -0.11 * this.relief);
  }
  get inner() {
    return this.ring(0.76, this.rimZ - 0.06 * this.relief);
  }
}

export function layoutHive(buckets) {
  if (!buckets.length) return { anchors: [], cells: [], tiles: [] };
  // Appending a page preserves the existing goals' places in the spiral.
  const slots = slotsFor(buckets.length, hash(buckets[0].key) % 1024);
  let width = 0,
    height = 0;
  for (const { x, y } of slots) {
    width = Math.max(width, Math.abs(x) + 0.58);
    height = Math.max(height, Math.abs(y) + 0.68);
  }
  const radius = Math.min(1.37 / width, 0.72 / height);
  const tiles = new Map();
  const cells = buckets.map((item, index) => {
    const { x, y } = slots[index];
    const cell = new Cell(item, index, x * radius, y * radius, radius);
    const key = [item.hiveKind, Math.floor(x / 8), Math.floor(y / 8)].join("/");
    let tile = tiles.get(key);
    if (!tile) {
      tile = { kind: item.hiveKind, cells: [], bounds: cell.bounds.slice() };
      tiles.set(key, tile);
    }
    tile.cells.push(cell);
    for (let axis = 0; axis < 3; axis++) {
      tile.bounds[axis] = Math.min(tile.bounds[axis], cell.bounds[axis]);
      tile.bounds[axis + 3] = Math.max(
        tile.bounds[axis + 3],
        cell.bounds[axis + 3],
      );
    }
    return cell;
  });
  return {
    cells,
    anchors: cells.map((cell) => cell.center),
    tiles: [...tiles.values()],
  };
}

export function hiveProjection(camera, angle, elevation = hiveElevation) {
  const ca = Math.cos(angle),
    sa = Math.sin(angle),
    ce = Math.cos(elevation),
    se = Math.sin(elevation);
  return (px, py, pz) => {
    const x = ca * px + sa * pz,
      z = -sa * px + ca * pz,
      y = ce * py - se * z,
      depth = se * py + ce * z;
    const f = (camera.scale * 4.8) / (4.8 - 0.37 * depth);
    return { x: camera.centerX + x * f, y: camera.centerY - y * f, depth };
  };
}

export function projectedBounds(bounds, project) {
  let left = Infinity,
    right = -Infinity,
    top = Infinity,
    bottom = -Infinity;
  for (let i = 0; i < 8; i++) {
    const p = project(
      bounds[i & 1 ? 3 : 0],
      bounds[i & 2 ? 4 : 1],
      bounds[i & 4 ? 5 : 2],
    );
    left = Math.min(left, p.x);
    right = Math.max(right, p.x);
    top = Math.min(top, p.y);
    bottom = Math.max(bottom, p.y);
  }
  return { left, right, top, bottom };
}

function projectCell(cell, project) {
  const point = (p) => project(...p);
  return {
    bucket: cell.bucket,
    memberId: cell.memberId,
    polygon: cell.top.map(point),
    base: cell.base.map(point),
    inner: cell.inner.map(point),
    center: point(cell.center),
  };
}

export function projectHive(hive, camera, angle, elevation = hiveElevation) {
  const project = hiveProjection(camera, angle, elevation);
  return {
    anchors: hive.anchors.map((p) => project(...p)),
    cells: hive.cells.map((cell) => projectCell(cell, project)),
  };
}

// Picking queries only the tiles and cell bounds under the pointer. Test the
// exact front, floor and walls to resolve cells that overlap under an orbit.
export function pickHiveAt(hive, camera, angle, elevation, x, y) {
  const project = hiveProjection(camera, angle, elevation);
  const contains = (bounds) => {
    const b = projectedBounds(bounds, project);
    return x >= b.left && x <= b.right && y >= b.top && y <= b.bottom;
  };
  const candidates = [];
  for (const tile of hive.tiles)
    if (contains(tile.bounds)) {
      for (const cell of tile.cells)
        if (contains(cell.bounds)) candidates.push(projectCell(cell, project));
    }
  return pickHive(candidates, x, y);
}

// Triangle barycentrics give the depth of the clicked pixel, including the
// front walls. This resolves occlusion in exactly the order of the depth buffer.
function triangleDepth(a, b, c, x, y) {
  const det = (b.y - c.y) * (a.x - c.x) + (c.x - b.x) * (a.y - c.y);
  if (Math.abs(det) < 1e-9) return -Infinity;
  const u = ((b.y - c.y) * (x - c.x) + (c.x - b.x) * (y - c.y)) / det;
  const v = ((c.y - a.y) * (x - c.x) + (a.x - c.x) * (y - c.y)) / det;
  if (u < 0 || v < 0 || u + v > 1) return -Infinity;
  return u * a.depth + v * b.depth + (1 - u - v) * c.depth;
}

export function pickHive(cells, x, y) {
  let selected = null,
    closest = -Infinity;
  for (const cell of cells) {
    const p = cell.polygon,
      b = cell.base,
      rim = cell.inner;
    for (let i = 0; i < p.length; i++) {
      const next = (i + 1) % p.length;
      const depth = Math.max(
        triangleDepth(p[i], b[i], b[next], x, y),
        triangleDepth(p[i], b[next], p[next], x, y),
        triangleDepth(p[i], rim[i], rim[next], x, y),
        triangleDepth(p[i], rim[next], p[next], x, y),
        triangleDepth(cell.center, rim[i], rim[next], x, y),
      );
      if (depth > closest) {
        closest = depth;
        selected = cell;
      }
    }
  }
  return selected;
}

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
      slots.push({ x, y, col, row, score });
    }
  }
  return slots.sort((a, b) => a.score - b.score).slice(0, count);
}

// Trace the comb in date order. At each turn the first cell in the new
// row shares an edge with the last cell in the previous row. A time interval
// of any length is therefore a connected region on this same irregular comb.
function chronologicalPath(slots) {
  const rows = new Map();
  for (const { row, col } of slots) {
    const strip = rows.get(row);
    if (strip) {
      strip.left = Math.min(strip.left, col);
      strip.length++;
    } else rows.set(row, { row, left: col, length: 1 });
  }
  let end;
  const path = [];
  [...rows.values()]
    .sort((a, b) => a.row - b.row)
    .forEach((strip, i) => {
      const direction = i % 2 ? -1 : 1;
      let col = direction === 1 ? strip.left : strip.left + strip.length - 1;
      if (end !== undefined) col = Math.max(end - 1, Math.min(end, col));
      for (let j = 0; j < strip.length; j++, col += direction) {
        const row = strip.row;
        path.push({ col, row, x: col + row / 2, y: (row * Math.sqrt(3)) / 2 });
      }
      end = col - direction;
    });
  return path;
}

const hexNeighbors = [
  [0, 1],
  [-1, 1],
  [-1, 0],
  [0, -1],
  [1, -1],
  [1, 0],
];

// Store one instance per goal. Construct its exact rings only when hit testing
// needs them. The vertex shader uses the same local coordinates and wax warp.
class Cell {
  constructor(item, bucket, x, y, radius) {
    this.bucket = bucket;
    this.memberId = item.key;
    this.kind = item.hiveKind;
    this.outline = !!item.outline;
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

// A period label can change even though its cells, statuses and borders do
// not. Keep the geometry in that case, and only update the picking labels.
export function createHiveLayoutCache() {
  let lastItems, layout;
  return function getLayout(items) {
    if (items === lastItems) return layout;
    const stable =
      lastItems &&
      items.length === lastItems.length &&
      items.every((item, i) => {
        const old = lastItems[i];
        return (
          item.key === old.key &&
          item.status === old.status &&
          item.hiveKind === old.hiveKind &&
          !!item.outline === !!old.outline &&
          item.order === old.order &&
          !!(item.region || item.group) === !!(old.region || old.group) &&
          (item.region ?? item.group) === (old.region ?? old.group)
        );
      });
    if (!stable) layout = layoutHive(items);
    else if (items.some((item, i) => item.group !== lastItems[i].group)) {
      const groups = new Map();
      const unchanged = items.every((item, i) => {
        if (item.outline) return true;
        const key = item.group ?? item.key;
        if (!groups.has(key)) groups.set(key, groups.size + 1);
        return groups.get(key) === layout.cells[i].groupIndex;
      });
      layout = unchanged ? { ...layout, groups } : layoutHive(items);
    }
    lastItems = items;
    return layout;
  };
}

export function layoutHive(buckets) {
  const groups = new Map();
  if (!buckets.length) return { anchors: [], cells: [], tiles: [], groups };
  const grouped = buckets.some((item) => item.region || item.group);
  const identity = buckets.reduce(
    (first, item) => (item.key < first ? item.key : first),
    buckets[0].key,
  );
  let slots = slotsFor(buckets.length, hash(identity) % 1024);
  const positions = new Array(buckets.length);
  if (grouped) {
    // The root index supplies a stable region and chronological order. Focus
    // changes interaction groups and ink, never the slot assigned to a key.
    slots = chronologicalPath(slots);
    const ordered = buckets
      .map((item, index) => ({
        index,
        key: item.key,
        region: item.region ?? item.group ?? "",
        order: item.order ?? 0,
      }))
      .sort(
        (a, b) =>
          a.region.localeCompare(b.region) ||
          a.order - b.order ||
          a.key.localeCompare(b.key),
      );
    ordered.forEach((item, i) => {
      positions[item.index] = slots[i];
    });
  }
  const occupied = new Map();
  buckets.forEach((item, index) => {
    const group = item.group ?? item.key;
    if (!item.outline && !groups.has(group)) groups.set(group, groups.size + 1);
    const { col, row } = grouped ? positions[index] : slots[index];
    occupied.set(col + "/" + row, item.outline ? 0 : groups.get(group));
  });
  let width = 0,
    height = 0;
  for (const { x, y } of slots) {
    width = Math.max(width, Math.abs(x) + 0.58);
    height = Math.max(height, Math.abs(y) + 0.68);
  }
  const radius = Math.min(1.37 / width, 0.72 / height);
  const tiles = new Map();
  const cells = buckets.map((item, index) => {
    const { x, y, col, row } = grouped ? positions[index] : slots[index];
    const cell = new Cell(item, index, x * radius, y * radius, radius);
    cell.groupIndex = cell.outline ? 0 : groups.get(item.group ?? item.key);
    cell.border = 0;
    if (grouped && !cell.outline) {
      hexNeighbors.forEach(([dq, dr], side) => {
        const neighbor = occupied.get(col + dq + "/" + (row + dr));
        if (neighbor && neighbor !== cell.groupIndex) cell.border |= 1 << side;
      });
    }
    const key = [
      item.outline ? "outline" : item.hiveKind,
      Math.floor(x / 8),
      Math.floor(y / 8),
    ].join("/");
    let tile = tiles.get(key);
    if (!tile) {
      tile = {
        kind: item.hiveKind,
        outline: cell.outline,
        cells: [],
        bounds: cell.bounds.slice(),
      };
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
    groups,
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
    outline: cell.outline,
    memberId: cell.memberId,
    groupIndex: cell.groupIndex,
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
    if (!tile.outline && contains(tile.bounds)) {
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
    if (cell.outline) continue;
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

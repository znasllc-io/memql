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
  return slots
    .sort((a, b) => a.score - b.score)
    .slice(0, count)
    .sort((a, b) => a.x + 0.16 * a.y - (b.x + 0.16 * b.y) || a.y - b.y);
}

export function layoutHive(buckets) {
  const rows = [];
  const anchors = buckets.map(() => [0, 0, 0]);
  const counts = buckets.map(() => 0);
  for (let bucket = 0; bucket < buckets.length; bucket++) {
    const item = buckets[bucket];
    if (item.members) {
      for (const member of item.members)
        rows.push({ bucket, memberId: member.id, status: member.status });
    } else {
      // A bucket without per-session data can still represent an aggregate.
      const count = Number.isFinite(item.weight)
        ? Math.max(0, Math.floor(item.weight))
        : 0;
      for (let i = 0; i < count; i++)
        rows.push({
          bucket,
          memberId: (item.key ?? bucket) + "/" + i,
          status: item.status,
        });
    }
  }
  if (!rows.length) return { anchors, cells: [] };
  const seed = hash(rows.map((row) => row.memberId).join("|")) % 1024;
  const slots = slotsFor(rows.length, seed);
  let extent = 0,
    height = 0;
  for (const slot of slots) {
    extent = Math.max(extent, Math.abs(slot.x) + 0.58);
    height = Math.max(height, Math.abs(slot.y) + 0.68);
  }
  const radius = Math.min(1.37 / extent, 0.72 / height);
  const cells = rows.map((row, i) => {
    const x = slots[i].x * radius,
      y = slots[i].y * radius;
    const rimZ =
      0.06 +
      0.04 * Math.sin(x * 2.6 + y * 1.3) +
      0.018 * Math.cos(y * 7) +
      0.025 * (hash(row.memberId) % 3);
    function vertex(k, radial, z) {
      const angle = ((k + 0.5) * Math.PI) / 3;
      const xx = x + Math.cos(angle) * radius * 0.57 * radial,
        yy = y + Math.sin(angle) * radius * 0.57 * radial;
      return [
        xx + 0.065 * yy + 0.026 * Math.sin(4 * yy),
        yy + 0.035 * Math.sin(xx * 4) - 0.07 * xx,
        z + 0.21 * Math.cos(xx * 1.7) + 0.06 * Math.sin(yy * 2.9),
      ];
    }
    const ring = (radial, z) =>
      Array.from({ length: 6 }, (_, k) => vertex(k, radial, z));
    const center = vertex(0, 0, rimZ - 0.06),
      anchor = vertex(0, 0, rimZ + 0.016);
    const sum = anchors[row.bucket];
    for (let axis = 0; axis < 3; axis++) sum[axis] += anchor[axis];
    counts[row.bucket]++;
    return {
      ...row,
      center,
      top: ring(0.99, rimZ),
      base: ring(0.99, -0.11),
      inner: ring(0.76, rimZ - 0.06),
    };
  });
  return {
    cells,
    anchors: anchors.map((point, i) => point.map((v) => v / (counts[i] || 1))),
  };
}

export function projectHive(hive, camera, angle) {
  const ca = Math.cos(angle),
    sa = Math.sin(angle),
    ce = Math.cos(hiveElevation),
    se = Math.sin(hiveElevation);
  function project([px, py, pz]) {
    const x = ca * px + sa * pz,
      z = -sa * px + ca * pz;
    const y = ce * py - se * z,
      depth = se * py + ce * z;
    const factor = (camera.scale * 4.8) / (4.8 - 0.37 * depth);
    return {
      x: camera.centerX + x * factor,
      y: camera.centerY - y * factor,
      depth,
    };
  }
  return {
    anchors: hive.anchors.map(project),
    cells: hive.cells.map(({ bucket, memberId, top, base, inner, center }) => ({
      bucket,
      memberId,
      polygon: top.map(project),
      base: base.map(project),
      inner: inner.map(project),
      center: project(center),
    })),
  };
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
    for (let i = 0; i < 6; i++) {
      const next = (i + 1) % 6;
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
